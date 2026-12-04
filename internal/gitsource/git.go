package gitsource

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

const (
	maxTreeBytes = 2 << 20
	fetchedRef   = "refs/incus-ops/fetched"
)

func (source *Source) initialize(ctx context.Context) error {
	if _, err := source.run(ctx, nil, 4096, "init", "--bare", "--object-format=sha1", "--template="); err != nil {
		return commandError("unable to initialize private Git repository", err)
	}
	if !objectID.MatchString(source.config.Ref) {
		if _, err := source.run(ctx, nil, 0, "check-ref-format", source.config.Ref); err != nil {
			return commandError("invalid Git ref", err)
		}
	}
	return nil
}

func (source *Source) fetch(ctx context.Context) (string, error) {
	var env []string
	if source.config.TokenFile != "" {
		token, err := readToken(source.config.TokenFile)
		if err != nil {
			return "", err
		}
		header := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0="+header)
	}

	if _, err := source.run(ctx, env, 0,
		"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-auto-maintenance", "--no-write-fetch-head", "--",
		source.config.URL, "+"+source.config.Ref+":"+fetchedRef,
	); err != nil {
		return "", commandError("Git fetch failed; check repository access and ref", err)
	}
	output, err := source.run(ctx, nil, 128, "rev-parse", "--verify", fetchedRef+"^{commit}")
	if err != nil {
		return "", commandError("fetched Git ref does not resolve to a commit", err)
	}
	revision := strings.TrimSpace(string(output))
	if !objectID.MatchString(revision) ||
		(objectID.MatchString(source.config.Ref) && revision != source.config.Ref) {
		return "", errors.New("fetched commit does not match the requested revision")
	}
	return revision, nil
}

func readToken(name string) (string, error) {
	info, err := os.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("token file for Git must be a readable regular file")
	}
	file, err := os.Open(name)
	if err != nil {
		return "", errors.New("unable to open Git token file")
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(data) > 4096 {
		return "", errors.New("unable to read Git token file within size limit")
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) {
		return "", errors.New("token file for Git must contain one token")
	}
	return token, nil
}

func (source *Source) isAncestor(ctx context.Context, older, newer string) (bool, error) {
	_, err := source.run(ctx, nil, 0, "merge-base", "--is-ancestor", older, newer)
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, commandError("unable to verify Git history", err)
}

func (source *Source) readTree(ctx context.Context, revision string) ([][]byte, error) {
	tree := revision + "^{tree}"
	if source.config.Path != "." {
		tree = revision + ":" + source.config.Path
	}

	output, err := source.run(ctx, nil, maxTreeBytes, "ls-tree", "-r", "-z", "--full-tree", tree)
	if err != nil {
		return nil, commandError("unable to read Git manifest tree within size limit", err)
	}
	if len(output) == 0 {
		return nil, nil
	}
	if output[len(output)-1] != 0 {
		return nil, errors.New("invalid Git tree listing")
	}
	type blob struct {
		name, id string
	}
	blobs := make([]blob, 0)
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(output), "\x00"), "\x00") {
		line, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(line)
		if !ok || len(fields) != 3 || !objectID.MatchString(fields[2]) {
			return nil, errors.New("invalid Git tree entry")
		}
		switch fields[0] {
		case "100644", "100755":
			if fields[1] != "blob" {
				return nil, errors.New("expected a regular Git blob")
			}
		default:
			return nil, errors.New("manifest tree may only contain regular files and directories")
		}
		switch path.Ext(name) {
		case ".yaml", ".yml", ".json":
			blobs = append(blobs, blob{name: name, id: fields[2]})
			if len(blobs) > 128 {
				return nil, errors.New("manifest tree exceeds 128 files")
			}
		}
	}
	slices.SortFunc(blobs, func(a, b blob) int { return strings.Compare(a.name, b.name) })
	files := make([][]byte, 0, len(blobs))
	remaining := manifest.MaxInputBytes
	for _, entry := range blobs {
		data, err := source.run(ctx, nil, remaining, "cat-file", "blob", entry.id)
		if err != nil {
			return nil, commandError("unable to read Git manifest files within size limit", err)
		}
		remaining -= len(data)
		files = append(files, data)
	}
	return files, nil
}

type limitedBuffer struct {
	data  bytes.Buffer
	limit int
}

func (buffer *limitedBuffer) Write(data []byte) (int, error) {
	if len(data) > buffer.limit-buffer.data.Len() {
		return 0, errors.New("output from Git exceeds limit")
	}
	return buffer.data.Write(data)
}

func (source *Source) run(ctx context.Context, extraEnv []string, limit int, args ...string) ([]byte, error) {
	options := []string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always",
		"-c", "http.followRedirects=false",
		"-c", "fetch.fsckObjects=true",
	}
	if source.config.CAFile != "" {
		options = append(options, "-c", "http.sslCAInfo="+source.config.CAFile)
	}
	cmd := exec.CommandContext(ctx, source.git, append(options, args...)...)
	cancelProcessGroup(cmd)
	cmd.Dir = source.dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"LC_ALL=C",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
	}, extraEnv...)
	output := &limitedBuffer{limit: limit}
	cmd.Stdout = output
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return output.data.Bytes(), nil
}

// Git diagnostics can contain URLs, credentials or content from the remote.
func commandError(message string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", message, err)
	}
	return errors.New(message)
}
