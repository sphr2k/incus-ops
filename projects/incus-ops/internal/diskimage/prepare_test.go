package diskimage

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareDisk(t *testing.T) {
	disk := make([]byte, 512)
	copy(disk, "QFI\xfb")
	binary.BigEndian.PutUint32(disk[4:], 3)
	binary.BigEndian.PutUint32(disk[20:], 9)
	binary.BigEndian.PutUint64(disk[24:], 1<<20)
	binary.BigEndian.PutUint32(disk[100:], 104)
	for _, tc := range []struct {
		name        string
		mutate      func([]byte)
		wrongDigest bool
		redirect    bool
		limit       int64
		want        error
	}{
		{name: "standalone", limit: 1024},
		{name: "signed redirect", redirect: true, limit: 1024},
		{name: "backing file", mutate: func(d []byte) { binary.BigEndian.PutUint64(d[8:], 104) }, limit: 1024, want: ErrFormat},
		{name: "external data", mutate: func(d []byte) { binary.BigEndian.PutUint64(d[72:], 4) }, limit: 1024, want: ErrFormat},
		{name: "digest mismatch", wrongDigest: true, limit: 1024, want: ErrDigest},
		{name: "download limit", limit: 511, want: ErrFetch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := append([]byte(nil), disk...)
			if tc.mutate != nil {
				tc.mutate(data)
			}
			sum := fmt.Sprintf("%x", sha256.Sum256(data))
			if tc.wrongDigest {
				sum = strings.Repeat("0", 64)
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.redirect && r.URL.Path == "/disk" {
					http.Redirect(w, r, "/asset?signature=fixture", http.StatusFound)
					return
				}
				_, _ = w.Write(data)
			}))
			defer server.Close()
			parent := t.TempDir()
			path, err := prepare(context.Background(), parent, server.URL+"/disk", sum, "none", "x86_64", []string{server.URL}, server.Client().Transport, tc.limit)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Prepare() = %v, want %v", err, tc.want)
			}
			if err != nil {
				entries, err := os.ReadDir(parent)
				if err != nil || len(entries) != 0 {
					t.Fatalf("staging after error = %v, %v", entries, err)
				}
				return
			}
			for _, name := range []string{"rootfs.img", "metadata.tar.gz"} {
				if _, err := os.Stat(filepath.Join(path, name)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPrepareRejectsUnlistedRedirect(t *testing.T) {
	destination := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unlisted origin received a request")
	}))
	defer destination.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL+"/disk?signature=fixture", http.StatusFound)
	}))
	defer server.Close()
	_, err := prepare(context.Background(), t.TempDir(), server.URL+"/disk", strings.Repeat("0", 64), "none", "x86_64", []string{server.URL}, server.Client().Transport, 1024)
	if !errors.Is(err, ErrSource) {
		t.Fatalf("redirect returned %v", err)
	}
}
