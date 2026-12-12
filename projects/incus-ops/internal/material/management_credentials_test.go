package material

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// Management credentials come from a local file or a Doppler config and are
// read from the provider on every use, never from a cached snapshot.
func TestManagementCredentialsResolveFromLocalFilesAndDoppler(t *testing.T) {
	const token = "dp.st.fixture." + "0123456789abcdefghijABCDEFGHIJ0123456789ab"
	credentials := t.TempDir()
	write := func(volume, directory, key, value string) {
		t.Helper()
		dir := filepath.Join(credentials, volume, directory)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, key), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("ops-credentials", "doppler", "service-token", token+"\n")
	write("ops-local", "dns", "cloudflare-token", "local-dns-token\n")
	reads := 0
	values := map[string]string{"CLOUDFLARE_TOKEN": "doppler-dns-token", "REGISTRY_USER": "robot", "REGISTRY_PASS": "registry-pass"}
	authority, err := NewAuthority(Config{CredentialsDir: credentials,
		Doppler: DopplerReaderFunc(func(_ context.Context, project, config, got string, keys []string) (map[string]string, error) {
			if project != "fixture" || config != "test" || got != token {
				t.Errorf("provider read was not scoped to the declared config and token")
			}
			reads++
			out := map[string]string{}
			for _, key := range keys {
				value, ok := values[key]
				if !ok {
					return nil, ErrSourceMissing
				}
				out[key] = value
			}
			return out, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	doppler := policy.ProviderSource{Doppler: &policy.DopplerSource{Project: "fixture", Config: "test",
		Token: policy.LocalSource{Volume: "ops-credentials", Directory: "doppler"}, TokenKey: "service-token", MaxAge: time.Hour}}
	local := policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: "ops-local", Directory: "dns"}}

	for _, test := range []struct {
		name  string
		grant policy.DNSGrant
		want  string
	}{
		{"local file", policy.DNSGrant{ZoneID: "zone", Token: policy.Projection{Source: local, Key: "cloudflare-token"}}, "local-dns-token"},
		{"doppler", policy.DNSGrant{ZoneID: "zone", Token: policy.Projection{Source: doppler, Key: "CLOUDFLARE_TOKEN"}}, "doppler-dns-token"},
	} {
		if got, err := authority.ResolveDNSGrant(t.Context(), test.grant); err != nil || got != test.want {
			t.Fatalf("%s DNS grant = %q, %v", test.name, got, err)
		}
	}
	// A cached snapshot is never good enough for a management credential.
	before := reads
	values["CLOUDFLARE_TOKEN"] = "rotated-dns-token"
	got, err := authority.ResolveDNSGrant(t.Context(), policy.DNSGrant{ZoneID: "zone", Token: policy.Projection{Source: doppler, Key: "CLOUDFLARE_TOKEN"}})
	if err != nil || got != "rotated-dns-token" || reads != before+1 {
		t.Fatalf("DNS grant after rotation = %q, %v, %d new reads", got, err, reads-before)
	}

	// In production a grant is decoded from the prepared policy bundle, so
	// its two projections never share a source pointer.
	raw, err := json.Marshal(policy.RegistryGrant{Username: policy.Projection{Source: doppler, Key: "REGISTRY_USER"}, Password: policy.Projection{Source: doppler, Key: "REGISTRY_PASS"}})
	if err != nil {
		t.Fatal(err)
	}
	var credentialsFor policy.RegistryGrant
	if err := json.Unmarshal(raw, &credentialsFor); err != nil {
		t.Fatal(err)
	}
	if credentialsFor.Username.Source.Doppler == credentialsFor.Password.Source.Doppler {
		t.Fatal("fixture grant shares its source pointer")
	}
	if pull, err := authority.ResolveRegistryGrant(t.Context(), credentialsFor); err != nil || pull.Username != "robot" || pull.Password != "registry-pass" {
		t.Fatalf("registry grant = %+v, %v", pull, err)
	}

	for name, denied := range map[string]func() error{
		"DNS grant without a zone": func() error {
			_, err := authority.ResolveDNSGrant(t.Context(), policy.DNSGrant{Token: policy.Projection{Source: local, Key: "cloudflare-token"}})
			return err
		},
		"registry grant across two sources": func() error {
			_, err := authority.ResolveRegistryGrant(t.Context(), policy.RegistryGrant{
				Username: policy.Projection{Source: doppler, Key: "REGISTRY_USER"}, Password: policy.Projection{Source: local, Key: "cloudflare-token"}})
			return err
		},
		"authorize-only registry grant": func() error {
			_, err := authority.ResolveRegistryGrant(t.Context(), policy.RegistryGrant{AuthorizeOnly: true,
				Username: policy.Projection{Source: doppler, Key: "REGISTRY_USER"}, Password: policy.Projection{Source: doppler, Key: "REGISTRY_PASS"}})
			return err
		},
	} {
		if err := denied(); !errors.Is(err, ErrPurposeDenied) {
			t.Errorf("%s returned %v", name, err)
		}
	}
	if _, err := authority.ResolveDNSGrant(t.Context(), policy.DNSGrant{ZoneID: "zone", Token: policy.Projection{Source: doppler, Key: "ABSENT_KEY"}}); !errors.Is(err, ErrSourceMissing) {
		t.Errorf("missing provider key returned %v", err)
	}
}

// The authority remembers the outcome of the last read per source, whichever
// provider alias asked for it.
func TestLastReadIsRecordedPerSource(t *testing.T) {
	credentials := t.TempDir()
	dir := filepath.Join(credentials, "ops-local", "dns")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	authority, err := NewAuthority(Config{CredentialsDir: credentials, Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	source := policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: "ops-local", Directory: "dns"}}
	grant := policy.DNSGrant{ZoneID: "zone", Token: policy.Projection{Source: source, Key: "token"}}
	if _, known := authority.LastRead(source); known {
		t.Fatal("a source that was never read has a recorded read")
	}
	if _, err := authority.ResolveDNSGrant(t.Context(), grant); !errors.Is(err, ErrSourceMissing) {
		t.Fatalf("missing file returned %v", err)
	}
	if read, known := authority.LastRead(source); !known || !errors.Is(read.Err, ErrSourceMissing) || !read.At.Equal(clock) {
		t.Fatalf("failed read was not recorded: %+v", read)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	if _, err := authority.ResolveDNSGrant(t.Context(), grant); err != nil {
		t.Fatal(err)
	}
	// Another declaration of the same directory is the same source.
	same := policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: "ops-local", Directory: "dns", UID: 65532}}
	if read, known := authority.LastRead(same); !known || read.Err != nil || !read.At.Equal(clock) {
		t.Fatalf("successful read was not recorded for the source: %+v", read)
	}
}
