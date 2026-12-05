package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

type nativeFixture struct {
	incus.InstanceServer
	pool string
}

func (f nativeFixture) writeVolume(volume, name string, data []byte, mode int, kind string) error {
	return f.CreateStorageVolumeFile(f.pool, "custom", volume, "/"+name, incus.InstanceFileArgs{Content: bytes.NewReader(data), Mode: mode, Type: kind})
}

func (f nativeFixture) readVolume(volume, name string, limit int64) ([]byte, error) {
	file, _, err := f.GetStorageVolumeFile(f.pool, "custom", volume, "/"+name)
	if err != nil {
		return nil, err
	}
	return readFixtureFile(file, limit)
}

func (f nativeFixture) createVolume(name string) error {
	return f.CreateStoragePoolVolume(f.pool, api.StorageVolumesPost{Name: name, Type: "custom", ContentType: "filesystem", StorageVolumePut: api.StorageVolumePut{Config: map[string]string{"security.shifted": "true"}}})
}

func (f nativeFixture) deleteVolume(name string) error {
	err := f.DeleteStoragePoolVolume(f.pool, "custom", name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (f nativeFixture) deleteProjectedFiles(controller string) error {
	volumes, err := f.GetStoragePoolVolumes(f.pool)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		if v.Type == "custom" && v.ContentType == "filesystem" && len(v.UsedBy) == 0 &&
			strings.HasPrefix(v.Name, "ops-file-") && v.Config["user.incus-ops.file-owner"] == controller {
			err = errors.Join(err, f.deleteVolume(v.Name))
		}
	}
	return err
}

func wait(op incus.Operation, err error) error {
	if err != nil {
		return err
	}
	return op.Wait()
}

func power(c incus.InstanceServer, name, action string) error {
	return wait(c.UpdateInstanceState(name, api.InstanceStatePut{Action: action, Timeout: 15}, ""))
}

func await(ctx context.Context, budget time.Duration, done func() bool) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
	for {
		if done() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func clientIdentity(admin incus.InstanceServer, project string) ([]byte, []byte, string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, "", err
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<60))
	if err != nil {
		return nil, nil, "", err
	}
	x := &x509.Certificate{SerialNumber: serial, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, x, x, pub, priv)
	if err != nil {
		return nil, nil, "", err
	}
	key, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, "", err
	}
	hash := sha256.Sum256(der)
	cert := api.CertificatePut{Name: "fixture-reconcile", Type: api.CertificateTypeClient, Certificate: base64.StdEncoding.EncodeToString(der)}
	if project != "" {
		cert.Restricted, cert.Projects = true, []string{project}
	}
	if err := admin.CreateCertificate(api.CertificatesPost{CertificatePut: cert}); err != nil {
		return nil, nil, "", err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), hex.EncodeToString(hash[:]), nil
}

func instanceFile(native incus.InstanceServer, name, path string) ([]byte, error) {
	file, _, err := native.GetInstanceFile(name, path)
	if err != nil {
		return nil, err
	}
	return readFixtureFile(file, 256<<10)
}

func readFixtureFile(reader io.ReadCloser, limit int64) ([]byte, error) {
	data, readErr := io.ReadAll(io.LimitReader(reader, limit+1))
	if err := errors.Join(readErr, reader.Close()); err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("fixture file exceeds the read limit")
	}
	return data, nil
}

func instanceFileMatches(native incus.InstanceServer, name, path, want string) bool {
	data, err := instanceFile(native, name, path)
	return err == nil && string(data) == want
}

func (f nativeFixture) launchContract(instance *api.Instance) ([]byte, error) {
	const volume = "ops-launch-contracts"
	source := instance.ExpandedDevices["ops-launch"]["source"]
	parent, dir, ok := strings.Cut(source, "/")
	if !ok || parent != volume || filepath.Base(dir) != dir || dir == "." || dir == ".." {
		return nil, errors.New("invalid disposable launch contract path")
	}
	return f.readVolume(volume, dir+"/contract.json", 65536)
}
