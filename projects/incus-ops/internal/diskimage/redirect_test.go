package diskimage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"testing"
)

// redirectTransport answers github.com with a redirect to location and the
// redirect target with the disk. It makes no network connection.
type redirectTransport struct {
	location string
	disk     []byte
	reached  string
}

func (r *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response := &http.Response{Request: req, Header: make(http.Header)}
	switch req.URL.Host {
	case "github.com":
		response.StatusCode = http.StatusFound
		response.Header.Set("Location", r.location)
		response.Body = io.NopCloser(bytes.NewReader(nil))
	default:
		r.reached = req.URL.Host
		response.StatusCode = http.StatusOK
		response.ContentLength = int64(len(r.disk))
		response.Body = io.NopCloser(bytes.NewReader(r.disk))
	}
	return response, nil
}

func testDisk() []byte {
	disk := make([]byte, 512)
	copy(disk, "QFI\xfb")
	binary.BigEndian.PutUint32(disk[4:], 3)
	binary.BigEndian.PutUint32(disk[20:], 9)
	binary.BigEndian.PutUint64(disk[24:], 1<<20)
	binary.BigEndian.PutUint32(disk[100:], 104)
	return disk
}

func TestPrepareRedirectsFollowImpliedGitHubHosts(t *testing.T) {
	disk := testDisk()
	sum := sha256.Sum256(disk)
	expected := hex.EncodeToString(sum[:])
	for _, tc := range []struct {
		name     string
		location string
		want     error
		reached  string
	}{
		{name: "release assets", location: "https://release-assets.githubusercontent.com/asset?signature=fixture",
			reached: "release-assets.githubusercontent.com"},
		{name: "objects", location: "https://objects.githubusercontent.com/asset?signature=fixture",
			reached: "objects.githubusercontent.com"},
		{name: "other host", location: "https://evil.example/asset?signature=fixture", want: ErrSource},
		{name: "plain http asset host", location: "http://release-assets.githubusercontent.com/asset", want: ErrSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &redirectTransport{location: tc.location, disk: disk}
			path, err := prepare(context.Background(), t.TempDir(), "https://github.com/owner/repo/releases/download/v1/disk.img",
				expected, "none", "x86_64", []string{"https://github.com"}, transport, 1024)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("prepare() = %v", err)
				}
				if path == "" {
					t.Fatal("prepare() returned no staging directory")
				}
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("prepare() = %v, want %v", err, tc.want)
			}
			if transport.reached != tc.reached {
				t.Fatalf("redirect reached %q, want %q", transport.reached, tc.reached)
			}
		})
	}
}

func TestInitialURLOutsideConfiguredOriginsIsRefused(t *testing.T) {
	// The implied hosts are for redirects only: a download that starts on an
	// asset host is refused without any request.
	transport := &redirectTransport{disk: testDisk()}
	sum := sha256.Sum256(testDisk())
	_, err := prepare(context.Background(), t.TempDir(), "https://release-assets.githubusercontent.com/asset",
		hex.EncodeToString(sum[:]), "none", "x86_64", []string{"https://github.com"}, transport, 1024)
	if !errors.Is(err, ErrSource) || transport.reached != "" {
		t.Fatalf("prepare() = %v, reached %q", err, transport.reached)
	}
}
