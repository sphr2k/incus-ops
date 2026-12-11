package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
)

type gitFixture struct {
	url, token, revision string
	ca                   []byte
	close                func()
}

func startGitFixture(addr, pool string, localFile bool) (gitFixture, error) {
	return startGitRecoveryFixture(addr, pool, localFile, "")
}

func startGitRecoveryFixture(addr, pool string, localFile bool, recovery string) (gitFixture, error) {
	entrypoint := shellquote.Join("/bin/sh", "-ec", fmt.Sprintf(`CHECK=$(printf "%%s" "$APP_KEY" | sha256sum); case "$CHECK" in %x*) ;; *) exit 88;; esac; test "$(cat /run/incus-ops/secrets/proof)" = "$APP_KEY"; test "$(cat /fixture-config.txt)" = "git-projected-config"; umask 077; printf ready > /tmp/fixture-ready; exec sleep 600`, sha256.Sum256([]byte(fixtureValue))))
	if recovery == "opt-out" {
		// Isolate crash policy from the application-specific projection
		// assertions covered by the normal recovery run.
		entrypoint = shellquote.Join("/bin/sh", "-ec", `printf ready > /tmp/fixture-ready; exec sleep 600`)
	}
	repository, digest, _ := strings.Cut(image, "@")
	providerName := "doppler"
	providerDocs := `---
{apiVersion: "incus-ops.io/v1alpha1",kind: "ManagementConfiguration",metadata: {name: "fixture-management"},spec: {
volumes: {"ops-broker-tokens": {directory: "private"}},
incus: {clientCertificate: {valueFrom: {volumeRef: {volume: "ops-broker-tokens",key: "incus-client.crt"}}},
clientKey: {valueFrom: {volumeRef: {volume: "ops-broker-tokens",key: "incus-client.key"}}}},
providers: {doppler: {token: {valueFrom: {volumeRef: {volume: "ops-broker-tokens",key: "doppler-token"}}}}}}}
---
{apiVersion: "incus-ops.io/v1alpha1",kind: "SecretProvider",metadata: {name: "doppler"},spec: {
type: "doppler",doppler: {project: "fixture",config: "dev"}}}
`
	if localFile {
		providerName = "fixture-local"
		providerDocs = `---
{apiVersion: "incus-ops.io/v1alpha1",kind: "SecretProvider",metadata: {name: "fixture-local"},spec: {
type: "localFile",localFile: {volume: "ops-broker-keys",directory: "private"}}}
`
	}
	configSpec := fmt.Sprintf(`env: {APP_KEY: {valueFrom: {secretRef: {provider: "%s",key: "%s"}}}},
files: {"/fixture-config.txt": {value: "git-projected-config"}, "/run/incus-ops/secrets/proof": {valueFrom: {secretRef: {provider: "%s",key: "%s"}}}}`, providerName, fixtureKey, providerName, fixtureKey)
	if recovery == "opt-out" {
		configSpec = `files: {"/fixture-config.txt": {value: "git-projected-config"}}`
	}
	manifest := fmt.Sprintf(`---
{apiVersion: "incus-ops.io/v1alpha1",kind: "StorageVolume",metadata: {name: "app-data"},spec: {pool: "%s"}}
---
{apiVersion: "incus-ops.io/v1alpha1",kind: "Configuration",metadata: {name: "fixture-config"},spec: {
%s
}}
---
{apiVersion: "incus-ops.io/v1alpha1",kind: "Instance",metadata: {name: "%s"},spec: {
powerState: "Running",rootLifecycle: "Disposable",allowRestart: true,
storagePool: "%s",mounts: {data: {volume: "app-data",path: "/keep"}},
source: {oci: {registry: "https://registry-1.docker.io",repository: "%s",digest: "%s"}},
configurationRefs: [{name: "fixture-config"}],
incus: {
 type: "container",architecture: "x86_64",profiles: [],config: {limits.cpu: "1",oci.entrypoint: %q},
}}}
`, pool, configSpec, workload, pool, repository, digest, entrypoint) + providerDocs
	if recovery != "" {
		manifest = strings.Replace(manifest, `apiVersion: "incus-ops.io/v1alpha1",kind: "Instance"`, `apiVersion: "incus-ops.io/v1alpha2",kind: "Instance"`, 1)
		policy := ""
		if recovery == "opt-out" {
			policy = "restartOnCrash: false,"
		}
		manifest = strings.Replace(manifest, `powerState: "Running",`, policy, 1)
	}
	commit, pack, err := fixturePack(manifest)
	if err != nil {
		return gitFixture{}, err
	}
	refs := packp.NewAdvRefs()
	refs.Head = &commit
	refs.References[sourceRef] = commit
	var advertisement bytes.Buffer
	advertisement.WriteString("001e# service=git-upload-pack\n0000")
	if err := refs.Encode(&advertisement); err != nil {
		return gitFixture{}, err
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return gitFixture{}, err
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP(addr)}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, priv)
	if err != nil {
		return gitFixture{}, err
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		return gitFixture{}, err
	}
	token := uuid.NewString() + uuid.NewString()
	s := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "x-access-token" || pass != token {
			w.Header().Set("WWW-Authenticate", "Basic")
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/info/refs":
			if r.Method != http.MethodGet || r.URL.Query().Get("service") != "git-upload-pack" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write(advertisement.Bytes())
		case "/git-upload-pack":
			if r.Method != http.MethodPost {
				http.NotFound(w, r)
				return
			}
			if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 65536)); err != nil {
				http.Error(w, "fixture upload-pack request too large", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			_, _ = w.Write(pack)
		default:
			http.NotFound(w, r)
		}
	})}, TLS: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}, MinVersion: tls.VersionTLS12}}
	s.StartTLS()
	return gitFixture{url: s.URL + "/", ca: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), token: token, revision: commit.String(), close: s.Close}, nil
}

