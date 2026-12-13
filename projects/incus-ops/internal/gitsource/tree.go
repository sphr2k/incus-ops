package gitsource

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

const maxTreeBytes = 2 << 20

type manifestBlob struct {
	name string
	hash plumbing.Hash
}

func (revision fetchedRevision) readTree(ctx context.Context, directory string) ([]manifest.SourceFile, error) {
	tree, err := revision.commit.Tree()
	if err != nil {
		return nil, errors.New("unable to read Git manifest tree")
	}
	if directory != "." {
		tree, err = revision.findDirectory(tree, directory)
		if err != nil {
			return nil, errors.New("unable to read configured Git manifest directory")
		}
	}

	collect := treeCollector{store: revision.store, remaining: maxTreeBytes}
	if err := collect.walk(ctx, tree, "", 0); err != nil {
		return nil, err
	}
	slices.SortFunc(collect.blobs, func(a, b manifestBlob) int { return strings.Compare(a.name, b.name) })
	remaining := manifest.MaxInputBytes
	files := make([]manifest.SourceFile, 0, len(collect.blobs))
	for _, entry := range collect.blobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		blob, err := object.GetBlob(revision.store, entry.hash)
		if err != nil || blob.Size < 0 || blob.Size > int64(remaining) {
			return nil, errors.New("unable to read Git manifest files within size limit")
		}
		reader, err := blob.Reader()
		if err != nil {
			return nil, errors.New("unable to read Git manifest blob")
		}
		data, err := io.ReadAll(io.LimitReader(reader, int64(remaining)+1))
		_ = reader.Close()
		if err != nil || int64(len(data)) != blob.Size {
			return nil, errors.New("unable to read Git manifest files within size limit")
		}
		remaining -= len(data)
		files = append(files, manifest.SourceFile{Name: entry.name, Data: data})
	}
	return files, nil
}

func (revision fetchedRevision) findDirectory(tree *object.Tree, directory string) (*object.Tree, error) {
	for part := range strings.SplitSeq(directory, "/") {
		var hash plumbing.Hash
		for _, entry := range tree.Entries {
			if entry.Name != part {
				continue
			}
			if entry.Mode != filemode.Dir || !hash.IsZero() {
				return nil, errors.New("invalid or duplicate Git directory entry")
			}
			hash = entry.Hash
		}
		var err error
		tree, err = object.GetTree(revision.store, hash)
		if err != nil {
			return nil, err
		}
	}
	return tree, nil
}

type treeCollector struct {
	store     storer.EncodedObjectStorer
	blobs     []manifestBlob
	remaining int
}

func (collect *treeCollector) walk(ctx context.Context, tree *object.Tree, directory string, depth int) error {
	if depth > 128 {
		return errors.New("configured Git manifest tree exceeds depth limit")
	}
	seen := make(map[string]bool, len(tree.Entries))
	for _, entry := range tree.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fs.ValidPath(entry.Name) || entry.Name == "." || strings.EqualFold(entry.Name, ".git") ||
			strings.ContainsAny(entry.Name, "/\\\x00") || seen[entry.Name] {
			return errors.New("invalid or duplicate Git tree entry")
		}
		seen[entry.Name] = true
		name := path.Join(directory, entry.Name)
		collect.remaining -= len(name) + 64
		if collect.remaining < 0 {
			return errors.New("configured Git manifest tree exceeds size limit")
		}
		switch entry.Mode {
		case filemode.Dir:
			branch, err := object.GetTree(collect.store, entry.Hash)
			if err != nil {
				return errors.New("unable to read nested Git manifest directory")
			}
			if err := collect.walk(ctx, branch, name, depth+1); err != nil {
				return err
			}
		case filemode.Regular, filemode.Executable:
			if manifest.IsSourceFile(name) {
				collect.blobs = append(collect.blobs, manifestBlob{name, entry.Hash})
				if len(collect.blobs) > manifest.MaxSourceFiles {
					return errors.New("configured Git manifest tree exceeds 128 files")
				}
			}
		default:
			return errors.New("manifest tree may only contain regular files and directories")
		}
	}
	return nil
}

// readAssets loads the bounded set of referenced non-secret gitPath files and
// directories from the exact accepted commit tree, rejecting symlinks,
// submodules, traversal, and oversized content.
func (revision fetchedRevision) readAssets(ctx context.Context, assetRoot string, paths []string) (map[string]manifest.AssetEntry, error) {
	remaining := maxTreeBytes
	return revision.readAssetsWithin(ctx, assetRoot, paths, &remaining)
}

func (revision fetchedRevision) decodeIncluded(ctx context.Context, cfg Config, files [][]byte, evidence manifest.Inclusion) (manifest.Set, error) {
	remaining := maxTreeBytes
	seen := make(map[string]bool)
	assets := make(map[string]manifest.AssetEntry)
	return manifest.DecodeIncludedFiles(ctx, cfg.Project, cfg.ClusterMembers, files, evidence, func(set *manifest.Set) error {
		for _, path := range set.ReferencedGitPaths() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !seen[path] {
				seen[path] = true
				found, err := revision.readAssetsWithin(ctx, cfg.AssetRoot, []string{path}, &remaining)
				if err == nil {
					assets[path] = found[path]
				}
			}
		}
		return set.BindIncludedAssets(cfg.AssetRoot, assets)
	})
}

