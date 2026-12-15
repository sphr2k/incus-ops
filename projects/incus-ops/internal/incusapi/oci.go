package incusapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"
)

const (
	maxImageMetadataBytes = 1 << 20
	maxOCIConfigBytes     = 256 << 10
	// The first part of an export from a member across a WAN link can take
	// longer than a LAN read; a short limit made each pass fail and retry.
	ociMetadataTimeout = requestTimeout
)

var (
	ociFingerprint     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ErrOCIImageMissing = errors.New("OCI image metadata is no longer available")
	ErrOCILaunch       = errors.New("OCI launch arguments are unavailable or invalid")
	ErrOCINativeInit   = errors.New("OCI application uses the native PID 1 path")
)

// OCIImageDefaults reuses successful reads of immutable image metadata
// within this project client. Profiles, instance state and image availability
// for a rebuild are always checked separately.
func (c *Client) OCIImageDefaults(ctx context.Context, fingerprint string) (api.ConfigMap, error) {
	c.defaultsMu.Lock()
	cached := c.imageDefaults[fingerprint]
	c.defaultsMu.Unlock()
	if cached != nil {
		return maps.Clone(cached), nil
	}
	process, err := c.OCIImageProcess(ctx, fingerprint)
	if err != nil {
		return nil, err
	}
	defaults := process.Defaults()
	c.defaultsMu.Lock()
	defer c.defaultsMu.Unlock()
	if c.imageDefaults == nil {
		c.imageDefaults = make(map[string]api.ConfigMap)
	}
	// Bound memory across successive rollouts of a long-lived client.
	if len(c.imageDefaults) >= 64 {
		for key := range c.imageDefaults {
			delete(c.imageDefaults, key)
			break
		}
	}
	c.imageDefaults[fingerprint] = maps.Clone(defaults)
	return defaults, nil
}

// OCIArgv reads the original launch arguments from an instance fetched before
// attaching the wrapper. Incus overrides the image arguments with the expanded
// oci.entrypoint when a profile or the instance supplies that setting.
func (c *Client) OCIArgv(ctx context.Context, instance *api.Instance) ([]string, error) {
	return ociArgv(ctx, instance, func() (OCIProcess, error) {
		return c.OCIImageProcess(ctx, instance.Config["volatile.base_image"])
	})
}

// LaunchArgs validates the instance entrypoint against already-read immutable
// process metadata for its image.
func (p OCIProcess) LaunchArgs(ctx context.Context, instance *api.Instance) ([]string, error) {
	return ociArgv(ctx, instance, func() (OCIProcess, error) { return p, nil })
}

func ociArgv(ctx context.Context, instance *api.Instance, imageProcess func() (OCIProcess, error)) ([]string, error) {
	if instance == nil || instance.Type != string(api.InstanceTypeContainer) ||
		(instance.Config["image.type"] != "oci" && !util.IsTrue(instance.ExpandedConfig["volatile.container.oci"])) {
		return nil, ErrOCILaunch
	}

	var argv []string
	var err error
	if entrypoint := instance.ExpandedConfig["oci.entrypoint"]; entrypoint != "" {
		// Use the same parser as Incus 7.7. This performs no variable expansion
		// or evaluation and retains the original structured argument boundaries.
		argv, err = shellquote.Split(entrypoint)
	} else {
		var process OCIProcess
		process, err = imageProcess()
		argv = process.Args
	}
	if err != nil || len(argv) == 0 || argv[0] == "" {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrOCILaunch
	}
	for _, arg := range argv {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return nil, ErrOCILaunch
		}
	}
	// Incus starts these paths directly as container PID 1. Substituting
	// our normal entrypoint would silently switch them to lxc.execute.cmd.
	switch argv[0] {
	case "/init", "/sbin/init", "/s6-init", "/usr/bin/init":
		return nil, ErrOCINativeInit
	}
	return argv, nil
}

type OCIProcess struct {
	Args []string `json:"args"`
	Cwd  string   `json:"cwd"`
	User struct {
		UID uint32 `json:"uid"`
		GID uint32 `json:"gid"`
	} `json:"user"`
}

// Defaults mirrors the config fields populated by the pinned Incus OCI import.
func (p OCIProcess) Defaults() api.ConfigMap {
	config := api.ConfigMap{"oci.uid": strconv.FormatUint(uint64(p.User.UID), 10), "oci.gid": strconv.FormatUint(uint64(p.User.GID), 10)}
	if len(p.Args) > 0 {
		config["oci.entrypoint"] = shellquote.Join(p.Args...)
	}
	if p.Cwd != "" {
		config["oci.cwd"] = p.Cwd
	}
	return config
}

func (c *Client) OCIImageProcess(ctx context.Context, fingerprint string) (OCIProcess, error) {
	if !ociFingerprint.MatchString(fingerprint) {
		return OCIProcess{}, ErrOCILaunch
	}
	conn, err := c.server.GetConnectionInfo()
	if err != nil {
		return OCIProcess{}, err
	}
	query := url.Values{"project": {c.project}}
	endpoint := fmt.Sprintf("%s/1.0/images/%s/export?%s", strings.TrimSuffix(conn.URL, "/"), fingerprint, query.Encode())
	ctx, cancel := context.WithTimeout(ctx, ociMetadataTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return OCIProcess{}, err
	}
	response, err := c.server.DoHTTP(req)
	if err != nil {
		return OCIProcess{}, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return OCIProcess{}, errors.Join(ErrOCILaunch, ErrOCIImageMissing)
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("X-Incus-Type") != "oci" {
		return OCIProcess{}, ErrOCILaunch
	}
	mediaType, params, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return OCIProcess{}, ErrOCILaunch
	}

	// Incus emits a gzip metadata archive as the first part, followed by the
	// root filesystem. Stop after the first part regardless of rootfs size.
	stream := io.LimitReader(response.Body, maxImageMetadataBytes+1)
	part, err := multipart.NewReader(stream, params["boundary"]).NextPart()
	if err != nil || part.FormName() != "metadata" {
		return OCIProcess{}, ErrOCILaunch
	}
	zip, err := gzip.NewReader(part)
	if err != nil {
		return OCIProcess{}, err
	}
	defer func() { _ = zip.Close() }()
	archive, err := io.ReadAll(io.LimitReader(zip, maxImageMetadataBytes+1))
	if err != nil {
		return OCIProcess{}, err
	}
	if len(archive) > maxImageMetadataBytes {
		return OCIProcess{}, ErrOCILaunch
	}
	return decodeOCIProcess(archive)
}

func decodeOCIProcess(data []byte) (OCIProcess, error) {
	archive := tar.NewReader(bytes.NewReader(data))
	var process OCIProcess
	var found bool
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return OCIProcess{}, err
		}
		if header.Name != "config.json" {
			continue
		}
		if found || header.Typeflag != tar.TypeReg || header.Size > maxOCIConfigBytes {
			return OCIProcess{}, ErrOCILaunch
		}
		found = true
		var config struct {
			Process *OCIProcess `json:"process"`
		}
		data, err := io.ReadAll(archive)
		if err != nil || !utf8.Valid(data) || json.Unmarshal(data, &config) != nil || config.Process == nil {
			return OCIProcess{}, ErrOCILaunch
		}
		process = *config.Process
	}
	if !found {
		return OCIProcess{}, ErrOCILaunch
	}
	return process, nil
}
