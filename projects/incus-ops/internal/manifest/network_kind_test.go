package manifest

import (
	"strings"
	"testing"
)

func TestNetworkRefWithOrWithoutKindIsTheSameReference(t *testing.T) {
	decode := func(ref string) Set {
		t.Helper()
		set, err := Decode("example", strings.NewReader(`apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: web}
spec:
  networkRef: `+ref+`
  incus: {type: container}
`))
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	with := decode("{kind: Network, name: services}").Instances[0].Spec.NetworkRef
	without := decode("{name: services}").Instances[0].Spec.NetworkRef
	if *with != *without || without.Kind != NetworkKind {
		t.Fatalf("with kind %+v, without %+v", *with, *without)
	}
}
