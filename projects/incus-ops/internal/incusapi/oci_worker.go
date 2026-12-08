package incusapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

const ociWorkerInput = "/ops-image-input"

// PrepareOCIWorker transfers a verified local OCI layout. The worker has no
// network device and receives image bytes only, never registry credentials.
func (w *Writer) PrepareOCIWorker(ctx context.Context, fingerprint, pool string, owner uuid.UUID,
	source, architecture, layout string, authorize func(context.Context) error,
) (string, func(), error) {
	if w.member != "" {
		return "", nil, ErrClusterMember
	}
	if authorize == nil || !filepath.IsAbs(layout) || w.LocalOCIImage(ctx, fingerprint, "", false) != nil {
		return "", nil, ErrOCIImage
	}
	name, put, err := w.ociWorkerPlan(fingerprint, pool, owner, source, architecture)
	if err != nil {
		return "", nil, err
	}
	files := map[string]int64{"metadata.tar.gz": 8 << 20, "rootfs.tar.gz": 5 << 30}
	return w.prepareImageWorker(ctx, fingerprint, name, put, 0, files,
		func(ctx context.Context, name string) error { return w.uploadOCILayout(ctx, name, layout) }, authorize)
}

func (w *Writer) RemovePreparedOCIWorker(ctx context.Context, fingerprint, pool string, owner uuid.UUID, source, arch string) {
	if w.member != "" {
		return
	}
	if name, put, err := w.ociWorkerPlan(fingerprint, pool, owner, source, arch); err == nil {
		w.removeDiskWorker(ctx, name, fingerprint, put)
	}
}

func (w *Writer) ociWorkerPlan(fingerprint, pool string, owner uuid.UUID, source, architecture string) (string, api.InstancePut, error) {
	if !ociFingerprint.MatchString(fingerprint) || !ociFingerprint.MatchString(source) || owner == uuid.Nil || pool == "" {
		return "", api.InstancePut{}, ErrOCIImage
	}
	args := []string{BootstrapBinary, "prepare-oci", "--layout", ociWorkerInput, "--staging", diskWorkerStage, "--architecture", architecture}
	identity, err := json.Marshal([]any{w.Project(), owner, source, fingerprint, pool, args})
	if err != nil {
		return "", api.InstancePut{}, ErrOCIImage
	}
	sum := sha256.Sum256(identity)
	name := "ops-image-" + hex.EncodeToString(sum[:24])
	put := api.InstancePut{
		Config: api.ConfigMap{BootstrapOwnerKey: owner.String(), "user.incus-ops.disk-worker": hex.EncodeToString(sum[:]),
			"boot.autostart": "false", "security.privileged": "false", "security.nesting": "false",
			"security.guestapi": "false", "security.idmap.isolated": "true", "limits.memory": "512MiB",
			"limits.cpu": "1", "oci.uid": "0", "oci.gid": "0", "oci.entrypoint": shellquote.Join(args...), "oci.cwd": "/"},
		Devices:  api.DevicesMap{"root": {"type": "disk", "path": "/", "pool": pool}},
		Profiles: []string{},
	}
	return name, put, nil
}

func (w *Writer) uploadOCILayout(ctx context.Context, name, layout string) error {
	client := w.server.WithContext(ctx)
	for _, directory := range []string{ociWorkerInput, ociWorkerInput + "/blobs", ociWorkerInput + "/blobs/sha256"} {
		body, info, err := client.GetInstanceFile(name, directory)
		if body != nil {
			_ = body.Close()
		}
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			err = client.CreateInstanceFile(name, directory, incus.InstanceFileArgs{
				Content: strings.NewReader(""), Type: "directory", Mode: 0700,
			})
		} else if err == nil && !bootstrapAttributes(info, "directory", 0, 0, 0700) {
			return ErrOCIImage
		}
		if err != nil {
			return ErrOCIImage
		}
	}
	entries, err := os.ReadDir(filepath.Join(layout, "blobs", "sha256"))
	if err != nil || len(entries) == 0 || len(entries) > 130 {
		return ErrOCIImage
	}
	budget := int64(2<<30) + (8 << 20)
	for _, entry := range entries {
		if !ociFingerprint.MatchString(entry.Name()) || !entry.Type().IsRegular() {
			return ErrOCIImage
		}
		size, err := uploadOCIFile(client, name, layout, "blobs/sha256/"+entry.Name(), budget)
		if err != nil {
			return err
		}
		budget -= size
	}
	for _, file := range []string{"oci-layout", "index.json"} {
		if _, err := uploadOCIFile(client, name, layout, file, 1<<20); err != nil {
			return err
		}
	}
	return nil
}

func uploadOCIFile(client incus.InstanceServer, name, layout, file string, limit int64) (int64, error) {
	in, err := os.Open(filepath.Join(layout, file))
	if err != nil {
		return 0, ErrOCIImage
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return 0, ErrOCIImage
	}
	err = client.CreateInstanceFile(name, ociWorkerInput+"/"+file, incus.InstanceFileArgs{
		Content: io.NewSectionReader(in, 0, info.Size()), Type: "file", Mode: 0600,
	})
	if err != nil {
		return 0, ErrOCIImage
	}
	return info.Size(), nil
}
