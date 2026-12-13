package manifest

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	MaxFileBytes     = 256 << 10
	DefaultAssetRoot = "assets"
	maxTreeDepth     = 16
	maxTreeFiles     = 256
	maxTreeBytes     = 2 << 20
)

type MetadataKey struct{ Project, Name string }

// AssetEntry represents a single regular file or bounded directory tree loaded
// from the accepted Git commit (or local repo during incus-ops validate).
type AssetEntry struct {
	IsDir bool              `json:"isDir,omitempty"`
	Data  []byte            `json:"data,omitempty"`
	Files map[string][]byte `json:"files,omitempty"`
}

func validFileContent(content string) bool {
	return len(content) <= MaxFileBytes && utf8.ValidString(content) && !strings.ContainsRune(content, 0)
}

// ValidAssetRoot validates the configurable repo-relative asset root prefix (default "assets").
func ValidAssetRoot(root string) bool {
	if root == "" {
		return true
	}
	cleaned := path.Clean(strings.TrimSuffix(root, "/"))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "../") ||
		strings.ContainsAny(cleaned, "\\\x00\r\n") {
		return false
	}
	for part := range strings.SplitSeq(cleaned, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// NormalizeAssetRoot returns the canonical repo-relative asset root without trailing slash.
func NormalizeAssetRoot(root string) string {
	if root == "" {
		return DefaultAssetRoot
	}
	return path.Clean(strings.TrimSuffix(root, "/"))
}

// ValidGitAssetPath enforces that a gitPath is canonical, repo-relative, free of
// traversal, and strictly within the admitted asset root.
func ValidGitAssetPath(assetRoot, relPath string) bool {
	root := NormalizeAssetRoot(assetRoot)
	if !ValidAssetRoot(root) || relPath == "" || len(relPath) > 256 {
		return false
	}
	if strings.HasPrefix(relPath, "/") || strings.HasSuffix(relPath, "/") ||
		strings.ContainsAny(relPath, "\\\x00\r\n") || path.Clean(relPath) != relPath {
		return false
	}
	if relPath != root && !strings.HasPrefix(relPath, root+"/") {
		return false
	}
	for part := range strings.SplitSeq(relPath, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
		for _, r := range part {
			if r < 0x20 || r == 0x7f {
				return false
			}
		}
	}
	return true
}

func validTreeChildName(name string) bool {
	if name == "" || len(name) > 128 || name == "." || name == ".." ||
		strings.ContainsAny(name, "/\\\x00\r\n") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// normalize validates the reference itself. Whether a gitPath may name a
// directory depends on the bound asset and is decided in BindAssets.
func (vf *ValueFrom) normalize() error {
	count := 0
	if vf.GitPath != "" {
		count++
	}
	if vf.SecretRef != nil {
		count++
	}
	if vf.CertificateRef != nil {
		count++
	}
	if count != 1 {
		return errors.New("valueFrom requires exactly one of gitPath, secretRef, or certificateRef")
	}
	if !policy.ValidEncoding(vf.Encoding) {
		return errors.New("valueFrom encoding must be UTF8 or Base64")
	}
	if vf.Encoding == "" {
		vf.Encoding = policy.EncodingUTF8
	}
	if vf.GitPath != "" {
		// Asset root prefix is enforced in BindAssets (and default "assets" check when unset).
		if strings.HasPrefix(vf.GitPath, "/") || strings.HasSuffix(vf.GitPath, "/") ||
			strings.ContainsAny(vf.GitPath, "\\\x00\r\n") || path.Clean(vf.GitPath) != vf.GitPath ||
			strings.HasPrefix(vf.GitPath, "..") || vf.GitPath == "." {
			return errors.New("gitPath must be a clean repo-relative path")
		}
		for part := range strings.SplitSeq(vf.GitPath, "/") {
			if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
				return errors.New("gitPath contains invalid path segment")
			}
		}
	}
	if vf.SecretRef != nil && !vf.SecretRef.valid() {
		return errors.New("valueFrom secretRef requires valid provider, key, and optional RFC 6901 pointer")
	}
	if vf.CertificateRef != nil {
		if !validName(vf.CertificateRef.Name) ||
			(vf.CertificateRef.Part != policy.CertificateChain && vf.CertificateRef.Part != policy.CertificatePrivateKey) {
			return errors.New("valueFrom certificateRef requires valid name and part (Chain or PrivateKey)")
		}
	}
	return nil
}

func (spec *ConfigurationSpec) normalize() error {
	if len(spec.Env) == 0 && len(spec.Files) == 0 {
		return errors.New("Configuration requires at least one env or files projection")
	}
	if len(spec.Env) > 128 || len(spec.Files) > 128 {
		return errors.New("Configuration exceeds projection count limit")
	}
	for name, proj := range spec.Env {
		if !policy.ValidEnvName(name) {
			return errors.New("invalid or reserved Configuration env name")
		}
		if (proj.Value == nil) == (proj.ValueFrom == nil) {
			return errors.New("Configuration env entry requires exactly one of value or valueFrom")
		}
		if proj.Value != nil {
			if len(name)+1+len(*proj.Value) >= policy.MaxExecString || !utf8.ValidString(*proj.Value) || strings.ContainsRune(*proj.Value, 0) {
				return errors.New("invalid Configuration env literal value")
			}
		}
		if proj.ValueFrom != nil {
			if err := proj.ValueFrom.normalize(); err != nil {
				return err
			}
		}
		spec.Env[name] = proj
	}

	var filePaths []string
	for target, proj := range spec.Files {
		if !policy.ValidSecretFile(target) {
			return errors.New("Configuration file target must be a clean unreserved absolute path")
		}
		for _, existing := range filePaths {
			if pathsOverlap(target, existing) {
				return errors.New("Configuration file targets cannot overlap")
			}
		}
		filePaths = append(filePaths, target)
		if !policy.ValidActivation(proj.Activation) {
			return errors.New("Configuration file activation must be Restart or Live")
		}
		if proj.Activation == "" {
			proj.Activation = policy.ActivationRestart
		}
		entry := proj.entry()
		if err := walkFileTree("", 0, entry, normalizeTreeEntry); err != nil {
			return err
		}
		proj.ValueFrom = entry.ValueFrom
		proj.Tree = entry.Tree
		spec.Files[target] = proj
	}
	return nil
}

func normalizeTreeEntry(_ string, depth int, e TreeEntry) error {
	if depth > maxTreeDepth {
		return errors.New("Configuration tree exceeds maximum nesting depth")
	}
	count := 0
	if e.Value != nil {
		count++
	}
	if e.ValueFrom != nil {
		count++
	}
	if len(e.YAML) > 0 {
		count++
	}
	if len(e.JSON) > 0 {
		count++
	}
	if e.Tree != nil {
		count++
	}
	if e.ManifestMappingRef != nil {
		count++
	}
	if e.IngressPolicyRef != nil {
		count++
		if !validName(e.IngressPolicyRef.Name) || !validName(e.IngressPolicyRef.Policy) {
			return errors.New("invalid ingressPolicyRef")
		}
	}
	if count != 1 {
		return errors.New("file projection requires exactly one of value, valueFrom, yaml, json, tree, manifestMappingRef or ingressPolicyRef")
	}
	if e.Value != nil && !validFileContent(*e.Value) {
		return errors.New("file literal value must be bounded valid UTF-8 without NUL")
	}
	if e.ValueFrom != nil {
		if err := e.ValueFrom.normalize(); err != nil {
			return err
		}
	}
	if e.ManifestMappingRef != nil && !validName(e.ManifestMappingRef.Name) {
		return errors.New("manifestMappingRef requires a valid name")
	}
	if len(e.YAML) > 0 {
		if err := validateStructuredDoc(e.YAML); err != nil {
			return err
		}
	}
	if len(e.JSON) > 0 {
		if err := validateStructuredDoc(e.JSON); err != nil {
			return err
		}
	}
	if e.Tree != nil {
		if len(e.Tree) == 0 || len(e.Tree) > maxTreeFiles {
			return errors.New("tree projection requires 1..256 entries")
		}
	}
	return nil
}

func validateStructuredDoc(raw json.RawMessage) error {
	_, err := compileStructuredDoc(raw, nil)
	return err
}

func compileStructuredDoc(raw json.RawMessage, resolve func(ValueFrom) (any, error)) (any, error) {
	if len(raw) == 0 || len(raw) > MaxFileBytes {
		return nil, errors.New("structured document exceeds size limit")
	}
	var doc any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, errors.New("structured document must be valid JSON-compatible data")
	}
	return walkStructuredDoc(doc, 0, resolve)
}

