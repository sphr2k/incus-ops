package manifest

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestSnapshotRoundTripPreservesManagedFields(t *testing.T) {
	const note = "SYNTHETIC_ANNOTATION_VALUE"
	for _, fields := range []string{"", `profiles: [], config: {}, description: ""`} {
		input := strings.Replace(instanceFixture(fields, ""), `name: "demo"`,
			`name: "demo", annotations: {fixture: "`+note+`"}`, 1)
		set, err := Decode("demo-project", strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := EncodeSnapshot(set)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(encoded, []byte(note)) || set.Instances[0].Metadata.Annotations["fixture"] != note {
			t.Fatal("snapshot must omit annotations without mutating the source")
		}
		set.Instances[0].Metadata.Annotations = nil
		got, err := DecodeSnapshot(encoded)
		if err != nil || !reflect.DeepEqual(got, set) {
			t.Fatalf("snapshot changed the managed manifest: %+v, %v", got, err)
		}
	}
}

func TestSnapshotRejectsInvalidOrSecretBearingFields(t *testing.T) {
	instance := `{"apiVersion":"incus-ops.io/v1alpha1","kind":"Instance","metadata":{"name":"demo","project":"sandbox"},"spec":{"incus":{"type":"container"}}}`
	for _, invalid := range []string{
		`[]`,
		`[` + instance + `,` + instance + `]`,
		`[` + strings.Replace(instance, `"type":"container"`, `"type":"container","config":{"environment.TOKEN":"SYNTHETIC_SECRET"}`, 1) + `]`,
		`[` + strings.Replace(instance, `"type":"container"`, `"type":"container","config":null`, 1) + `]`,
		`[` + strings.Replace(instance, `"name":"demo","project":"sandbox"`, `"name":"demo"`, 1) + `]`,
	} {
		if _, err := DecodeSnapshot([]byte(invalid)); err != errInvalidSnapshot {
			t.Fatalf("invalid persisted resources accepted or leaked an error: %v", err)
		}
	}
}
