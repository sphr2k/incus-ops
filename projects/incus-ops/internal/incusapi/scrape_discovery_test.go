package incusapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/pkg/sftp"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestDiscoveryFileAtomicReplacementAndIdempotence(t *testing.T) {
	dir := t.TempDir()
	serverConn, clientConn := net.Pipe()
	defer func() { _ = serverConn.Close() }()
	defer func() { _ = clientConn.Close() }()
	server, err := sftp.NewServer(serverConn)
	if err != nil {
		t.Fatal(err)
	}
	serverStopped := make(chan error, 1)
	go func() { serverStopped <- server.Serve() }()
	fs, err := sftp.NewClientPipe(clientConn, clientConn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = fs.Close()
		_ = server.Close()
		if err := <-serverStopped; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("SFTP fixture: %v", err)
		}
	}()

	file := filepath.Join(dir, manifest.ScrapeDiscoveryFilename)
	first := []byte("[]")
	second, err := json.Marshal([]string{string(bytes.Repeat([]byte("x"), 256*1024))})
	if err != nil {
		t.Fatal(err)
	}
	if err := replaceDiscoveryFile(fs, dir, first); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		close(started)
		for {
			actual, err := os.ReadFile(file)
			if err != nil {
				result <- err
				return
			}
			if !bytes.Equal(actual, first) && !bytes.Equal(actual, second) {
				result <- errors.New("reader observed a partial or mixed discovery file")
				return
			}
			select {
			case <-done:
				result <- nil
				return
			default:
			}
		}
	}()
	<-started
	err = replaceDiscoveryFile(fs, dir, second)
	close(done)
	if err := errors.Join(err, <-result); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, second) {
		t.Fatalf("published data mismatch: %v", err)
	}
	if err := replaceDiscoveryFile(fs, dir, second); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(file)
	if err != nil || !os.SameFile(before, after) || after.Mode().Perm() != 0644 {
		t.Fatalf("unchanged data replaced the file or changed its mode: %v", err)
	}
}