func walkStructuredDoc(node any, depth int, resolve func(ValueFrom) (any, error)) (any, error) {
	if depth > maxDepth {
		return nil, errors.New("structured document nesting too deep")
	}
	switch v := node.(type) {
	case map[string]any:
		if len(v) == 1 {
			if rawVF, ok := v["valueFrom"]; ok {
				data, err := json.Marshal(rawVF)
				if err != nil {
					return nil, errors.New("invalid valueFrom expression in structured document")
				}
				var vf ValueFrom
				if err := decodeStrict(data, &vf); err != nil {
					return nil, errors.New("invalid valueFrom expression in structured document")
				}
				if err := vf.normalize(); err != nil {
					return nil, err
				}
				if resolve != nil {
					return resolve(vf)
				}
				return nil, nil
			}
			if literal, ok := v["literal"]; ok {
				return map[string]any{"$literal": literal}, nil
			}
		}
		resolved := make(map[string]any, len(v))
		for _, key := range slices.Sorted(maps.Keys(v)) {
			child, err := walkStructuredDoc(v[key], depth+1, resolve)
			if err != nil {
				return nil, err
			}
			resolved[key] = child
		}
		return resolved, nil
	case []any:
		resolved := make([]any, len(v))
		for index, item := range v {
			child, err := walkStructuredDoc(item, depth+1, resolve)
			if err != nil {
				return nil, err
			}
			resolved[index] = child
		}
		return resolved, nil
	}
	return node, nil
}

// entry is the projection as the root of its tree; a file projection carries
// the activation its whole tree shares.
func (p FileProjection) entry() TreeEntry {
	return TreeEntry{Value: p.Value, ValueFrom: p.ValueFrom, YAML: p.YAML, JSON: p.JSON, Tree: p.Tree, ManifestMappingRef: p.ManifestMappingRef}
}

