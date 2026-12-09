package incusapi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// The disposable cluster fixture creates a custom volume named data in pool
// local on each member, with description set to that member's name. This test
// deliberately exercises native routing without creating or changing anything.
func TestNativeClusterLocalVolumeRouting(t *testing.T) {
	dir := os.Getenv("INCUS_CLUSTER_FIXTURE_TLS")
	if dir == "" {
		t.Skip("requires a disposable two-member Incus fixture")
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	c, err := Connect(t.Context(), Config{Endpoint: os.Getenv("INCUS_CLUSTER_FIXTURE_ENDPOINT"), Project: "cluster-fixture", ServerCertPEM: read("server.crt"), ClientCertPEM: read("client.crt"), ClientKeyPEM: read("client.key")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	for _, member := range []string{"node-a", "node-b"} {
		t.Run(member, func(t *testing.T) {
			markerFile := "node-a.enrollment"
			if member == "node-b" {
				markerFile = "node-b.enrollment"
			}
			id, err := uuid.Parse(strings.TrimSpace(read(markerFile)))
			if err != nil {
				t.Fatal(err)
			}
			volumes, err := c.ListEnrolledMemberCustomVolumes(t.Context(), member, id, "local")
			if err != nil {
				t.Fatal(err)
			}
			if len(volumes) != 1 || volumes[0].Name != "data" || volumes[0].Description != member {
				t.Fatal("member inventory did not isolate the local fixture volume")
			}
			if foreign, err := c.ListEnrolledMemberCustomVolumes(t.Context(), member, uuid.New(), "local"); foreign != nil || !errors.Is(err, ErrClusterMember) {
				t.Fatal("incorrect enrollment was not rejected")
			}
			volume, etag, err := c.GetMemberCustomVolume(t.Context(), member, "local", "data")
			if err != nil || volume == nil || volume.Description != member || !ExactETag(etag) {
				t.Fatalf("member point lookup did not match fixture: %v", err)
			}
		})
	}
}