func (revision fetchedRevision) readAssetsWithin(ctx context.Context, assetRoot string, paths []string, remaining *int) (map[string]manifest.AssetEntry, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	rootTree, err := revision.commit.Tree()
	if err != nil {
		return nil, errors.New("unable to read Git commit tree for assets")
	}
	assets := make(map[string]manifest.AssetEntry, len(paths))
	for _, rel := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !manifest.ValidGitAssetPath(assetRoot, rel) {
			return nil, errors.New("gitPath is outside admitted asset root")
		}
		entry, err := revision.lookupAssetEntry(rootTree, rel)
		if err != nil {
			return nil, err
		}
		switch entry.Mode {
		case filemode.Regular, filemode.Executable:
			data, err := revision.readAssetBlob(entry.Hash, min(manifest.MaxFileBytes, *remaining))
			if err != nil {
				return nil, err
			}
			*remaining -= len(data)
			assets[rel] = manifest.AssetEntry{Data: data}
		case filemode.Dir:
			subTree, err := object.GetTree(revision.store, entry.Hash)
			if err != nil {
				return nil, errors.New("unable to read Git asset directory")
			}
			files := make(map[string][]byte)
			if err := revision.walkAssetDir(ctx, subTree, "", 0, files, remaining); err != nil {
				return nil, err
			}
			if len(files) == 0 {
				return nil, errors.New("referenced gitPath directory is empty")
			}
			assets[rel] = manifest.AssetEntry{IsDir: true, Files: files}
		default:
			return nil, errors.New("gitPath may only reference regular files or directories")
		}
	}
	return assets, nil
}

func (revision fetchedRevision) lookupAssetEntry(tree *object.Tree, rel string) (object.TreeEntry, error) {
	parts := strings.Split(rel, "/")
	current := tree
	for i, part := range parts {
		var matched *object.TreeEntry
		for idx := range current.Entries {
			if current.Entries[idx].Name != part {
				continue
			}
			if matched != nil {
				return object.TreeEntry{}, errors.New("duplicate Git asset tree entry")
			}
			e := current.Entries[idx]
			matched = &e
		}
		if matched == nil {
			return object.TreeEntry{}, errors.New("referenced gitPath not found in commit")
		}
		if i == len(parts)-1 {
			return *matched, nil
		}
		if matched.Mode != filemode.Dir {
			return object.TreeEntry{}, errors.New("gitPath parent must be a directory")
		}
		next, err := object.GetTree(revision.store, matched.Hash)
		if err != nil {
			return object.TreeEntry{}, err
		}
		current = next
	}
	return object.TreeEntry{}, errors.New("empty gitPath")
}

func (revision fetchedRevision) walkAssetDir(ctx context.Context, tree *object.Tree, prefix string, depth int, out map[string][]byte, remaining *int) error {
	if depth > 16 {
		return errors.New("gitPath directory exceeds maximum depth")
	}
	seen := make(map[string]bool, len(tree.Entries))
	for _, entry := range tree.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fs.ValidPath(entry.Name) || entry.Name == "." || strings.EqualFold(entry.Name, ".git") ||
			strings.ContainsAny(entry.Name, "/\\\x00") || seen[entry.Name] {
			return errors.New("invalid or duplicate Git asset entry")
		}
		seen[entry.Name] = true
		name := entry.Name
		if prefix != "" {
			name = path.Join(prefix, entry.Name)
		}
		switch entry.Mode {
		case filemode.Dir:
			branch, err := object.GetTree(revision.store, entry.Hash)
			if err != nil {
				return errors.New("unable to read nested Git asset directory")
			}
			if err := revision.walkAssetDir(ctx, branch, name, depth+1, out, remaining); err != nil {
				return err
			}
		case filemode.Regular, filemode.Executable:
			if len(out) >= 256 {
				return errors.New("gitPath directory exceeds file count limit")
			}
			data, err := revision.readAssetBlob(entry.Hash, min(manifest.MaxFileBytes, *remaining))
			if err != nil {
				return err
			}
			*remaining -= len(data)
			out[name] = data
		default:
			return errors.New("gitPath directory may only contain regular files and directories")
		}
	}
	return nil
}

func (revision fetchedRevision) readAssetBlob(hash plumbing.Hash, limit int) ([]byte, error) {
	if limit < 0 {
		return nil, errors.New("gitPath assets exceed total size limit")
	}
	blob, err := object.GetBlob(revision.store, hash)
	if err != nil || blob.Size < 0 || blob.Size > int64(limit) {
		return nil, errors.New("gitPath asset exceeds size limit")
	}
	reader, err := blob.Reader()
	if err != nil {
		return nil, errors.New("unable to read gitPath asset blob")
	}
	data, err := io.ReadAll(io.LimitReader(reader, int64(limit)+1))
	_ = reader.Close()
	if err != nil || int64(len(data)) != blob.Size {
		return nil, errors.New("unable to read gitPath asset within size limit")
	}
	return data, nil
}
