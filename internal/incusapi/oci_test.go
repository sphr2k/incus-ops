package incusapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lxc/incus/v7/shared/api"
)

func TestOCIArgvReadsOnlyProjectScopedImageMetadata(t *testing.T) {
	fingerprint := strings.Repeat("a", 64)
	argv := []string{"fixture-app", "", "two words", "a\"b'c", "\\x", "雪"}
	data, err := json.Marshal(map[string]any{"process": map[string]any{"args": argv, "env": []string{"IMAGE_ENV=synthetic"}}})
	if err != nil {
		t.Fatal(err)
	}
	metadata := encodeOCIMetadata(t, &tar.Header{Name: "config.json", Size: int64(len(data)), Mode: 0644}, data)
	client := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1.0" {
			replyServer(w)
			return
		}
		if r.URL.Path != "/1.0/images/"+fingerprint+"/export" {
			t.Error("query did not select the original local image")
			replyError(w, http.StatusBadRequest)
			return
		}
		writer := multipart.NewWriter(w)
		w.Header().Set("X-Incus-Type", "oci")
		w.Header().Set("Content-Type", writer.FormDataContentType())
		part, err := writer.CreateFormFile("metadata", "metadata.tar.gz")
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := part.Write(metadata); err != nil {
			t.Error(err)
			return
		}
		if _, err := writer.CreateFormFile("rootfs", "rootfs.tar.gz"); err != nil {
			t.Error(err)
			return
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
			t.Error("OCI argument extraction did not close the export stream")
		}
	})
	native := &api.Instance{Type: "container", InstancePut: api.InstancePut{Config: map[string]string{
		"image.type": "oci", "volatile.base_image": fingerprint,
	}}}
	actual, err := client.OCIArgv(t.Context(), native)
	if err != nil || !slices.Equal(actual, argv) {
		t.Fatalf("original image launch lost arguments: %v", err)
	}
}

func TestOCIArgvUsesNativeOverride(t *testing.T) {
	for _, test := range []struct {
		name       string
		entrypoint string
		want       []string
		err        error
	}{
		{"literal argv", `fixture-app '' "two words" '$VARIABLE' '\x' "雪"`, []string{"fixture-app", "", "two words", "$VARIABLE", "\\x", "雪"}, nil},
		{"native init command", `/sbin/init`, nil, ErrOCINativeInit},
		{"malformed quoting", `app 'SYNTHETIC_PRIVATE`, nil, ErrOCILaunch},
		{"empty executable", `''`, nil, ErrOCILaunch},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := new(Client)
			instance := &api.Instance{Type: "container", ExpandedConfig: map[string]string{
				"volatile.container.oci": "true", "oci.entrypoint": test.entrypoint,
			}}
			got, err := client.OCIArgv(t.Context(), instance)
			if !errors.Is(err, test.err) || !slices.Equal(got, test.want) {
				t.Fatalf("unexpected launch result: %v", err)
			}
		})
	}
}

func TestOCIArgvRejectsNonRegularConfig(t *testing.T) {
	metadata := encodeOCIMetadata(t, &tar.Header{Name: "config.json", Typeflag: tar.TypeSymlink, Linkname: "outside"}, nil)
	client := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1.0" {
			replyServer(w)
			return
		}
		writer := multipart.NewWriter(w)
		defer func() { _ = writer.Close() }()
		w.Header().Set("X-Incus-Type", "oci")
		w.Header().Set("Content-Type", writer.FormDataContentType())
		part, err := writer.CreateFormFile("metadata", "metadata.tar.gz")
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = part.Write(metadata)
	})
	native := &api.Instance{Type: "container", InstancePut: api.InstancePut{Config: map[string]string{
		"image.type": "oci", "volatile.base_image": strings.Repeat("a", 64),
	}}}
	if argv, err := client.OCIArgv(t.Context(), native); argv != nil || !errors.Is(err, ErrOCILaunch) {
		t.Fatalf("invalid OCI metadata accepted: %v", err)
	}
}

func encodeOCIMetadata(t *testing.T, header *tar.Header, data []byte) []byte {
	t.Helper()
	var result bytes.Buffer
	zip := gzip.NewWriter(&result)
	archive := tar.NewWriter(zip)
	if err := archive.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(archive.Close(), zip.Close()); err != nil {
		t.Fatal(err)
	}
	return result.Bytes()
}
