// Package diskimage prepares split Incus VM images without access to Incus credentials.
package diskimage

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mikelolasagasti/xz"
)

const (
	maxArtifact    = 8 << 30
	maxVirtualDisk = 128 << 30
)

var (
	ErrSource = errors.New("disk source is outside the configured HTTPS origins")
	ErrFetch  = errors.New("disk download failed or exceeded its limit")
	ErrDigest = errors.New("disk download SHA-256 mismatch")
	ErrFormat = errors.New("disk is not a supported standalone QCOW2")
)

// Prepare writes a private staging directory with metadata.tar.gz and rootfs.img.
// The parent must belong to the staging worker. The caller owns cleanup after success.
func Prepare(ctx context.Context, parent, rawURL, expected, compression, arch string, origins []string) (string, error) {
	return prepare(ctx, parent, rawURL, expected, compression, arch, origins, nil, maxArtifact)
}

func prepare(ctx context.Context, parent, rawURL, expected, compression, arch string, origins []string, transport http.RoundTripper, limit int64) (string, error) {
	if !slices.Contains([]string{"x86_64", "aarch64", "armv7l", "i686", "ppc64le", "riscv64", "s390x"}, arch) ||
		(compression != "none" && compression != "xz") {
		return "", ErrFormat
	}
	digest, err := hex.DecodeString(expected)
	if err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != expected {
		return "", ErrDigest
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil || req.URL.RawQuery != "" || req.URL.ForceQuery || !allowed(req.URL, origins) {
		return "", ErrSource
	}
	req.Header.Set("Accept-Encoding", "identity")
	if transport == nil {
		transport = &http.Transport{
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			DisableKeepAlives:     true,
		}
	}
	redirects := redirectOrigins(origins)
	client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !allowed(req.URL, redirects) {
			return ErrSource
		}
		// A previous hop may carry a signed URL. Do not forward it.
		req.Header.Del("Referer")
		return nil
	}}
	dir, err := os.MkdirTemp(parent, "disk-image-")
	if err != nil {
		return "", err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(dir)
		}
	}()
	download := filepath.Join(dir, "download")
	if err := fetch(client, req, download, expected, limit); err != nil {
		return "", err
	}
	root := filepath.Join(dir, "rootfs.img")
	if compression == "none" {
		err = os.Rename(download, root)
	} else {
		err = decompress(ctx, download, root, limit)
	}
	if err != nil {
		return "", err
	}
	if err := checkDisk(root); err != nil {
		return "", err
	}
	if compression == "xz" {
		if err := os.Remove(download); err != nil {
			return "", err
		}
	}
	if err := metadata(filepath.Join(dir, "metadata.tar.gz"), arch); err != nil {
		return "", err
	}
	keep = true
	return dir, nil
}

// githubAssetHosts are where GitHub release downloads redirect to.
var githubAssetHosts = []string{"https://release-assets.githubusercontent.com", "https://objects.githubusercontent.com"}

// redirectOrigins returns the origins a redirect may reach. An allowed
// https://github.com implies the two GitHub asset hosts for redirects only:
// the initial URL still has to be a configured origin.
func redirectOrigins(origins []string) []string {
	if !slices.Contains(origins, "https://github.com") {
		return origins
	}
	return append(slices.Clone(origins), githubAssetHosts...)
}

func allowed(target *url.URL, origins []string) bool {
	return target.Scheme == "https" && target.Hostname() != "" && target.User == nil && target.Opaque == "" &&
		target.Fragment == "" && !strings.ContainsAny(target.Path, "\\") &&
		slices.Contains(origins, "https://"+strings.ToLower(target.Host))
}

func fetch(client *http.Client, req *http.Request, path, expected string, limit int64) error {
	response, err := client.Do(req)
	if errors.Is(err, ErrSource) {
		return ErrSource
	}
	if err != nil {
		return ErrFetch
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK || response.ContentLength > limit ||
		(response.Header.Get("Content-Encoding") != "" && response.Header.Get("Content-Encoding") != "identity") {
		return ErrFetch
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	count, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, limit+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || count > limit {
		return ErrFetch
	}
	if hex.EncodeToString(hash.Sum(nil)) != expected {
		return ErrDigest
	}
	return nil
}

func decompress(ctx context.Context, source, destination string, limit int64) error {
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	reader, err := xz.NewReader(input, 64<<20)
	if err != nil {
		return ErrFormat
	}
	count, copyErr := io.Copy(out, io.LimitReader(contextReader{ctx, reader}, limit+1))
	if count > limit || copyErr != nil {
		return ErrFormat
	}
	return out.Close()
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}

func checkDisk(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	var header [104]byte
	if _, err := io.ReadFull(file, header[:72]); err != nil || string(header[:4]) != "QFI\xfb" {
		return ErrFormat
	}
	version := binary.BigEndian.Uint32(header[4:8])
	bits := binary.BigEndian.Uint32(header[20:24])
	size := binary.BigEndian.Uint64(header[24:32])
	if (version != 2 && version != 3) || bits < 9 || bits > 21 || size == 0 || size > maxVirtualDisk ||
		binary.BigEndian.Uint64(header[8:16]) != 0 || binary.BigEndian.Uint32(header[16:20]) != 0 ||
		binary.BigEndian.Uint32(header[32:36]) != 0 {
		return ErrFormat
	}
	if version == 3 {
		// Incus receives only self-contained disks. Reject incompatible features,
		// including external data, extended L2 and non-default cluster compression.
		if _, err := io.ReadFull(file, header[72:]); err != nil || binary.BigEndian.Uint64(header[72:80]) != 0 {
			return ErrFormat
		}
		length := binary.BigEndian.Uint32(header[100:104])
		if length < 104 || length > uint32(1)<<bits {
			return ErrFormat
		}
	}
	return nil
}

func metadata(path, arch string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	zip := gzip.NewWriter(file)
	archive := tar.NewWriter(zip)
	data := "architecture: " + arch + "\ncreation_date: 1\n"
	err = archive.WriteHeader(&tar.Header{Name: "metadata.yaml", Mode: 0644, Size: int64(len(data))})
	if err == nil {
		_, err = io.WriteString(archive, data)
	}
	return errors.Join(err, archive.Close(), zip.Close(), file.Close())
}
