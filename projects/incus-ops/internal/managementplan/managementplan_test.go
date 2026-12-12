package managementplan

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

func reconcilerArgv(tail ...string) []string {
	return append([]string{incusapi.BootstrapBinary, Reconcile, "run", "-project", "ops", StateDirFlag, "/ops-handoff",
		IdentityFlag, strings.Repeat("1", 64)}, tail...)
}

func TestClusterSwitchRoundTrips(t *testing.T) {
	standalone := reconcilerArgv(ClusterMemberFlag, "xps", CredentialsFlag, credentialRoot)
	switched, err := SwitchToCluster(standalone, "xps")
	if err != nil || !ClusterSwitched(switched) || slices.Contains(switched, ClusterMemberFlag) {
		t.Fatalf("switch: %v %v", switched, err)
	}
	if again, err := SwitchToCluster(switched, "xps"); err != nil || !slices.Equal(again, switched) {
		t.Fatal("the switch is not idempotent")
	}
	if back := BeforeClusterSwitch(switched, "xps"); !slices.Equal(back, standalone) {
		t.Fatalf("the inverse does not restore the standalone argv: %v", back)
	}
	if _, err := SwitchToCluster(reconcilerArgv(ClusterMemberFlag, "oci"), "xps"); err == nil {
		t.Fatal("a reconciler on another member was switched")
	}
	if _, err := SwitchToCluster(standalone[:5], "xps"); err == nil {
		t.Fatal("a reconciler without a handoff directory was switched")
	}
}

func role(owner uuid.UUID, identity string) Role {
	return Role{Name: "ops-reconcile", Project: "ops", Owner: owner, Identity: identity}
}

func liveRole(owner uuid.UUID, identity string, status api.StatusCode, config map[string]string) *api.Instance {
	c := map[string]string{incusapi.BootstrapOwnerKey: owner.String(), incusapi.BootstrapIdentityKey: identity}
	for k, v := range config {
		c[k] = v
	}
	return &api.Instance{Name: "ops-reconcile", Project: "ops", StatusCode: status, InstancePut: api.InstancePut{Config: c}}
}

func TestOneIdentityComparisonForEveryRuntimeUse(t *testing.T) {
	owner, identity := uuid.New(), strings.Repeat("1", 64)
	r := role(owner, identity)
	for name, tc := range map[string]struct {
		live  *api.Instance
		want  Ownership
		ready bool
	}{
		"missing":           {nil, Missing, false},
		"other owner":       {liveRole(uuid.New(), identity, api.Running, nil), Foreign, false},
		"other identity":    {liveRole(owner, strings.Repeat("2", 64), api.Running, nil), Superseded, false},
		"owned but stopped": {liveRole(owner, identity, api.Stopped, nil), Owned, false},
		"owned and running": {liveRole(owner, identity, api.Running, nil), Owned, true},
	} {
		d := r.Runtime(tc.live, nil)
		if d.Ownership != tc.want || d.Ready() != tc.ready {
			t.Errorf("%s: %v ready=%v", name, d.Ownership, d.Ready())
		}
	}
	desired := map[string]string{"limits.memory": "2GiB"}
	d := r.Runtime(liveRole(owner, identity, api.Running, map[string]string{"limits.memory": "1GiB"}), &desired)
	if len(d.Limits) != 1 || d.Limits[0].Key != "limits.memory" || d.Limits[0].After != "2GiB" {
		t.Fatalf("limits: %+v", d.Limits)
	}
}

func expected(owner uuid.UUID, identity string, argv []string) Expected {
	return Expected{Mode: Reconcile, StandaloneMember: "xps", Instance: api.InstancesPost{Name: "ops-reconcile", Type: api.InstanceTypeContainer,
		Source: api.InstanceSource{Fingerprint: "img"}, InstancePut: api.InstancePut{Architecture: "x86_64", Profiles: []string{},
			Devices: api.DevicesMap{"eth0": {"type": "nic", "network": "net-b", "name": "eth0"}},
			Config: api.ConfigMap{"oci.entrypoint": shellquote.Join(argv...), incusapi.BootstrapOwnerKey: owner.String(),
				incusapi.BootstrapIdentityKey: identity, "boot.autostart": "true"}}}}
}

func live(want Expected, mutate func(*api.Instance)) *api.Instance {
	config := map[string]string{"volatile.base_image": want.Instance.Source.Fingerprint}
	for k, v := range want.Instance.Config {
		config[k] = v
	}
	devices := api.DevicesMap{}
	for k, v := range want.Instance.Devices {
		devices[k] = map[string]string{}
		for dk, dv := range v {
			devices[k][dk] = dv
		}
	}
	l := &api.Instance{Name: want.Instance.Name, Project: "ops", Type: string(want.Instance.Type), StatusCode: api.Running,
		InstancePut: api.InstancePut{Architecture: want.Instance.Architecture, Profiles: []string{}, Devices: devices, Config: config}}
	if mutate != nil {
		mutate(l)
	}
	return l
}

func fields(d Decision) []string {
	var names []string
	for _, f := range d.Fields {
		names = append(names, f.Field)
	}
	return names
}

