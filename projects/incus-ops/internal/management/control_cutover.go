package management

import (
	"context"
	"crypto/tls"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/incusapi"
)

const (
	legacyControlVolume = "ops-broker-control"
	legacyControlMount  = "/ops-broker-control"
	legacyExportVolume  = "ops-cert-export"
	legacyExportMount   = "/ops-cert-export"
	legacyExportFlag    = "-cert-export-dir"
	workerControlKey    = "management-cutover.key"
)

// ControlCutover binds the transport change to the fenced handoff. The
// previous image and launch may still use the Unix control socket.
type ControlCutover struct {
	Member           uuid.UUID
	Previous         uuid.UUID `json:",omitzero"`
	Pool             string
	ReconcilerExport int `json:",omitempty"`
	BrokerExport     int `json:",omitempty"`
}

type pinnedBrokerObserver interface {
	ObservePinnedBrokerControl(context.Context, string, string, string, string, brokercontrol.Scope) (incusapi.BrokerControlTCPProbe, error)
}

type controlCutoverNative interface {
	EnsureLaunchVolumes(context.Context, string, uuid.UUID, string, []incusapi.LaunchVolume) error
	RetainedBootstrapVolume(context.Context, string, string, uuid.UUID) (incusapi.BootstrapVolume, error)
}

var _ controlCutoverNative = (*incusapi.Writer)(nil)

