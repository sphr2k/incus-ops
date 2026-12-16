package bootstrap

import (
	"bytes"
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
)

// fakeCredentialVolume keeps the files of the credentials volume in memory.
// Names are volume-relative, as in the volume's files.
type fakeCredentialVolume struct {
	files       map[string][]byte
	directories []string
	written     []string
	removed     []string
}

func (f *fakeCredentialVolume) Read(_ context.Context, name string, _, _ uint32, _, _ int) ([]byte, error) {
	data, ok := f.files[strings.TrimPrefix(name, "/")]
	if !ok {
		return nil, api.StatusErrorf(http.StatusNotFound, "not found")
	}
	return bytes.Clone(data), nil
}

func (f *fakeCredentialVolume) Replace(_ context.Context, name string, _, _ uint32, _ int, data []byte) error {
	key := strings.TrimPrefix(name, "/")
	f.files[key] = bytes.Clone(data)
	f.written = append(f.written, key)
	return nil
}

func (f *fakeCredentialVolume) Remove(_ context.Context, name string) error {
	key := strings.TrimPrefix(name, "/")
	delete(f.files, key)
	f.removed = append(f.removed, key)
	return nil
}

func (f *fakeCredentialVolume) Directory(_ context.Context, name string, _, _ uint32, _ int) error {
	f.directories = append(f.directories, name)
	return nil
}

func TestCredentialDigestIsSHA256Hex(t *testing.T) {
	files := []CredentialFile{{Name: "git-token", Data: []byte("abc")}}
	want := "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := CredentialDigests(files)["git-token"]; got != want {
		t.Fatalf("digest = %s, want %s", got, want)
	}
}

func TestCurrentDigestsDropMissingFiles(t *testing.T) {
	volume := &fakeCredentialVolume{files: map[string][]byte{"incus-client.crt": []byte("cert")}}
	got, err := currentDigests(context.Background(), volume, 1000, 1000, []string{"incus-client.crt", "incus-client.key"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"incus-client.crt": digestOf([]byte("cert"))}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("digests = %v, want %v", got, want)
	}
}

func TestSyncWritesOnlyChangedFilesAndRestartsForKey(t *testing.T) {
	volume := &fakeCredentialVolume{files: map[string][]byte{
		"incus-client.crt": []byte("cert"), "incus-client.key": []byte("old-key"), "providers/doppler": []byte("token"),
	}}
	desired := []CredentialFile{
		{Name: "incus-client.crt", Data: []byte("cert")},
		{Name: "incus-client.key", Data: []byte("new-key")},
		{Name: "providers/doppler", Data: []byte("token")},
	}
	changed, err := syncCredentials(context.Background(), volume, 1000, 1000, desired, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(changed, []string{"incus-client.key"}) || !reflect.DeepEqual(volume.written, []string{"incus-client.key"}) {
		t.Fatalf("changed = %v, written = %v", changed, volume.written)
	}
	if len(volume.directories) != 0 {
		t.Fatalf("no provider directory is needed when no provider file changed: %v", volume.directories)
	}
	if !restartRequired(changed) {
		t.Fatal("a changed client key must restart the reconciler")
	}
}

func TestSyncProviderChangeWritesWithoutRestart(t *testing.T) {
	volume := &fakeCredentialVolume{files: map[string][]byte{
		"incus-client.crt": []byte("cert"), "incus-client.key": []byte("key"), "providers/doppler": []byte("old"),
	}}
	desired := []CredentialFile{
		{Name: "incus-client.crt", Data: []byte("cert")},
		{Name: "incus-client.key", Data: []byte("key")},
		{Name: "providers/doppler", Data: []byte("new")},
	}
	changed, err := syncCredentials(context.Background(), volume, 1000, 1000, desired, []string{"providers/doppler"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(changed, []string{"providers/doppler"}) || restartRequired(changed) {
		t.Fatalf("provider change must be written without a restart: changed = %v", changed)
	}
	if !reflect.DeepEqual(volume.directories, []string{"/providers"}) {
		t.Fatalf("provider files need the providers directory: %v", volume.directories)
	}
}

func TestSyncRemovesOnlyProvidersNoLongerDesired(t *testing.T) {
	volume := &fakeCredentialVolume{files: map[string][]byte{
		"incus-client.crt": []byte("cert"), "incus-client.key": []byte("key"), "git-token": []byte("git"),
		"providers/doppler": []byte("a"), "providers/doppler-infra": []byte("b"),
	}}
	desired := []CredentialFile{
		{Name: "incus-client.crt", Data: []byte("cert")},
		{Name: "incus-client.key", Data: []byte("key")},
		{Name: "providers/doppler-infra", Data: []byte("b")},
	}
	previous := []string{"incus-client.crt", "incus-client.key", "git-token", "providers/doppler", "providers/doppler-infra"}
	changed, err := syncCredentials(context.Background(), volume, 1000, 1000, desired, previous)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(volume.removed, []string{"providers/doppler"}) || !reflect.DeepEqual(changed, []string{"providers/doppler"}) {
		t.Fatalf("removed = %v, changed = %v", volume.removed, changed)
	}
	if _, ok := volume.files["git-token"]; !ok {
		t.Fatal("a Git token that leaves the spec must stay in the volume")
	}
}

func TestSyncWithMatchingVolumeWritesNothing(t *testing.T) {
	volume := &fakeCredentialVolume{files: map[string][]byte{"incus-client.crt": []byte("cert")}}
	desired := []CredentialFile{{Name: "incus-client.crt", Data: []byte("cert")}}
	changed, err := syncCredentials(context.Background(), volume, 1000, 1000, desired, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 0 || len(volume.written) != 0 || restartRequired(changed) {
		t.Fatalf("matching volume must stay untouched: changed = %v, written = %v", changed, volume.written)
	}
}

func TestRestartRequiredOnlyForReconcilerStartupFiles(t *testing.T) {
	for name, want := range map[string]bool{
		"incus-client.crt":  true,
		"incus-client.key":  true,
		"git-token":         true,
		"providers/doppler": false,
	} {
		if got := restartRequired([]string{name}); got != want {
			t.Fatalf("restartRequired(%s) = %v, want %v", name, got, want)
		}
	}
	if restartRequired(nil) {
		t.Fatal("no changed file must not restart")
	}
}

func TestCredentialSpecFilesNamesAndRejectsBadProviders(t *testing.T) {
	spec := CredentialSpec{
		ClientCert: testInput(t, "synthetic-cert"), ClientKey: testInput(t, "synthetic-key"),
		GitToken:  testInput(t, "synthetic-git-token"),
		Providers: map[string]string{"doppler": testInput(t, "synthetic-provider-token")},
	}
	files, err := spec.Files()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, file := range files {
		names = append(names, file.Name)
	}
	want := []string{"incus-client.crt", "incus-client.key", "git-token", "providers/doppler"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("files = %v, want %v", names, want)
	}
	clearFiles(files)

	for _, name := range []string{"../doppler", "doppler/x", ""} {
		bad := CredentialSpec{ClientCert: spec.ClientCert, ClientKey: spec.ClientKey, Providers: map[string]string{name: spec.ClientKey}}
		if _, err := bad.Files(); err == nil {
			t.Fatalf("provider name %q must be rejected", name)
		}
	}
}

func clearFiles(files []CredentialFile) {
	for _, file := range files {
		clear(file.Data)
	}
}
