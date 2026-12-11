package engine

import (
	"context"
	"slices"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/issuer"
	"github.com/sphr2k/incus-ops/internal/observer"
)

// The internal certificate issuer (ADR-041) publishes metadata-only status
// resources. They are internal: no manifest authors them and no public API
// exposes them. Key bytes never appear in COSI state.
const (
	issuerStatusType       = "IssuerStatuses.incus-ops.io"
	issuedCertStatusType   = "IssuedCertificateStatuses.incus-ops.io"
	issuerStatusID         = "internal"
	issuerStatusSyncPeriod = certSyncInterval
)

// IssuerStatus describes the internal issuer's CA.
type IssuerStatus struct {
	Name        string
	Fingerprint string
	NotAfter    time.Time
	Generation  string
	ObservedAt  time.Time
}

func (s IssuerStatus) DeepCopy() IssuerStatus { return s }

// IssuedCertificateStatus describes one certificate the internal issuer
// signed: its subject identity, SANs, expiry and generation.
type IssuedCertificateStatus struct {
	Name        string
	CommonName  string
	DNSNames    []string
	IPAddresses []string
	URIs        []string
	NotAfter    time.Time
	Generation  string
	ObservedAt  time.Time
}

func (s IssuedCertificateStatus) DeepCopy() IssuedCertificateStatus {
	s.DNSNames = slices.Clone(s.DNSNames)
	s.IPAddresses = slices.Clone(s.IPAddresses)
	s.URIs = slices.Clone(s.URIs)
	return s
}

type issuerStatusExtension struct{}

func (issuerStatusExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: issuerStatusType, DefaultNamespace: observer.Namespace}
}

type issuedCertStatusExtension struct{}

func (issuedCertStatusExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: issuedCertStatusType, DefaultNamespace: observer.Namespace}
}

type (
	issuerStatusResource     = typed.Resource[IssuerStatus, issuerStatusExtension]
	issuedCertStatusResource = typed.Resource[IssuedCertificateStatus, issuedCertStatusExtension]
)

// issuerMetadata is the metadata-only view of the internal issuer.
type issuerMetadata interface {
	CA() issuer.CAInfo
	Certificates(ctx context.Context) ([]issuer.CertificateInfo, error)
}

// issuerStatusController mirrors the internal issuer's CA and issued
// certificates into COSI status. The runtime does not register it yet; the
// first consumer slice (#500) does.
type issuerStatusController struct {
	issuer issuerMetadata
	// period is the resync interval; zero uses issuerStatusSyncPeriod.
	period time.Duration
}

func (c *issuerStatusController) Name() string { return "IssuerStatusController" }

func (c *issuerStatusController) Inputs() []controller.Input { return nil }

func (c *issuerStatusController) Outputs() []controller.Output {
	return []controller.Output{
		{Type: issuerStatusType, Kind: controller.OutputExclusive},
		{Type: issuedCertStatusType, Kind: controller.OutputExclusive},
	}
}

func (c *issuerStatusController) Run(ctx context.Context, r controller.Runtime, _ *zap.Logger) error {
	period := c.period
	if period <= 0 {
		period = issuerStatusSyncPeriod
	}
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := c.sync(ctx, r); err != nil {
			return err
		}
		r.ResetRestartBackoff()
		select {
		case <-ctx.Done():
			return nil
		case <-r.EventCh():
		case <-ticker.C:
		}
	}
	return nil
}

func (c *issuerStatusController) sync(ctx context.Context, r controller.Runtime) error {
	now := time.Now().UTC()
	ca := c.issuer.CA()
	if err := r.Modify(ctx, typed.NewResource[IssuerStatus, issuerStatusExtension](metadata(issuerStatusType, issuerStatusID), IssuerStatus{}),
		func(val resource.Resource) error {
			*val.(*issuerStatusResource).TypedSpec() = IssuerStatus{
				Name: ca.Name, Fingerprint: ca.Fingerprint, NotAfter: ca.NotAfter, Generation: ca.Generation, ObservedAt: now,
			}
			return nil
		}); err != nil {
		return err
	}
	issued, err := c.issuer.Certificates(ctx)
	if err != nil {
		return err
	}
	current := make(map[string]bool, len(issued))
	for _, cert := range issued {
		current[cert.Name] = true
		status := IssuedCertificateStatus{
			Name: cert.Name, CommonName: cert.CommonName,
			DNSNames: slices.Clone(cert.DNSNames), IPAddresses: slices.Clone(cert.IPAddresses), URIs: slices.Clone(cert.URIs),
			NotAfter: cert.NotAfter, Generation: cert.Generation, ObservedAt: now,
		}
		if err := r.Modify(ctx, typed.NewResource[IssuedCertificateStatus, issuedCertStatusExtension](metadata(issuedCertStatusType, cert.Name), IssuedCertificateStatus{}),
			func(val resource.Resource) error {
				*val.(*issuedCertStatusResource).TypedSpec() = status
				return nil
			}); err != nil {
			return err
		}
	}
	list, err := r.List(ctx, resource.NewMetadata(observer.Namespace, issuedCertStatusType, "", resource.VersionUndefined))
	if err != nil {
		return err
	}
	for _, item := range list.Items {
		if current[item.Metadata().ID()] {
			continue
		}
		if err := r.Destroy(ctx, item.Metadata()); err != nil && !state.IsNotFoundError(err) {
			return err
		}
	}
	return nil
}
