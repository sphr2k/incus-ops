package manifest

import (
	"strings"
	"testing"
)

func TestDefaultNetworkReachesWorkloadsWithoutNetworkRef(t *testing.T) {
	set := decodeManagement(t, managementRoleManifests(strings.Repeat("a", 64)))
	set.IncusOps.Spec.DefaultNetwork = "services"
	set.Instances = append(set.Instances,
		Instance{Metadata: Metadata{Name: "web", Project: set.IncusOps.Metadata.Project}, Spec: InstanceSpec{IPv4Address: "10.0.0.5"}},
		Instance{Metadata: Metadata{Name: "db", Project: set.IncusOps.Metadata.Project}, Spec: InstanceSpec{NetworkRef: &NetworkReference{Kind: NetworkKind, Name: "other"}}})
	roles := map[string]*NetworkReference{}
	for _, instance := range set.Instances {
		roles[instance.Metadata.Name] = instance.Spec.NetworkRef
	}
	set.applyDefaultNetwork()
	for _, instance := range set.Instances {
		ref := instance.Spec.NetworkRef
		switch instance.Metadata.Name {
		case "web":
			if ref == nil || ref.Name != "services" || ref.Kind != NetworkKind {
				t.Fatalf("web: %+v", ref)
			}
		case "db":
			if ref.Name != "other" {
				t.Fatalf("an explicit networkRef was replaced: %+v", ref)
			}
		case set.IncusOps.Spec.ReconcilerRef.Name, set.IncusOps.Spec.BrokerRef.Name:
			if ref != roles[instance.Metadata.Name] {
				t.Fatalf("management role %s got the default network", instance.Metadata.Name)
			}
		}
	}
	if err := set.validateNetworks(); err != nil {
		t.Fatal(err)
	}
	set.IncusOps.Spec.DefaultNetwork = ""
	set.Instances = append(set.Instances, Instance{Metadata: Metadata{Name: "lonely"}, Spec: InstanceSpec{IPv4Address: "10.0.0.6"}})
	if err := set.validateNetworks(); err == nil {
		t.Fatal("an address without any network accepted")
	}
}

func TestDefaultNetworkStaysOutOfTheManagementIdentity(t *testing.T) {
	set := decodeManagement(t, managementRoleManifests(strings.Repeat("a", 64)))
	before, err := set.decodedManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	set.IncusOps.Spec.DefaultNetwork = "services"
	after, err := set.decodedManagementIdentity()
	if err != nil || after != before {
		t.Fatalf("defaultNetwork changed the identity: %v", err)
	}
}