// walkFileTree visits a declared tree in path order, before asset or mapping
// expansion. Each phase validates or interprets the same nodes.
func walkFileTree(rel string, depth int, entry TreeEntry, visit func(string, int, TreeEntry) error) error {
	if err := visit(rel, depth, entry); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(entry.Tree)) {
		if !validTreeChildName(name) {
			return errors.New("tree entry name must be a single clean relative segment")
		}
		if err := walkFileTree(path.Join(rel, name), depth+1, entry.Tree[name], visit); err != nil {
			return err
		}
	}
	return nil
}

func walkTreeEntries(cfg ConfigurationSpec, visit func(TreeEntry) error) error {
	for _, target := range slices.Sorted(maps.Keys(cfg.Files)) {
		if err := walkFileTree("", 0, cfg.Files[target].entry(), func(_ string, _ int, entry TreeEntry) error {
			return visit(entry)
		}); err != nil {
			return err
		}
	}
	return nil
}

// valueSite says where a valueFrom reference stands, which decides what its
// source may be.
type valueSite int

const (
	// envSite: the value of an environment variable.
	envSite valueSite = iota
	// fileSite: a whole file, or a directory when the source is one.
	fileSite
	// structuredSite: one value embedded in a YAML or JSON document.
	structuredSite
)

// valueRef is one valueFrom reference of a Configuration.
type valueRef struct {
	site valueSite
	// env names the variable of an envSite reference.
	env  string
	from ValueFrom
}

