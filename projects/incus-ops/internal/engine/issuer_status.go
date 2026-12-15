package engine

import (
	"context"
	"reflect"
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
	issuerStatusSyncPeriod = certSyncInterval
)

// IssuerStatus describes the CA of one internal issuer purpose. Its ID is
// the purpose. ObservedAt is when the current content was first observed; a
// resync that finds the same content leaves the resource untouched.
type IssuerStatus struct {
	Name        string
	Purpose     string
	Fingerprint string
	NotAfter    time.Time
	Generation  string
	ObservedAt  time.Time
}

func (s IssuerStatus) DeepCopy() IssuerStatus { return s }

// IssuedCertificateStatus describes one certificate an internal issuer
// signed: its subject identity, SANs, expiry and generation. Its ID is
// "<purpose>/<name>"; ObservedAt behaves as in IssuerStatus.
type IssuedCertificateStatus struct {
	Name        string
	Purpose     string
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
	issuers []issuerMetadata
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
	current := make(map[string]bool)
	for _, iss := range c.issuers {
		ca := iss.CA()
		purpose := string(ca.Purpose)
		if err := modifyObserved[IssuerStatus, issuerStatusExtension](ctx, r, metadata(issuerStatusType, purpose), IssuerStatus{
			Name: ca.Name, Purpose: purpose, Fingerprint: ca.Fingerprint, NotAfter: ca.NotAfter, Generation: ca.Generation,
		}, now, func(s *IssuerStatus) *time.Time { return &s.ObservedAt }); err != nil {
			return err
		}
		issued, err := iss.Certificates(ctx)
		if err != nil {
			return err
		}
		for _, cert := range issued {
			id := purpose + "/" + cert.Name
			current[id] = true
			if err := modifyObserved[IssuedCertificateStatus, issuedCertStatusExtension](ctx, r, metadata(issuedCertStatusType, id), IssuedCertificateStatus{
				Name: cert.Name, Purpose: purpose, CommonName: cert.CommonName,
				DNSNames: slices.Clone(cert.DNSNames), IPAddresses: slices.Clone(cert.IPAddresses), URIs: slices.Clone(cert.URIs),
				NotAfter: cert.NotAfter, Generation: cert.Generation,
			}, now, func(s *IssuedCertificateStatus) *time.Time { return &s.ObservedAt }); err != nil {
				return err
			}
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

// modifyObserved writes want unless the resource already holds the same
// content, in which case the resource and its ObservedAt stay untouched.
func modifyObserved[T interface{ DeepCopy() T }, E typed.Extension](
	ctx context.Context, r controller.Runtime, md resource.Metadata, want T, now time.Time, observed func(*T) *time.Time,
) error {
	var empty T
	return r.Modify(ctx, typed.NewResource[T, E](md, empty), func(val resource.Resource) error {
		spec := val.(*typed.Resource[T, E]).TypedSpec()
		candidate := want.DeepCopy()
		*observed(&candidate) = *observed(spec)
		if reflect.DeepEqual(candidate, *spec) {
			return nil
		}
		*observed(&candidate) = now
		*spec = candidate
		return nil
	})
}