// fixturePack builds a single synthetic Git commit without a checkout or a Git CLI.
func fixturePack(manifest string) (plumbing.Hash, []byte, error) {
	store := memory.NewStorage()
	blob := store.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)
	w, err := blob.Writer()
	if err != nil {
		return plumbing.ZeroHash, nil, err
	}
	_, writeErr := io.WriteString(w, manifest)
	closeErr := w.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return plumbing.ZeroHash, nil, err
	}
	blobHash, err := store.SetEncodedObject(blob)
	if err != nil {
		return plumbing.ZeroHash, nil, err
	}
	tree := &object.Tree{Entries: []object.TreeEntry{{Name: "fixture.yaml", Mode: filemode.Regular, Hash: blobHash}}}
	treeHash, err := storeFixtureObject(store, tree)
	if err != nil {
		return plumbing.ZeroHash, nil, err
	}
	signature := object.Signature{Name: "Fixture", Email: "fixture@example.test", When: time.Unix(0, 0).UTC()}
	commit := &object.Commit{Author: signature, Committer: signature, Message: "fixture\n", TreeHash: treeHash}
	commitHash, err := storeFixtureObject(store, commit)
	if err != nil {
		return plumbing.ZeroHash, nil, err
	}
	var pack bytes.Buffer
	pack.WriteString("0008NAK\n")
	if _, err := packfile.NewEncoder(&pack, store, false).Encode([]plumbing.Hash{commitHash, treeHash, blobHash}, 0); err != nil {
		return plumbing.ZeroHash, nil, err
	}
	return commitHash, pack.Bytes(), nil
}

func storeFixtureObject(store *memory.Storage, value interface {
	Encode(plumbing.EncodedObject) error
}) (plumbing.Hash, error) {
	encoded := store.NewEncodedObject()
	if err := value.Encode(encoded); err != nil {
		return plumbing.ZeroHash, err
	}
	return store.SetEncodedObject(encoded)
}
