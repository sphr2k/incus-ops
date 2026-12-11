package brokercontrol

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/issuer"
)

const (
	// ControlCertLifetime is the validity of an issued reconciler or broker
	// control identity.
	ControlCertLifetime = 30 * 24 * time.Hour
	// ControlCertRenewBefore is how long before expiry it is reissued.
	ControlCertRenewBefore = 10 * 24 * time.Hour

	reconcilerCertName   = "control-reconciler"
	brokerCertNamePrefix = "control-broker-"
)

// ControlIssuer is the internal certificate issuer as broker control uses it
// (implemented by *issuer.Issuer opened with ControlIssuerConfig).
type ControlIssuer interface {
	Purpose() issuer.Purpose
	Ensure(ctx context.Context, req certs.EnsureRequest) (certs.EnsureResult, error)
	ReadProjection(ctx context.Context, name string) (certs.Projection, error)
	TrustBundle() issuer.TrustBundle
}

// ControlIssuerConfig is the configuration of the deployment's control
// issuer: its own CA, directory and trust bundle, constrained to the
// reserved incus-ops://control identity space. Its certificates never appear
// in the general issuer, so the certificate controller cannot revoke them.
func ControlIssuerConfig(certStorageDir string, deployment uuid.UUID) issuer.Config {
	return issuer.Config{
		Dir:             issuer.DirFor(certStorageDir, issuer.PurposeControl),
		Name:            deployment.String(),
		Purpose:         issuer.PurposeControl,
		DefaultLifetime: ControlCertLifetime,
	}
}

// MemberCredentials is what one broker enrollment and the reconciler need to
// authenticate each other, issued by the internal issuer instead of being
// provided by the operator.
type MemberCredentials struct {
	// Peer is the reconciler's view of the broker for NewMemberClients;
	// its Pins hold the broker leaf pin.
	Peer MemberPeer
	// Reconciler is the reconciler's client identity and Roots the trust
	// bundle, both for NewMemberClients.
	Reconciler tls.Certificate
	Roots      *x509.CertPool

	// BrokerChainPEM, BrokerKeyPEM and TrustBundlePEM are the broker's
	// -control-tls-cert, -control-tls-key and -control-client-ca files.
	BrokerChainPEM []byte
	BrokerKeyPEM   []byte
	TrustBundlePEM []byte
	// ReconcilerPins are the broker's -control-reconciler-pin values.
	ReconcilerPins []PeerPin
}

// IssueMemberCredentials requests the reconciler client identity and the
// server identity of one broker enrollment from the internal issuer and
// returns the material and pins MemberPeer and the broker need. Each leaf
// carries exactly the PeerIdentity URI SAN; the broker leaf also names the
// host of origin, the HTTPS origin the reconciler dials. Repeated calls reuse
// both leaves until they reach ControlCertRenewBefore.
//
// Pins name the current leaves only. Keeping a replaced leaf's pin for a
// rotation overlap is stage 2 of ADR-041.
func IssueMemberCredentials(ctx context.Context, iss ControlIssuer, deployment, enrollment, epoch uuid.UUID, origin string) (MemberCredentials, error) {
	reconcilerID := ReconcilerIdentity(deployment)
	brokerID := BrokerIdentity(deployment, enrollment)
	if iss == nil || !reconcilerID.Valid() || !brokerID.Valid() || epoch == uuid.Nil {
		return MemberCredentials{}, errors.New("broker control credentials require an issuer, deployment, enrollment and epoch")
	}
	if iss.Purpose() != issuer.PurposeControl {
		return MemberCredentials{}, errors.New("broker control credentials require the control issuer")
	}
	dnsNames, ips, err := originNames(origin)
	if err != nil {
		return MemberCredentials{}, err
	}
	reconciler, err := issueControl(ctx, iss, reconcilerCertName, reconcilerID, nil, nil)
	if err != nil {
		return MemberCredentials{}, err
	}
	broker, err := issueControl(ctx, iss, brokerCertNamePrefix+enrollment.String(), brokerID, dnsNames, ips)
	if err != nil {
		return MemberCredentials{}, err
	}
	bundle := iss.TrustBundle()
	brokerPin := PeerPin(sha256.Sum256(broker.pair.Certificate[0]))
	reconcilerPin := PeerPin(sha256.Sum256(reconciler.pair.Certificate[0]))
	return MemberCredentials{
		Peer: MemberPeer{
			Deployment: deployment, Enrollment: enrollment, Epoch: epoch, Origin: origin,
			Pins: []PeerPin{brokerPin},
		},
		Reconciler:     reconciler.pair,
		Roots:          bundle.Pool(),
		BrokerChainPEM: broker.projection.ChainPEM,
		BrokerKeyPEM:   broker.projection.KeyPEM,
		TrustBundlePEM: bundle.PEM(),
		ReconcilerPins: []PeerPin{reconcilerPin},
	}, nil
}

type issuedControl struct {
	pair       tls.Certificate
	projection certs.Projection
}

func issueControl(ctx context.Context, iss ControlIssuer, name string, id PeerIdentity, dnsNames []string, ips []net.IP) (issuedControl, error) {
	uri, err := id.URI()
	if err != nil {
		return issuedControl{}, err
	}
	usage := x509.ExtKeyUsageServerAuth
	if id.Role == RoleReconciler {
		usage = x509.ExtKeyUsageClientAuth
	}
	if _, err := iss.Ensure(ctx, certs.EnsureRequest{
		Name:        name,
		DNSNames:    dnsNames,
		IPAddresses: ips,
		URIs:        []*url.URL{uri},
		Usages:      []x509.ExtKeyUsage{usage},
		Lifetime:    ControlCertLifetime,
		RenewBefore: ControlCertRenewBefore,
	}); err != nil {
		return issuedControl{}, err
	}
	proj, err := iss.ReadProjection(ctx, name)
	if err != nil {
		return issuedControl{}, err
	}
	pair, err := tls.X509KeyPair(proj.ChainPEM, proj.KeyPEM)
	if err != nil || pair.Leaf == nil {
		return issuedControl{}, errors.New("issued broker control identity is not a key pair")
	}
	if err := id.VerifyCert(pair.Leaf); err != nil {
		return issuedControl{}, err
	}
	return issuedControl{pair: pair, projection: proj}, nil
}

// originNames returns the host of an HTTPS broker origin as the DNS name or
// IP address the broker leaf must carry.
func originNames(origin string) ([]string, []net.IP, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, nil, errors.New("broker control requires an HTTPS origin")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		return nil, []net.IP{ip}, nil
	}
	return []string{u.Hostname()}, nil, nil
}