func TestBootstrapRoleDecisions(t *testing.T) {
	owner, identity := uuid.New(), strings.Repeat("1", 64)
	r := role(owner, identity)
	switched := reconcilerArgv(ClusterConfigFlag, "/ops-handoff/cluster-config.json")
	want := expected(owner, identity, switched)
	for name, tc := range map[string]struct {
		observed   Observation
		authorized bool
		action     Action
		reason     string
		fields     []string
	}{
		"no-op":          {Observation{Live: live(want, nil)}, true, Unchanged, "", nil},
		"stopped":        {Observation{Live: live(want, func(l *api.Instance) { l.StatusCode = api.Stopped })}, true, Update, "", []string{"power"}},
		"limit drift":    {Observation{Live: live(want, func(l *api.Instance) { l.Config["boot.autostart"] = "false" })}, true, Update, "", []string{"boot.autostart"}},
		"missing before": {Observation{NotFound: true}, false, Create, "", nil},
		"missing after":  {Observation{NotFound: true}, true, Blocked, ReasonMissing, nil},
		"unreadable":     {Observation{}, true, Blocked, ReasonUnavailable, nil},
		"foreign":        {Observation{Live: live(want, func(l *api.Instance) { l.Config[incusapi.BootstrapOwnerKey] = uuid.NewString() })}, true, Blocked, ReasonForeign, nil},
		"error state":    {Observation{Live: live(want, func(l *api.Instance) { l.StatusCode = api.Error })}, true, Blocked, ReasonState, nil},
		"pending cluster switch": {Observation{Live: live(want, func(l *api.Instance) {
			l.Config["oci.entrypoint"] = shellquote.Join(reconcilerArgv(ClusterMemberFlag, "xps")...)
		})}, true, Blocked, ReasonHandoff, []string{"entrypoint." + ClusterMemberFlag, "entrypoint." + ClusterConfigFlag}},
		"handed-off identity": {Observation{Live: live(want, func(l *api.Instance) {
			other := strings.Repeat("2", 64)
			argv := reconcilerArgv(ClusterConfigFlag, "/ops-handoff/cluster-config.json")
			argv[len(argv)-3] = other
			l.Config["oci.entrypoint"] = shellquote.Join(argv...)
			l.Config[incusapi.BootstrapIdentityKey] = other
			l.Config["volatile.base_image"] = "newer"
		})}, true, Blocked, ReasonHandoff, []string{"image", "entrypoint." + IdentityFlag, "identity"}},
		"network change": {Observation{Live: live(want, func(l *api.Instance) { l.Devices["eth0"]["network"] = "net-a" })},
			true, Blocked, ReasonHandoff, []string{"devices.eth0.network"}},
		"return to standalone": {Observation{Live: live(expected(owner, identity, reconcilerArgv(ClusterMemberFlag, "xps")), func(l *api.Instance) {
			l.Config["oci.entrypoint"] = shellquote.Join(switched...)
		})}, true, Blocked, ReasonFixed, []string{"entrypoint." + ClusterConfigFlag, "entrypoint." + ClusterMemberFlag}},
		"changed project flag": {Observation{Live: live(want, func(l *api.Instance) {
			argv := slices.Clone(switched)
			argv[4] = "other"
			l.Config["oci.entrypoint"] = shellquote.Join(argv...)
		})}, true, Blocked, ReasonFixed, []string{"entrypoint.-project"}},
	} {
		w := want
		if name == "return to standalone" {
			w = expected(owner, identity, reconcilerArgv(ClusterMemberFlag, "xps"))
		}
		d := r.Bootstrap(tc.observed, tc.authorized, &w)
		if d.Action != tc.action || d.Reason != tc.reason || !slices.Equal(fields(d), tc.fields) {
			t.Errorf("%s: %s %s %v (%s)", name, d.Action, d.Reason, fields(d), d.Blocker)
		}
	}
	if d := r.Bootstrap(Observation{Live: live(want, nil)}, true, nil); d.Reason != ReasonUnverified {
		t.Fatalf("an unverifiable release image planned %s", d.Action)
	}
}

func TestDiffRedactsUnknownConfigValues(t *testing.T) {
	owner, identity := uuid.New(), strings.Repeat("1", 64)
	want := expected(owner, identity, reconcilerArgv())
	want.Instance.Config["environment.TOKEN"] = "synthetic-new"
	l := live(want, func(l *api.Instance) { l.Config["environment.TOKEN"] = "synthetic-old" })
	for _, diff := range Diff(l, want) {
		if strings.Contains(diff.Before+diff.After, "synthetic") {
			t.Fatalf("a configuration value leaked: %+v", diff)
		}
	}
}

func TestRoleNameChanges(t *testing.T) {
	previous := Names{Reconciler: "ops-reconcile", Broker: "ops-broker"}
	if NameChangeError(previous.Changes(previous)) != nil {
		t.Fatal("unchanged names planned a change")
	}
	swapped := previous.Changes(Names{Reconciler: "ops-broker", Broker: "ops-reconcile"})
	if len(swapped) != 2 || swapped[0].Removed || swapped[1].Removed {
		t.Fatalf("a swap removes no instance: %+v", swapped)
	}
	err := NameChangeError(previous.Changes(Names{Reconciler: "ops-reconcile", Broker: "ops-secrets"}))
	rename, ok := err.(*RenameError)
	if !ok || rename.Reason() != ReasonRoleRemoved || !strings.Contains(err.Error(), "removes instance ops-broker") {
		t.Fatalf("removal not named: %v", err)
	}
	if rename := NameChangeError(swapped).(*RenameError); rename.Reason() != ReasonRoleRenamed {
		t.Fatalf("a swap is a rename, got %s", rename.Reason())
	}
}
