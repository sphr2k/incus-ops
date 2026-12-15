package incusapi

import (
	"context"
	"encoding/hex"
	"net"
	"net/http"
	"net/netip"
	"strconv"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
)

// brokerControlOrigin observes the private control endpoint of a management
// broker via the authenticated, member-scoped Incus API. It uses the same
// address selection as the broker's listener inside the guest.
func (c *Client) brokerControlOrigin(ctx context.Context, live *api.Instance, iface string) (string, error) {
	matches := 0
	for _, d := range live.Devices {
		if d["type"] == "nic" && d["name"] == iface && d["network"] != "" {
			matches++
		}
	}
	if matches != 1 {
		return "", ErrBootstrapResource
	}
	state, err := c.GetInstanceState(ctx, live.Name)
	if err != nil {
		return "", err
	}
	if state == nil || state.StatusCode != api.Running {
		return "", ErrBootstrapResource
	}
	nic := state.Network[iface]
	addresses := make([]netip.Addr, 0, len(nic.Addresses))
	for _, address := range nic.Addresses {
		if ip, err := netip.ParseAddr(address.Address); err == nil {
			addresses = append(addresses, ip)
		}
	}
	ip, err := brokercontrol.PrivateControlIP(addresses)
	if err != nil {
		return "", err
	}
	return "https://" + net.JoinHostPort(ip.String(), brokercontrol.PrivatePort), nil
}

// ObservePinnedBrokerControl checks the owned broker and its exchange mount,
// then obtains the HTTPS origin and verifies the published public identity.
func (w *Writer) ObservePinnedBrokerControl(ctx context.Context, instance, iface, pool, keyPath string, scope brokercontrol.Scope) (BrokerControlTCPProbe, error) {
	var probe BrokerControlTCPProbe
	if instance == "" || iface == "" || pool == "" || !scope.Valid() {
		return probe, ErrBootstrapResource
	}
	live, _, err := w.GetInstance(ctx, instance)
	if err != nil {
		return probe, err
	}
	if live == nil || live.Name != instance || live.Type != string(api.InstanceTypeContainer) ||
		live.Config[BootstrapOwnerKey] != scope.Deployment.String() {
		return probe, ErrBootstrapResource
	}
	device := live.Devices[BrokerExchangeVolume]
	if device["type"] != "disk" || device["pool"] != pool ||
		device["source"] != BrokerExchangeVolume || device["path"] != BrokerExchangeMount {
		return probe, ErrBootstrapResource
	}
	uid, uidErr := strconv.ParseUint(live.Config["oci.uid"], 10, 32)
	gid, gidErr := strconv.ParseUint(live.Config["oci.gid"], 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return probe, ErrBootstrapResource
	}
	exchange, err := w.RetainedBootstrapVolume(ctx, pool, BrokerExchangeVolume, scope.Deployment)
	if err != nil {
		return probe, err
	}
	origin, err := w.brokerControlOrigin(ctx, live, iface)
	if err != nil {
		return probe, err
	}
	pin, err := exchange.ReadBrokerCertificatePin(ctx, brokercontrol.BrokerIdentity(scope.Deployment, scope.Member), uint32(uid), uint32(gid))
	if err != nil {
		return probe, err
	}
	return BrokerControlTCPProbe{
		URL: origin, Deployment: scope.Deployment, Member: scope.Member,
		KeyPath: keyPath, SelfSigned: true, BrokerPins: []string{hex.EncodeToString(pin[:])},
	}, nil
}

const (
	BrokerControlInterface = "eth0"
	BrokerExchangeVolume   = "ops-broker-tls"
	BrokerExchangeMount    = "/ops-broker-tls"
	BrokerPrivateStateDir  = "/private"
	BrokerControlKeyDir    = "/control"
	BrokerControlKeyPath   = BrokerControlKeyDir + "/key.pem"
	BrokerCertDir          = "/broker"
	BrokerCertPath         = BrokerCertDir + "/cert.pem"
	ReconcilerPinDir       = "/reconciler"
	ReconcilerPinPath      = ReconcilerPinDir + "/pins"
	BrokerCertMode         = 0o644
	ReconcilerPinMode      = 0o444
)

// PrepareBrokerExchange assigns the certificate directory to the broker and
// keeps its trust file under a root-owned directory.
func (v BootstrapVolume) PrepareBrokerExchange(ctx context.Context, uid, gid uint32) error {
	if err := v.Directory(ctx, BrokerCertDir, uid, gid, 0o700); err != nil {
		return err
	}
	return v.AppendDirectory(ctx, ReconcilerPinDir)
}

// InitializeReconcilerPins allows the broker to publish its certificate before
// the reconciler starts. An empty pin set allows no control calls.
func (v BootstrapVolume) InitializeReconcilerPins(ctx context.Context) error {
	data, err := v.Read(ctx, ReconcilerPinPath, 0, 0, ReconcilerPinMode, brokercontrol.MaxControlFile)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return v.Publish(ctx, ReconcilerPinPath, 0, 0, ReconcilerPinMode, nil)
	}
	if err != nil {
		return err
	}
	_, err = brokercontrol.ParsePins(data)
	return err
}

// PublishReconcilerPin stages the reconciler's public identity before the
// broker starts or reconnects.
func (v BootstrapVolume) PublishReconcilerPin(ctx context.Context, pin brokercontrol.PeerPin) error {
	return v.Replace(ctx, ReconcilerPinPath, 0, 0, ReconcilerPinMode, brokercontrol.EncodePins([]brokercontrol.PeerPin{pin}))
}

// ReadBrokerCertificatePin verifies the public certificate published by the
// broker on this authenticated, owned Incus volume.
func (v BootstrapVolume) ReadBrokerCertificatePin(ctx context.Context, id brokercontrol.PeerIdentity, uid, gid uint32) (brokercontrol.PeerPin, error) {
	data, err := v.Read(ctx, BrokerCertPath, uid, gid, BrokerCertMode, brokercontrol.MaxControlFile)
	if err != nil {
		return brokercontrol.PeerPin{}, err
	}
	return brokercontrol.PinnedCertificate(id, data)
}

// PinnedReconcilerArgs configures managed discovery of the primary broker.
func PinnedReconcilerArgs(broker string, member uuid.UUID) []string {
	return []string{"-control-broker", broker, "-control-member", member.String(),
		"-control-self-signed-key", brokercontrol.ReconcilerKeyPath("/ops-certs")}
}

// PinnedBrokerArgs configures the primary broker's private NIC listener.
func PinnedBrokerArgs(scope brokercontrol.Scope) []string {
	return []string{"-control-interface", BrokerControlInterface,
		"-control-deployment", scope.Deployment.String(), "-control-member", scope.Member.String(),
		"-control-self-signed-key", "/ops-state" + BrokerPrivateStateDir + "/broker-control.pem",
		"-control-self-signed-cert", BrokerExchangeMount + BrokerCertPath,
		"-control-reconciler-pins", BrokerExchangeMount + ReconcilerPinPath}
}