// eachValueFrom visits every valueFrom reference of the Configuration: the
// environment, then every file projection through its trees and structured
// documents. It is the one traversal behind reference gathering and asset
// binding. The order is unspecified; visit must not depend on it.
func (spec ConfigurationSpec) eachValueFrom(visit func(valueRef) error) error {
	for name, env := range spec.Env {
		if env.ValueFrom != nil {
			if err := visit(valueRef{site: envSite, env: name, from: *env.ValueFrom}); err != nil {
				return err
			}
		}
	}
	return walkTreeEntries(spec, func(e TreeEntry) error {
		if e.ValueFrom != nil {
			if err := visit(valueRef{site: fileSite, from: *e.ValueFrom}); err != nil {
				return err
			}
		}
		for _, raw := range []json.RawMessage{e.YAML, e.JSON} {
			if len(raw) == 0 {
				continue
			}
			if _, err := compileStructuredDoc(raw, func(vf ValueFrom) (any, error) {
				return nil, visit(valueRef{site: structuredSite, from: vf})
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReferencedGitPaths returns all unique gitPath references declared across all
// Configurations in the Set, sorted canonically.
func (set Set) ReferencedGitPaths() []string {
	refs, _ := set.configurationGitRefs()
	return slices.Sorted(maps.Keys(refs))
}

func (set Set) configurationGitRefs() (map[string][]valueRef, error) {
	refs := make(map[string][]valueRef)
	for _, cfg := range set.Configurations {
		if err := cfg.Spec.eachValueFrom(func(ref valueRef) error {
			if ref.from.GitPath != "" {
				refs[ref.from.GitPath] = append(refs[ref.from.GitPath], ref)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

// BindIncludedAssets attributes unavailable or unsuitable assets to their
// Configuration. The caller can exclude it and revalidate its consumers.
func (set *Set) BindIncludedAssets(assetRoot string, assets map[string]AssetEntry) error {
	for _, cfg := range set.Configurations {
		err := cfg.Spec.eachValueFrom(func(site valueRef) error {
			ref := site.from.GitPath
			if ref == "" {
				return nil
			}
			entry, ok := assets[ref]
			if !ok {
				return errors.New("referenced gitPath is unavailable")
			}
			return validateAssetSite(site, entry)
		})
		if err != nil {
			return invalidDeclaration(ConfigurationKind, cfg.Metadata, err)
		}
	}
	return set.BindAssets(assetRoot, assets)
}

// BindAssets validates and attaches non-secret gitPath assets to the Set,
// enforcing assetRoot boundaries, file/directory shapes, and tree collision rules.
func (set *Set) BindAssets(assetRoot string, assets map[string]AssetEntry) error {
	if !ValidAssetRoot(assetRoot) {
		return errors.New("invalid configured asset root")
	}
	root := NormalizeAssetRoot(assetRoot)
	refs, err := set.configurationGitRefs()
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		set.Assets = nil
		return nil
	}
	bound := make(map[string]AssetEntry, len(refs))
	totalBytes := 0
	for _, ref := range slices.Sorted(maps.Keys(refs)) {
		if !ValidGitAssetPath(root, ref) {
			return fmt.Errorf("gitPath %q is outside admitted asset root %q", ref, root)
		}
		entry, ok := assets[ref]
		if !ok {
			return fmt.Errorf("referenced gitPath %q was not found in accepted commit", ref)
		}
		if entry.IsDir {
			if len(entry.Files) == 0 || len(entry.Files) > maxTreeFiles {
				return fmt.Errorf("gitPath directory %q must contain 1..%d regular files", ref, maxTreeFiles)
			}
			for rel, data := range entry.Files {
				if !fs.ValidPath(rel) || rel == "." || strings.ContainsAny(rel, "\\\x00\r\n") || len(data) > MaxFileBytes {
					return fmt.Errorf("invalid file %q in gitPath directory %q", rel, ref)
				}
				totalBytes += len(data)
				if totalBytes > maxTreeBytes {
					return errors.New("referenced gitPath assets exceed total size limit")
				}
			}
		} else {
			if len(entry.Data) > MaxFileBytes {
				return fmt.Errorf("gitPath file %q exceeds size limit", ref)
			}
			totalBytes += len(entry.Data)
			if totalBytes > maxTreeBytes {
				return errors.New("referenced gitPath assets exceed total size limit")
			}
		}
		for _, site := range refs[ref] {
			if err := validateAssetSite(site, entry); err != nil {
				return err
			}
		}
		bound[ref] = entry
	}
	candidate := *set
	candidate.Assets = bound
	if _, err := candidate.CompileInstanceConfigurations(); err != nil {
		return err
	}
	set.Assets = bound
	return nil
}

// Environment and structured values need a regular file. A directory can
// be projected as a file tree without scalar Base64 encoding.
func validateAssetSite(ref valueRef, entry AssetEntry) error {
	switch ref.site {
	case envSite:
		if entry.IsDir {
			return fmt.Errorf("env %q cannot reference gitPath directory %q", ref.env, ref.from.GitPath)
		}
		val, err := formatStaticScalar(entry.Data, ref.from.Encoding)
		if err != nil || len(ref.env)+1+len(val) >= policy.MaxExecString {
			return fmt.Errorf("env %q gitPath %q is not a valid bounded UTF-8 env value", ref.env, ref.from.GitPath)
		}
	case fileSite:
		if entry.IsDir && ref.from.Encoding == policy.EncodingBase64 {
			return fmt.Errorf("gitPath directory %q cannot use Base64 encoding", ref.from.GitPath)
		}
	case structuredSite:
		if entry.IsDir {
			return fmt.Errorf("structured document cannot embed gitPath directory %q", ref.from.GitPath)
		}
	}
	return nil
}

// LoadLocalAssets loads referenced gitPath files/directories from a local repository
// root using the same bounded, no-symlink, no-traversal rules as runtime Git reading.
func LoadLocalAssets(repoRoot, assetRoot string, paths []string) (map[string]AssetEntry, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if !ValidAssetRoot(assetRoot) {
		return nil, errors.New("invalid asset root")
	}
	rootPrefix := NormalizeAssetRoot(assetRoot)
	rootHandle, err := os.OpenRoot(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("open repository root: %w", err)
	}
	defer func() { _ = rootHandle.Close() }()

	out := make(map[string]AssetEntry, len(paths))
	totalBytes := 0
	for _, rel := range paths {
		if !ValidGitAssetPath(rootPrefix, rel) {
			return nil, fmt.Errorf("gitPath %q is outside admitted asset root %q", rel, rootPrefix)
		}
		info, err := rootHandle.Lstat(rel)
		if err != nil {
			return nil, fmt.Errorf("gitPath %q: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("gitPath %q cannot be a symlink", rel)
		}
		if info.Mode().IsRegular() {
			data, err := readBoundedRootFile(rootHandle, rel, MaxFileBytes)
			if err != nil {
				return nil, fmt.Errorf("gitPath %q: %w", rel, err)
			}
			totalBytes += len(data)
			if totalBytes > maxTreeBytes {
				return nil, errors.New("gitPath assets exceed total size limit")
			}
			out[rel] = AssetEntry{Data: data}
			continue
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("gitPath %q must be a regular file or directory", rel)
		}
		files := make(map[string][]byte)
		if err := walkLocalAssetDir(rootHandle, rel, "", 0, files, &totalBytes); err != nil {
			return nil, err
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("gitPath directory %q is empty", rel)
		}
		out[rel] = AssetEntry{IsDir: true, Files: files}
	}
	return out, nil
}

func walkLocalAssetDir(root *os.Root, baseRel, subRel string, depth int, out map[string][]byte, totalBytes *int) error {
	if depth > maxTreeDepth {
		return errors.New("gitPath directory exceeds maximum depth")
	}
	dirPath := baseRel
	if subRel != "" {
		dirPath = path.Join(baseRel, subRel)
	}
	f, err := root.Open(dirPath)
	if err != nil {
		return err
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !validTreeChildName(name) || strings.EqualFold(name, ".git") {
			return fmt.Errorf("invalid asset entry %q", name)
		}
		childRel := name
		if subRel != "" {
			childRel = path.Join(subRel, name)
		}
		fullRel := path.Join(baseRel, childRel)
		info, err := root.Lstat(fullRel)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("asset %q cannot be a symlink", fullRel)
		}
		if info.IsDir() {
			if err := walkLocalAssetDir(root, baseRel, childRel, depth+1, out, totalBytes); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("asset %q must be a regular file", fullRel)
		}
		if len(out) >= maxTreeFiles {
			return errors.New("gitPath directory exceeds file count limit")
		}
		data, err := readBoundedRootFile(root, fullRel, MaxFileBytes)
		if err != nil {
			return err
		}
		*totalBytes += len(data)
		if *totalBytes > maxTreeBytes {
			return errors.New("gitPath assets exceed total size limit")
		}
		out[childRel] = data
	}
	return nil
}

func readBoundedRootFile(root *os.Root, rel string, limit int64) ([]byte, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return data, nil
}

func formatStaticScalar(raw []byte, encoding string) (string, error) {
	var out string
	if encoding == policy.EncodingBase64 {
		out = base64.StdEncoding.EncodeToString(raw)
	} else {
		if !utf8.Valid(raw) || bytes.ContainsRune(raw, 0) {
			return "", errors.New("non-UTF8 or NUL content requires Base64 encoding")
		}
		out = string(raw)
	}
	if len(out) > MaxFileBytes {
		return "", errors.New("encoded content exceeds size limit")
	}
	return out, nil
}

// StaticFileProjection is a non-secret file or directory tree staged without the broker.
type StaticFileProjection struct {
	Target     string
	Activation string
	IsTree     bool
	Content    string            // Set when !IsTree
	Files      map[string]string // Relative path -> content when IsTree
}

// SecretMountProjection is a secret-bearing file or directory tree delivered to a private tmpfs.
type SecretMountProjection struct {
	Target      string                       // Outer absolute mount path (file or directory)
	Activation  string                       // Restart or Live
	IsTree      bool                         // True when Target is a directory mount
	StaticFiles map[string]string            // Abs path -> non-secret sibling content inside a sensitive tree
	SecretFiles map[string]policy.Projection // Abs path -> broker projection
}

// InstanceBinding is the compiled, non-authored broker grant for one Instance.
type InstanceBinding struct {
	Project         string
	Instance        string
	Provider        string
	Env             map[string]string            // env var -> selector
	Files           map[string]string            // abs guest path -> selector
	FileActivations map[string]string            // abs guest path -> Restart|Live
	MountRoots      []string                     // outer private tmpfs mount roots
	StaticTreeFiles map[string]string            // abs path -> non-secret sibling content inside sensitive trees
	LiveTreeRoots   []string                     // outer targets of sensitive files and trees declared Live
	Outputs         map[string]policy.Projection // selector -> projection
	RefreshInterval time.Duration
}

// CompiledInstanceConfig is the complete effective configuration for one Instance
// across all referenced Configurations.
type CompiledInstanceConfig struct {
	IngressNetworks []IngressNetworkRequirement
	StaticEnv       map[string]string
	StaticFiles     []StaticFileProjection
	SecretFiles     []SecretMountProjection
	Binding         *InstanceBinding
}

// CompileInstanceConfigurations validates all Configuration resources and compiles
// effective per-instance configuration intent, static projections, and broker grants.
func (set Set) CompileInstanceConfigurations() (map[Identity]CompiledInstanceConfig, error) {
	return set.compileInstanceConfigurations(false)
}

func (set Set) compileInstanceConfigurations(allowUnboundAssets bool) (map[Identity]CompiledInstanceConfig, error) {
	mapped, err := set.validateManifestMappings()
	if err != nil {
		return nil, err
	}
	networks := make(map[MetadataKey][]IngressNetworkRequirement)
	configurations, err := set.compileIngressBundles(mapped, allowUnboundAssets, networks)
	if err != nil {
		return nil, err
	}
	providers, protected, err := set.providerReferences()
	if err != nil {
		return nil, err
	}
	configs := make(map[MetadataKey]ConfigurationSpec, len(set.Configurations))
	for _, item := range configurations {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		if _, exists := configs[key]; exists || ManagementName(key.Name) {
			return nil, errors.New("duplicate or reserved Configuration identity")
		}
		configs[key] = item.Spec
	}
	certs := make(map[MetadataKey]bool, len(set.Certificates))
	for _, item := range set.Certificates {
		certs[MetadataKey{item.Metadata.Project, item.Metadata.Name}] = true
	}

	var brokerProviders []string
	if set.IncusOps != nil {
		brokerProviders = set.IncusOps.Spec.BrokerProviders
	}

	compiled := make(map[Identity]CompiledInstanceConfig)
	for _, inst := range set.Instances {
		if len(inst.Spec.ConfigurationRefs) == 0 {
			if len(inst.Spec.PreStart) > 0 {
				return nil, invalidDeclaration(InstanceKind, inst.Metadata, errors.New("Instance preStart currently requires a broker-bound Configuration"))
			}
			continue
		}
		if inst.Spec.Incus.Type != api.InstanceTypeContainer ||
			(inst.Spec.Incus.Source != nil && inst.Spec.Incus.Source.Protocol != "oci") {
			return nil, invalidDeclaration(InstanceKind, inst.Metadata, errors.New("configurationRefs require an OCI container"))
		}
		seenRefs := make(map[string]bool, len(inst.Spec.ConfigurationRefs))
		for _, ref := range inst.Spec.ConfigurationRefs {
			if !validName(ref.Name) || seenRefs[ref.Name] {
				return nil, invalidDeclaration(InstanceKind, inst.Metadata, errors.New("duplicate or invalid configurationRef"))
			}
			if _, ok := configs[MetadataKey{inst.Metadata.Project, ref.Name}]; !ok {
				return nil, invalidDeclaration(InstanceKind, inst.Metadata, errors.New("configurationRef must select a declared same-project Configuration"))
			}
			seenRefs[ref.Name] = true
		}

		cfg, err := set.compileOneInstance(inst, configs, certs, providers, protected, brokerProviders, mapped)
		if err != nil {
			return nil, invalidDeclaration(InstanceKind, inst.Metadata, err)
		}
		if len(inst.Spec.PreStart) > 0 && cfg.Binding == nil {
			return nil, invalidDeclaration(InstanceKind, inst.Metadata, errors.New("Instance preStart currently requires a broker-bound Configuration"))
		}
		for _, ref := range inst.Spec.ConfigurationRefs {
			cfg.IngressNetworks = append(cfg.IngressNetworks, networks[MetadataKey{inst.Metadata.Project, ref.Name}]...)
		}
		id := Identity{Kind: InstanceKind, Project: inst.Metadata.Project, Name: inst.Metadata.Name}
		compiled[id] = cfg
	}
	return compiled, nil
}

// compiledValue is what one value site resolves to: static content known at
// compile time, or a projection the broker resolves.
type compiledValue struct {
	static string
	secret *policy.Projection
}

// valueResolver resolves every valueFrom of one Instance. It is the single
// place that decides how a source becomes a value, for environment values,
// files and values embedded in structured documents alike.
type valueResolver struct {
	gitScalar func(gitPath, encoding string) (string, error)
	secretRef func(DirectSecretRef, string) (policy.Projection, error)
	certRef   func(CertificateRef, string) (policy.Projection, error)
}

func (r valueResolver) resolve(vf ValueFrom) (compiledValue, error) {
	switch {
	case vf.GitPath != "":
		val, err := r.gitScalar(vf.GitPath, vf.Encoding)
		return compiledValue{static: val}, err
	case vf.SecretRef != nil:
		p, err := r.secretRef(*vf.SecretRef, vf.Encoding)
		return compiledValue{secret: &p}, err
	case vf.CertificateRef != nil:
		p, err := r.certRef(*vf.CertificateRef, vf.Encoding)
		return compiledValue{secret: &p}, err
	}
	return compiledValue{}, errors.New("valueFrom requires a source")
}

func (set Set) compileOneInstance(
	inst Instance,
	configs map[MetadataKey]ConfigurationSpec,
	certs map[MetadataKey]bool,
	providers map[MetadataKey]SecretProviderSpec,
	protected map[providerKey]bool,
	brokerProviders []string,
	mapped map[MetadataKey][]ForeignDocument,
) (CompiledInstanceConfig, error) {
	project := inst.Metadata.Project
	result := CompiledInstanceConfig{
		StaticEnv: make(map[string]string),
	}
	binding := &InstanceBinding{
		Project:         project,
		Instance:        inst.Metadata.Name,
		Provider:        policy.Doppler,
		Env:             make(map[string]string),
		Files:           make(map[string]string),
		FileActivations: make(map[string]string),
		Outputs:         make(map[string]policy.Projection),
	}

	var minRefresh time.Duration
	recordProvider := func(providerName string) {
		spec := providers[MetadataKey{project, providerName}]
		d := spec.RefreshDuration()
		if minRefresh == 0 || d < minRefresh {
			minRefresh = d
		}
	}

	resolveSecretRef := func(ref DirectSecretRef, encoding string) (policy.Projection, error) {
		owner := MetadataKey{project, ref.Provider}
		if _, exists := providers[owner]; !exists {
			return policy.Projection{}, errors.New("secretRef must select a declared same-project SecretProvider")
		}
		if protected[providerKey{provider: owner}] || protected[providerKey{owner, ref.Key}] {
			return policy.Projection{}, errors.New("workloads cannot select a protected purpose-bound credential")
		}
		if len(brokerProviders) != 0 && !slices.Contains(brokerProviders, ref.Provider) {
			return policy.Projection{}, errors.New("workload SecretProvider must be listed by IncusOps")
		}
		recordProvider(ref.Provider)
		return compileDirectProjection(project, ref, encoding, providers)
	}

	resolveCertRef := func(ref CertificateRef, encoding string) (policy.Projection, error) {
		if !certs[MetadataKey{project, ref.Name}] {
			return policy.Projection{}, errors.New("certificateRef must select a declared same-project Certificate")
		}
		p := policy.Projection{
			Certificate: &policy.CertificateSource{Name: ref.Name, Part: ref.Part},
			Encoding:    encoding,
		}
		if _, err := p.Plan(); err != nil {
			return policy.Projection{}, err
		}
		return p, nil
	}

	resolveGitScalar := func(gitPath, encoding string) (string, error) {
		if len(set.Assets) == 0 {
			// Assets may not yet be bound during offline schema-only decode.
			return "", nil
		}
		entry, ok := set.Assets[gitPath]
		if !ok || entry.IsDir {
			return "", fmt.Errorf("gitPath %q is not a regular file", gitPath)
		}
		return formatStaticScalar(entry.Data, encoding)
	}

	resolver := valueResolver{gitScalar: resolveGitScalar, secretRef: resolveSecretRef, certRef: resolveCertRef}
	seenEnv := make(map[string]bool)
	var claimedPaths []string
	if inst.Spec.Incus.Devices != nil {
		for _, device := range *inst.Spec.Incus.Devices {
			target := device["path"]
			if target != "/" && target != "" {
				claimedPaths = append(claimedPaths, target)
			}
		}
	}

	for _, ref := range inst.Spec.ConfigurationRefs {
		cfg := configs[MetadataKey{project, ref.Name}]

		// 1. Env projections (always Restart)
		for _, envName := range slices.Sorted(maps.Keys(cfg.Env)) {
			if seenEnv[envName] {
				return CompiledInstanceConfig{}, fmt.Errorf("duplicate env variable %q across configurationRefs", envName)
			}
			seenEnv[envName] = true
			proj := cfg.Env[envName]
			if proj.Value != nil {
				result.StaticEnv[envName] = *proj.Value
				continue
			}
			value, err := resolver.resolve(*proj.ValueFrom)
			if err != nil {
				return CompiledInstanceConfig{}, err
			}
			if value.secret == nil {
				result.StaticEnv[envName] = value.static
				continue
			}
			sel := value.secret.Selector()
			binding.Env[envName] = sel
			binding.Outputs[sel] = *value.secret
		}

		// 2. File / Tree projections
		for _, target := range slices.Sorted(maps.Keys(cfg.Files)) {
			for _, existing := range claimedPaths {
				if pathsOverlap(target, existing) {
					return CompiledInstanceConfig{}, fmt.Errorf("configuration file target %q overlaps with %q", target, existing)
				}
			}
			claimedPaths = append(claimedPaths, target)
			fp := cfg.Files[target]
			activation := defaultString(fp.Activation, policy.ActivationRestart)
			entry := fp.entry()
			if fp.ManifestMappingRef != nil {
				content := string(mapped[MetadataKey{project, fp.ManifestMappingRef.Name}][0].Content)
				entry = TreeEntry{Value: &content}
			}

			// Determine whether this outer target is a directory tree or single file.
			isTree := entry.Tree != nil || (entry.ValueFrom != nil && entry.ValueFrom.GitPath != "" && set.Assets[entry.ValueFrom.GitPath].IsDir)
			if !isTree {
				staticVal, secretProj, err := compileLeaf(entry, resolver)
				if err != nil {
					return CompiledInstanceConfig{}, err
				}
				if secretProj != nil {
					result.SecretFiles = append(result.SecretFiles, SecretMountProjection{
						Target:      target,
						Activation:  activation,
						IsTree:      false,
						SecretFiles: map[string]policy.Projection{target: *secretProj},
					})
				} else {
					result.StaticFiles = append(result.StaticFiles, StaticFileProjection{
						Target:     target,
						Activation: activation,
						IsTree:     false,
						Content:    staticVal,
					})
				}
				continue
			}

			// Expand tree recursively, detecting collisions and transitive sensitivity.
			staticMap := make(map[string]string)
			secretMap := make(map[string]policy.Projection)
			if err := set.expandTree(entry, staticMap, secretMap, mapped, project, resolver); err != nil {
				return CompiledInstanceConfig{}, err
			}
			if len(secretMap) > 0 {
				absStatic := make(map[string]string, len(staticMap))
				for rel, val := range staticMap {
					absStatic[path.Join(target, rel)] = val
				}
				absSecret := make(map[string]policy.Projection, len(secretMap))
				for rel, proj := range secretMap {
					absSecret[path.Join(target, rel)] = proj
				}
				result.SecretFiles = append(result.SecretFiles, SecretMountProjection{
					Target:      target,
					Activation:  activation,
					IsTree:      true,
					StaticFiles: absStatic,
					SecretFiles: absSecret,
				})
			} else {
				result.StaticFiles = append(result.StaticFiles, StaticFileProjection{
					Target:     target,
					Activation: activation,
					IsTree:     true,
					Files:      staticMap,
				})
			}
		}
	}

	// The binding's file grants are derived from the compiled secret mounts,
	// which are the one record of what each outer projection delivers.
	for _, sf := range result.SecretFiles {
		for target, projection := range sf.SecretFiles {
			selector := projection.Selector()
			binding.Files[target] = selector
			binding.FileActivations[target] = sf.Activation
			binding.Outputs[selector] = projection
		}
	}
	if len(binding.Env)+len(binding.Files) > 0 {
		mountRootSet := make(map[string]bool)
		for _, sf := range result.SecretFiles {
			if sf.IsTree {
				mountRootSet[sf.Target] = true
			} else {
				mountRootSet[path.Dir(sf.Target)] = true
			}
			if sf.Activation == policy.ActivationLive {
				binding.LiveTreeRoots = append(binding.LiveTreeRoots, sf.Target)
			}
			for absPath, content := range sf.StaticFiles {
				if binding.StaticTreeFiles == nil {
					binding.StaticTreeFiles = make(map[string]string)
				}
				binding.StaticTreeFiles[absPath] = content
			}
		}
		if len(mountRootSet) > 0 {
			binding.MountRoots = slices.Sorted(maps.Keys(mountRootSet))
		}
		binding.RefreshInterval = minRefresh
		result.Binding = binding
	}
	return result, nil
}

func (set Set) expandTree(
	entry TreeEntry,
	staticOut map[string]string,
	secretOut map[string]policy.Projection,
	mapped map[MetadataKey][]ForeignDocument,
	project string,
	resolver valueResolver,
) error {
	return walkFileTree("", 0, entry, func(rel string, depth int, leaf TreeEntry) error {
		if depth > maxTreeDepth {
			return errors.New("expanded tree exceeds maximum nesting depth")
		}
		if leaf.Tree != nil {
			return nil
		}
		return set.expandTreeLeaf(rel, leaf, staticOut, secretOut, mapped, project, resolver)
	})
}

func (set Set) expandTreeLeaf(
	relPrefix string,
	entry TreeEntry,
	staticOut map[string]string,
	secretOut map[string]policy.Projection,
	mapped map[MetadataKey][]ForeignDocument,
	project string,
	resolver valueResolver,
) error {
	checkCollision := func(rel string) error {
		for existing := range staticOut {
			if pathsOverlap("/"+rel, "/"+existing) {
				return fmt.Errorf("tree path %q overlaps with %q", rel, existing)
			}
		}
		for existing := range secretOut {
			if pathsOverlap("/"+rel, "/"+existing) {
				return fmt.Errorf("tree path %q overlaps with %q", rel, existing)
			}
		}
		if len(staticOut)+len(secretOut) >= maxTreeFiles {
			return errors.New("expanded tree exceeds maximum file count")
		}
		return nil
	}

	if entry.ManifestMappingRef != nil {
		docs := mapped[MetadataKey{project, entry.ManifestMappingRef.Name}]
		for _, doc := range docs {
			id, err := doc.Identity()
			if err != nil {
				return err
			}
			name, err := mappingFilename(id)
			if err != nil {
				return err
			}
			rel := name
			if relPrefix != "" {
				rel = path.Join(relPrefix, name)
			}
			if err := checkCollision(rel); err != nil {
				return err
			}
			if !validFileContent(string(doc.Content)) {
				return errors.New("mapped document exceeds size or encoding limits")
			}
			staticOut[rel] = string(doc.Content)
		}
		return nil
	}

	if entry.ValueFrom != nil && entry.ValueFrom.GitPath != "" {
		if asset, ok := set.Assets[entry.ValueFrom.GitPath]; ok && asset.IsDir {
			for _, subRel := range slices.Sorted(maps.Keys(asset.Files)) {
				rel := subRel
				if relPrefix != "" {
					rel = path.Join(relPrefix, subRel)
				}
				if err := checkCollision(rel); err != nil {
					return err
				}
				val, err := formatStaticScalar(asset.Files[subRel], entry.ValueFrom.Encoding)
				if err != nil {
					return err
				}
				staticOut[rel] = val
			}
			return nil
		}
	}

	if relPrefix == "" {
		return errors.New("tree leaf requires a relative name")
	}
	if err := checkCollision(relPrefix); err != nil {
		return err
	}
	staticVal, secretProj, err := compileLeaf(entry, resolver)
	if err != nil {
		return err
	}
	if secretProj != nil {
		secretOut[relPrefix] = *secretProj
	} else {
		staticOut[relPrefix] = staticVal
	}
	return nil
}

// compileLeaf compiles one file: a literal, one resolved value, or a
// structured document whose embedded values resolve through the same resolver.
func compileLeaf(entry TreeEntry, resolver valueResolver) (string, *policy.Projection, error) {
	if entry.Value != nil {
		return *entry.Value, nil, nil
	}
	if entry.ValueFrom != nil {
		value, err := resolver.resolve(*entry.ValueFrom)
		return value.static, value.secret, err
	}
	format := policy.FormatYAML
	raw := entry.YAML
	if len(entry.JSON) > 0 {
		format = policy.FormatJSON
		raw = entry.JSON
	}
	inputs := make(map[string]policy.Projection)
	transformed, err := compileStructuredDoc(raw, func(vf ValueFrom) (any, error) {
		value, err := resolver.resolve(vf)
		if err != nil {
			return nil, err
		}
		if value.secret == nil {
			return value.static, nil
		}
		id := "in_" + strconv.Itoa(len(inputs))
		inputs[id] = *value.secret
		return map[string]any{"$input": id}, nil
	})
	if err != nil {
		return "", nil, err
	}
	body, err := json.Marshal(transformed)
	if err != nil {
		return "", nil, err
	}
	if len(inputs) > 0 {
		p := policy.Projection{
			Structured: &policy.StructuredProjection{
				Format: format,
				Body:   body,
				Inputs: inputs,
			},
		}
		if _, err := p.Plan(); err != nil {
			return "", nil, err
		}
		return "", &p, nil
	}
	// Purely non-secret structured document: render deterministically now.
	p := policy.Projection{
		Structured: &policy.StructuredProjection{
			Format: format,
			Body:   body,
		},
	}
	plan, err := p.Plan()
	if err != nil {
		return "", nil, err
	}
	rendered, err := plan.RenderStructured(nil)
	return rendered, nil, err
}

func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
