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
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"
)

const (
	maxImageMetadataBytes = 1 << 20
	maxOCIConfigBytes     = 256 << 10
	ociMetadataTimeout    = 5 * time.Second
)

var (
	ociFingerprint   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ErrOCILaunch     = errors.New("OCI launch arguments are unavailable or invalid")
	ErrOCINativeInit = errors.New("OCI application uses the native PID 1 path")
)

// OCIArgv reads the original launch arguments from an instance fetched before
// attaching the wrapper. Incus overrides the image arguments with the expanded
// oci.entrypoint when a profile or the instance supplies that setting.
func (c *Client) OCIArgv(ctx context.Context, instance *api.Instance) ([]string, error) {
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
		argv, err = c.imageProcessArgs(ctx, instance.Config["volatile.base_image"])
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

func (c *Client) imageProcessArgs(ctx context.Context, fingerprint string) ([]string, error) {
	if !ociFingerprint.MatchString(fingerprint) {
		return nil, ErrOCILaunch
	}
	conn, err := c.server.GetConnectionInfo()
	if err != nil {
		return nil, err
	}
	query := url.Values{"project": {c.project}}
	endpoint := fmt.Sprintf("%s/1.0/images/%s/export?%s", strings.TrimSuffix(conn.URL, "/"), fingerprint, query.Encode())
	ctx, cancel := context.WithTimeout(ctx, ociMetadataTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	response, err := c.server.DoHTTP(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK || response.Header.Get("X-Incus-Type") != "oci" {
		return nil, ErrOCILaunch
	}
	mediaType, params, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return nil, ErrOCILaunch
	}

	// Incus emits a gzip metadata archive as the first part, followed by the
	// root filesystem. Stop after the first part regardless of rootfs size.
	stream := io.LimitReader(response.Body, maxImageMetadataBytes+1)
	part, err := multipart.NewReader(stream, params["boundary"]).NextPart()
	if err != nil || part.FormName() != "metadata" {
		return nil, ErrOCILaunch
	}
	zip, err := gzip.NewReader(part)
	if err != nil {
		return nil, err
	}
	defer func() { _ = zip.Close() }()
	archive, err := io.ReadAll(io.LimitReader(zip, maxImageMetadataBytes+1))
	if err != nil {
		return nil, err
	}
	if len(archive) > maxImageMetadataBytes {
		return nil, ErrOCILaunch
	}
	return decodeOCIArgs(archive)
}

func decodeOCIArgs(data []byte) ([]string, error) {
	archive := tar.NewReader(bytes.NewReader(data))
	var argv []string
	var found bool
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if header.Name != "config.json" {
			continue
		}
		if found || header.Typeflag != tar.TypeReg || header.Size > maxOCIConfigBytes {
			return nil, ErrOCILaunch
		}
		found = true
		var config struct {
			Process struct {
				Args []string `json:"args"`
			} `json:"process"`
		}
		data, err := io.ReadAll(archive)
		if err != nil || !utf8.Valid(data) || json.Unmarshal(data, &config) != nil {
			return nil, ErrOCILaunch
		}
		argv = config.Process.Args
	}
	return argv, nil
}
