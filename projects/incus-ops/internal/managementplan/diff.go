package managementplan

import (
	"maps"
	"slices"
	"strings"

	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// Class names who may change a field in which a live role differs.
type Class int

const (
	// Repair fields are repaired in place by the role's writer: power and
	// the always-owned overrides. They never identify the role.
	Repair Class = iota
	// Handoff fields change only through a management handoff: the release
	// image, the management identity, the switch into cluster mode, the
	// credential cutover, the role network and handoff configuration keys.
	Handoff
	// Fixed fields change neither through bootstrap nor through a handoff.
	Fixed
)

// Difference is one field of a live role that differs from the expected
// role. Values of configuration keys that may carry secrets are redacted.
type Difference struct {
	incusapi.BootstrapFieldChange
	Class Class
}

// Redacted replaces a configuration value that a plan must not print.
const Redacted = "(redacted)"

// Expected is the role as bootstrap renders it for one review.
type Expected struct {
	Instance api.InstancesPost
	// Mode is Reconcile or Broker.
	Mode string
	// StandaloneMember is the member that a cluster declaration switches
	// from. It is empty for a standalone declaration.
	StandaloneMember string
}

// credentialRoot is where bootstrap and the credential cutover mount the
// provider credential volumes of the reconciler.
const credentialRoot = "/ops-credentials"

// Diff compares a live role with the role that bootstrap renders. It
// normalizes the changes that a management handoff makes: the identity, the
// cluster switch from ClusterMemberFlag to ClusterConfigFlag and the
// credential cutover. It reports each of them as a Handoff difference
// instead of an unrecognized entrypoint.
func Diff(live *api.Instance, want Expected) []Difference {
	var diffs []Difference
	add := func(class Class, field, before, after string) {
		diffs = append(diffs, Difference{incusapi.BootstrapFieldChange{Field: field, Before: before, After: after}, class})
	}
	expected := want.Instance
	if live.Name != expected.Name {
		add(Fixed, "name", live.Name, expected.Name)
	}
	if live.Type != string(expected.Type) {
		add(Fixed, "type", live.Type, string(expected.Type))
	}
	if live.Architecture != expected.Architecture {
		add(Fixed, "architecture", live.Architecture, expected.Architecture)
	}
	if !slices.Equal(live.Profiles, expected.Profiles) {
		add(Fixed, "profiles", strings.Join(live.Profiles, ","), strings.Join(expected.Profiles, ","))
	}
	if image := live.Config["volatile.base_image"]; image != expected.Source.Fingerprint {
		add(Handoff, "image", image, expected.Source.Fingerprint)
	}
	for _, key := range slices.Sorted(maps.Keys(expected.Config)) {
		before, after := live.Config[key], expected.Config[key]
		switch {
		case ownership.InstanceLimit(key) || before == after:
		case key == "oci.entrypoint":
			diffs = append(diffs, entrypointDiff(before, after, want)...)
		case key == incusapi.BootstrapIdentityKey:
			add(Handoff, "identity", before, after)
		case manifest.HandoffConfigKey(key):
			add(Handoff, "config."+key, before, after)
		default:
			before, after = configValue(key, before), configValue(key, after)
			add(Fixed, "config."+key, before, after)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(union(live.Devices, expected.Devices))) {
		have, wanted := live.Devices[name], expected.Devices[name]
		if maps.Equal(have, wanted) {
			continue
		}
		class := Fixed
		switch {
		case nicNetworkOnly(have, wanted):
			class = Handoff
		case strings.HasPrefix(have["path"], credentialRoot+"/") || strings.HasPrefix(wanted["path"], credentialRoot+"/"):
			// The credential cutover moves provider credential mounts
			// from the broker to the reconciler.
			class = Handoff
		}
		for _, key := range slices.Sorted(maps.Keys(union(have, wanted))) {
			if have[key] != wanted[key] {
				add(class, "devices."+name+"."+key, have[key], wanted[key])
			}
		}
	}
	return diffs
}

// Limits are the always-owned overrides of a live role that differ from the
// desired configuration. They are Repair differences.
func Limits(live *api.Instance, desired map[string]string) []Difference {
	var diffs []Difference
	for _, change := range ownership.InstanceLimitChanges(live.Config, &desired) {
		diffs = append(diffs, Difference{incusapi.BootstrapFieldChange{Field: change.Key, Before: change.Before, After: change.After}, Repair})
	}
	return diffs
}

func union[M ~map[string]V, V any](a, b M) M {
	out := make(M, len(a)+len(b))
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}

// nicNetworkOnly reports a role NIC whose network is the only difference.
func nicNetworkOnly(have, wanted map[string]string) bool {
	if have == nil || wanted == nil || have["type"] != "nic" || wanted["type"] != "nic" || have["network"] == wanted["network"] {
		return false
	}
	a, b := maps.Clone(have), maps.Clone(wanted)
	delete(a, "network")
	delete(b, "network")
	return maps.Equal(a, b)
}

// configValue prints a configuration value only for keys that never carry
// secrets.
func configValue(key, value string) string {
	for _, prefix := range []string{"boot.", "limits.", "security.", "oci.", "user.incus-ops.", "volatile.", "image.", "snapshots.", "migration."} {
		if strings.HasPrefix(key, prefix) {
			return value
		}
	}
	if value == "" {
		return ""
	}
	return Redacted
}

// entrypointDiff compares a live entrypoint with the rendered one, flag by
// flag. A bootstrap entrypoint carries paths and identifiers, never secret
// values.
func entrypointDiff(liveEntrypoint, wantEntrypoint string, want Expected) []Difference {
	var diffs []Difference
	add := func(class Class, field, before, after string) {
		diffs = append(diffs, Difference{incusapi.BootstrapFieldChange{Field: field, Before: before, After: after}, class})
	}
	have, err := shellquote.Split(liveEntrypoint)
	wanted, wantErr := shellquote.Split(wantEntrypoint)
	if err != nil || wantErr != nil {
		add(Fixed, "entrypoint", "(unparsable)", "")
		return diffs
	}
	// The handoff replaces the reconciler's identity in place and keeps the
	// broker's startup marker, so both differ from a rendering under
	// another identity.
	identityFlag := IdentityFlag
	if want.Mode == Broker {
		identityFlag = BrokerIdentityFlag
	}
	if i, ok := singleFlag(wanted, identityFlag); ok && want.Mode != "" {
		if j, ok := singleFlag(have, identityFlag); ok && have[j+1] != wanted[i+1] {
			add(Handoff, "entrypoint."+identityFlag, have[j+1], wanted[i+1])
			have = slices.Clone(have)
			have[j+1] = wanted[i+1]
		}
	}
	// The handoff that switches into cluster mode replaces the member flag
	// by the staged config, in place. The reverse is no handoff.
	if want.Mode == Reconcile && want.StandaloneMember != "" && ClusterSwitched(wanted) && !ClusterSwitched(have) {
		if switched, err := SwitchToCluster(have, want.StandaloneMember); err == nil {
			file, _ := ClusterConfigPath(have)
			add(Handoff, "entrypoint."+ClusterMemberFlag, want.StandaloneMember, "")
			add(Handoff, "entrypoint."+ClusterConfigFlag, "", file)
			have = switched
		}
	}
	// The credential cutover appends the credential root last.
	if want.Mode == Reconcile && endsWithCredentialRoot(wanted) && !slices.Contains(have, CredentialsFlag) {
		add(Handoff, "entrypoint."+CredentialsFlag, "", credentialRoot)
		have = append(slices.Clone(have), CredentialsFlag, credentialRoot)
	}
	if slices.Equal(have, wanted) {
		return diffs
	}
	head := min(3, len(have), len(wanted))
	if !slices.Equal(have[:min(3, len(have))], wanted[:min(3, len(wanted))]) {
		add(Fixed, "entrypoint.command", strings.Join(have[:min(3, len(have))], " "), strings.Join(wanted[:min(3, len(wanted))], " "))
	}
	before, after := flags(have[head:]), flags(wanted[head:])
	changed := false
	for _, flag := range slices.Sorted(maps.Keys(union(before, after))) {
		if !slices.Equal(before[flag], after[flag]) {
			changed = true
			add(Fixed, "entrypoint."+flag, flagText(before[flag]), flagText(after[flag]))
		}
	}
	if !changed && slices.Equal(have[:head], wanted[:head]) {
		add(Fixed, "entrypoint.order", "", "")
	}
	return diffs
}

func singleFlag(argv []string, flag string) (int, bool) {
	i := slices.Index(argv, flag)
	return i, i >= 3 && i+1 < len(argv) && !slices.Contains(argv[i+1:], flag)
}

func endsWithCredentialRoot(argv []string) bool {
	return len(argv) >= 2 && argv[len(argv)-2] == CredentialsFlag && argv[len(argv)-1] == credentialRoot
}

// flags groups an argument list by flag. A flag followed by another flag or
// by nothing is a switch with an empty value.
func flags(args []string) map[string][]string {
	out := make(map[string][]string)
	for i := 0; i < len(args); i++ {
		flag := args[i]
		if !strings.HasPrefix(flag, "-") {
			out[""] = append(out[""], flag)
			continue
		}
		value := ""
		if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			value = args[i+1]
			i++
		}
		out[flag] = append(out[flag], value)
	}
	return out
}

func flagText(values []string) string {
	if values == nil {
		return ""
	}
	if len(values) == 1 && values[0] == "" {
		return "(set)"
	}
	return strings.Join(values, " ")
}