func (w upgradeWorker) prepareControlCutover(ctx context.Context, p Plan) (*ControlCutover, error) {
	native, ok := w.Writer.(controlCutoverNative)
	if !ok {
		return nil, waitReason("native broker cutover operations unavailable")
	}
	broker, _, err := readRole(ctx, w.Writer, p, p.roles()[1])
	if err != nil {
		return nil, err
	}
	volume := legacyControlVolume
	if w.controlMember != uuid.Nil {
		volume = incusapi.BrokerExchangeVolume
	}
	pool := broker.Devices[volume]["pool"]
	managementNIC := false
	for _, device := range broker.Devices {
		if device["type"] == "nic" && device["name"] == incusapi.BrokerControlInterface && device["network"] != "" {
			managementNIC = true
			break
		}
	}
	if pool == "" || !managementNIC {
		return nil, waitReason("primary broker has no verified control pool or management interface")
	}
	cutover := &ControlCutover{Pool: pool, Member: p.Owner, Previous: w.controlMember}
	cluster, err := desiredCluster(p)
	if err != nil {
		return nil, err
	}
	if cluster != nil {
		enrolled, err := w.memberEnrollments(ctx, cluster, false)
		if err != nil {
			return nil, err
		}
		cutover.Member = enrolled[cluster.StandaloneMember]
		if cutover.Member == uuid.Nil {
			return nil, errUpgrade
		}
	}
	if cutover.Member == cutover.Previous {
		return nil, nil
	}
	p.ControlCutover = cutover
	for _, r := range p.roles() {
		live, _, err := readRole(ctx, w.Writer, p, r)
		if err != nil {
			return nil, err
		}
		argv, err := roleArgs(live, r.mode)
		if err != nil {
			return nil, err
		}
		if pos := slices.Index(argv, legacyExportFlag); pos >= 0 {
			if pos < 3 || pos+1 >= len(argv) || argv[pos+1] != legacyExportMount ||
				!maps.Equal(live.Devices[legacyExportVolume], controlDisk(pool, legacyExportVolume, legacyExportMount, r.mode == "broker")) {
				return nil, errUpgrade
			}
			if r.mode == "broker" {
				cutover.BrokerExport = pos
			} else {
				cutover.ReconcilerExport = pos
			}
		} else if live.Devices[legacyExportVolume] != nil {
			return nil, errUpgrade
		}
		if _, _, err := switchBrokerControl(argv, live.Devices, p, r.mode, false); err != nil {
			return nil, waitReason("legacy management flags or volumes did not match the cutover")
		}
	}
	uid, uidErr := strconv.ParseUint(broker.Config["oci.uid"], 10, 32)
	gid, gidErr := strconv.ParseUint(broker.Config["oci.gid"], 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 ||
		broker.Devices["ops-broker-state"]["pool"] != pool {
		return nil, errUpgrade
	}
	state, err := native.RetainedBootstrapVolume(ctx, pool, "ops-broker-state", p.Owner)
	if err != nil {
		return nil, err
	}
	// The legacy broker already owns this directory. The key is created by
	// the new runtime inside it; the worker does not change the in-use volume.
	if err := state.Directory(ctx, incusapi.BrokerPrivateStateDir, uint32(uid), uint32(gid), 0o700); err != nil {
		return nil, waitReason("retained broker private directory failed verification")
	}
	if err := native.EnsureLaunchVolumes(ctx, pool, p.Owner, p.From, []incusapi.LaunchVolume{{
		Name: incusapi.BrokerExchangeVolume, UID: uint32(uid), GID: uint32(gid), Mode: 0o700,
	}}); err != nil {
		return nil, waitReason("broker exchange volume could not be prepared")
	}
	exchange, err := native.RetainedBootstrapVolume(ctx, pool, incusapi.BrokerExchangeVolume, p.Owner)
	if err != nil {
		return nil, err
	}
	if err := exchange.PrepareBrokerExchange(ctx, uint32(uid), uint32(gid)); err != nil {
		return nil, waitReason("broker exchange directories could not be prepared")
	}
	if _, err := w.cutoverIdentity(p.Owner); err != nil {
		return nil, err
	}
	return cutover, nil
}

// publishCutoverPin runs after both original roles are stopped, so a change
// of enrollment cannot revoke the active reconciler's pin before the fence.
func (w upgradeWorker) publishCutoverPin(ctx context.Context, p Plan) error {
	native, ok := w.Writer.(controlCutoverNative)
	if !ok {
		return errUpgrade
	}
	exchange, err := native.RetainedBootstrapVolume(ctx, p.ControlCutover.Pool, incusapi.BrokerExchangeVolume, p.Owner)
	if err != nil {
		return err
	}
	identity, err := w.cutoverIdentity(p.Owner)
	if err != nil {
		return err
	}
	return exchange.PublishReconcilerPin(ctx, brokercontrol.PinOf(identity.Certificate[0]))
}

func (w upgradeWorker) cutoverIdentity(owner uuid.UUID) (tls.Certificate, error) {
	// The temporary identity stays on the handoff volume. The successor
	// uses its existing reconciler identity and replaces the temporary pin.
	key, err := brokercontrol.LoadOrCreateControlKey(filepath.Join(w.Dir, workerControlKey))
	if err != nil {
		return tls.Certificate{}, err
	}
	identity, _, err := brokercontrol.SelfSignedIdentity(brokercontrol.ReconcilerIdentity(owner), key)
	return identity, err
}

func (w upgradeWorker) cutoverClient(ctx context.Context, p Plan) (*brokercontrol.Client, error) {
	native, ok := w.Writer.(pinnedBrokerObserver)
	if !ok {
		return nil, errUpgrade
	}
	scope := brokercontrol.Scope{Deployment: p.Owner, Member: p.ControlCutover.Member}
	keyPath := filepath.Join(w.Dir, workerControlKey)
	endpoint, err := native.ObservePinnedBrokerControl(ctx, p.Broker, incusapi.BrokerControlInterface, p.ControlCutover.Pool, keyPath, scope)
	if err != nil {
		return nil, err
	}
	if !endpoint.Valid() {
		return nil, errUpgrade
	}
	pins, err := brokercontrol.ParsePins([]byte(endpoint.BrokerPins[0]))
	if err != nil {
		return nil, err
	}
	identity, err := w.cutoverIdentity(p.Owner)
	if err != nil {
		return nil, err
	}
	trust, err := brokercontrol.NewPinnedPeerTrust(brokercontrol.ReconcilerIdentity(scope.Deployment),
		brokercontrol.BrokerIdentity(scope.Deployment, scope.Member), identity, pins)
	if err != nil {
		return nil, err
	}
	return brokercontrol.NewTCPClientWithTrust(endpoint.URL, trust)
}

// switchBrokerControl replaces the standard legacy control mount and flags,
// or reconstructs them for the immutable pre-handoff role hash. The rest of
// the role payload remains covered by that hash.
func switchBrokerControl(argv []string, devices api.DevicesMap, p Plan, mode string, reverse bool) ([]string, api.DevicesMap, error) {
	c := p.ControlCutover
	if c == nil {
		return argv, devices, nil
	}
	legacy := []string{"-control-dir", legacyControlMount}
	pinned := func(member uuid.UUID) []string {
		if mode == "broker" {
			return incusapi.PinnedBrokerArgs(brokercontrol.Scope{Deployment: p.Owner, Member: member})
		}
		return incusapi.PinnedReconcilerArgs(p.Broker, member)
	}
	from, to := legacy, pinned(c.Member)
	if c.Previous != uuid.Nil {
		from = pinned(c.Previous)
	}
	if reverse {
		idx := slices.Index(argv, from[0])
		// The phase can be resumed before either role changed.
		if idx >= 3 && idx+len(from) <= len(argv) && slices.Equal(argv[idx:idx+len(from)], from) {
			return argv, devices, nil
		}
		from, to = to, from
	}
	idx := slices.Index(argv, from[0])
	if idx < 3 || idx+len(from) > len(argv) || !slices.Equal(argv[idx:idx+len(from)], from) || slices.Contains(argv[idx+len(from):], from[0]) {
		return nil, nil, errors.New("primary broker control arguments do not match the fenced handoff")
	}
	next := cloneDevices(devices)
	if c.Previous == uuid.Nil {
		old := controlDisk(c.Pool, legacyControlVolume, legacyControlMount, mode == "reconcile")
		exchange := controlDisk(c.Pool, incusapi.BrokerExchangeVolume, incusapi.BrokerExchangeMount, false)
		if !reverse {
			if !maps.Equal(next[legacyControlVolume], old) || next[incusapi.BrokerExchangeVolume] != nil {
				return nil, nil, errUpgrade
			}
			delete(next, legacyControlVolume)
			if mode == "broker" {
				next[incusapi.BrokerExchangeVolume] = exchange
			}
		} else {
			if next[legacyControlVolume] != nil ||
				(mode == "broker" && !maps.Equal(next[incusapi.BrokerExchangeVolume], exchange)) ||
				(mode == "reconcile" && next[incusapi.BrokerExchangeVolume] != nil) {
				return nil, nil, errUpgrade
			}
			delete(next, incusapi.BrokerExchangeVolume)
			next[legacyControlVolume] = old
		}
	}
	argv = slices.Replace(slices.Clone(argv), idx, idx+len(from), to...)
	export := c.ReconcilerExport
	if mode == "broker" {
		export = c.BrokerExport
	}
	if export != 0 {
		if reverse {
			if export < 3 || export > len(argv) || slices.Contains(argv, legacyExportFlag) || next[legacyExportVolume] != nil {
				return nil, nil, errUpgrade
			}
			argv = slices.Insert(argv, export, legacyExportFlag, legacyExportMount)
			next[legacyExportVolume] = controlDisk(c.Pool, legacyExportVolume, legacyExportMount, mode == "broker")
		} else {
			pos := slices.Index(argv, legacyExportFlag)
			if pos < 3 || pos+1 >= len(argv) || argv[pos+1] != legacyExportMount ||
				!maps.Equal(next[legacyExportVolume], controlDisk(c.Pool, legacyExportVolume, legacyExportMount, mode == "broker")) {
				return nil, nil, errUpgrade
			}
			argv = slices.Delete(argv, pos, pos+2)
			delete(next, legacyExportVolume)
		}
	}
	return argv, next, nil
}

func controlDisk(pool, source, target string, readOnly bool) map[string]string {
	return map[string]string{"type": "disk", "pool": pool, "source": source, "path": target, "readonly": strconv.FormatBool(readOnly)}
}
