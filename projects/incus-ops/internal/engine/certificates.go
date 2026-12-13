package engine

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/instancedns"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

const (
	certStatusType     = "CertificateStatuses.incus-ops.io"
	certSyncInterval   = 10 * time.Minute
	certMaxParallelism = 4

	// certRevocationFailed marks a removed Certificate whose material could
	// not be revoked yet.
	certRevocationFailed = "certificate_revocation_failed"
)

type CertificateConfig struct {
	StorageDir string
	ACMECA     string
	ACMEEmail  string
}

func (c CertificateConfig) Enabled() bool {
	return c.StorageDir != ""
}

// CertificateStatus is metadata-only COSI status for one Certificate resource.
// Private key bytes never appear in COSI state.
type CertificateStatus struct {
	Revision   journal.Revision
	Name       string
	DNSNames   []string
	Generation string
	NotAfter   time.Time
	Ready      bool
	Reason     string
	ObservedAt time.Time
}

func (s CertificateStatus) DeepCopy() CertificateStatus {
	s.DNSNames = slices.Clone(s.DNSNames)
	return s
}

type certStatusExtension struct{}

func (certStatusExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: certStatusType, DefaultNamespace: observer.Namespace}
}

type certStatusResource = typed.Resource[CertificateStatus, certStatusExtension]

type certificateManager interface {
	Ensure(ctx context.Context, req certs.EnsureRequest) (certs.EnsureResult, error)
	Revoke(name string) error
	// Held lists every certificate that still has material.
	Held(ctx context.Context) ([]string, error)
}

type certificateController struct {
	store       *journal.Journal
	st          state.State
	rpc         *brokercontrol.Client
	epoch       uuid.UUID
	manager     certificateManager
	authority   *material.Authority
	metrics     *telemetry.Reconcile
	newProvider func(providerName string, spec manifest.DNSProviderSpec, rev policy.Revision) certmagic.DNSProvider
}

func (c *certificateController) Name() string { return "CertificateController" }

func (c *certificateController) Inputs() []controller.Input {
	return []controller.Input{
		{Namespace: observer.Namespace, Type: sourceType, Kind: controller.InputWeak},
		{Namespace: observer.Namespace, Type: brokerPolicyType, Kind: controller.InputWeak},
	}
}

func (c *certificateController) Outputs() []controller.Output {
	return []controller.Output{
		{Type: certStatusType, Kind: controller.OutputExclusive},
	}
}

func (c *certificateController) Run(ctx context.Context, r controller.Runtime, _ *zap.Logger) error {
	ticker := time.NewTicker(certSyncInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := c.syncAll(ctx, r); err != nil {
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

func (c *certificateController) syncAll(ctx context.Context, r controller.Runtime) error {
	active, err := readSource(ctx, c.st)
	if state.IsNotFoundError(err) || (err == nil && active.graph == nil) {
		return nil
	}
	if err != nil {
		return err
	}

	if active.Fresh && !active.graph.inclusion.Partial() && !active.graph.managementPending() {
		if err := c.revokeRemoved(ctx, r, active); err != nil {
			return err
		}
	}

	names := slices.Sorted(maps.Keys(active.graph.certificates))
	if len(names) == 0 {
		return nil
	}

	// Verify policy ACK once per sync round when broker policy is active.
	var policyRev policy.Revision
	policyReady := true
	if c.store != nil && c.rpc != nil && c.epoch != uuid.Nil {
		policyReady = false
		if prepared, err := c.store.PreparedPolicy(ctx, c.epoch); err == nil && prepared.Source == active.Revision {
			if ack, err := readBrokerAck(ctx, c.rpc, prepared.Revision); err == nil && ack.Current(prepared.Revision, time.Now(), brokerAckMaxAge) {
				policyRev = prepared.Revision
				policyReady = true
			}
		}
	}

	round, cancel := context.WithCancel(ctx)
	jobs := make(chan string, len(names))
	for _, name := range names {
		jobs <- name
	}
	close(jobs)
	results := make(chan CertificateStatus)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	for range min(len(names), certMaxParallelism) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for name := range jobs {
				if round.Err() != nil {
					return
				}
				status := c.reconcileOne(round, active, active.graph.certificates[name], policyRev, policyReady)
				select {
				case results <- status:
				case <-round.Done():
					return
				}
			}
		}()
	}

	for range names {
		var status CertificateStatus
		select {
		case <-ctx.Done():
			return nil
		case status = <-results:
		}
		current, err := readSource(ctx, c.st)
		if err != nil {
			return err
		}
		if current.Revision != active.Revision || current.Fresh != active.Fresh {
			return nil
		}
		res := typed.NewResource[CertificateStatus, certStatusExtension](metadata(certStatusType, status.Name), CertificateStatus{})
		if err := r.Modify(ctx, res, func(val resource.Resource) error {
			*val.(*certStatusResource).TypedSpec() = status
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// revokeRemoved revokes material for Certificates removed from the active
// snapshot. Held material is the durable evidence that revocation is still
// owed, so a restart cannot lose it. A removed Certificate keeps a status
// while its material remains; a failed revocation is recorded on it, counted
// as a certificate error and retried on the next sync.
func (c *certificateController) revokeRemoved(ctx context.Context, r controller.Runtime, active sourceSpec) error {
	list, err := c.st.List(ctx, resource.NewMetadata(observer.Namespace, certStatusType, "", resource.VersionUndefined))
	if err != nil {
		return err
	}
	held, err := c.manager.Held(ctx)
	if err != nil {
		return err
	}
	removed := map[string]struct{}{}
	for _, item := range list.Items {
		removed[item.Metadata().ID()] = struct{}{}
	}
	for _, name := range held {
		removed[name] = struct{}{}
	}
	for _, name := range slices.Sorted(maps.Keys(removed)) {
		if _, desired := active.graph.certificates[name]; desired {
			continue
		}
		res := typed.NewResource[CertificateStatus, certStatusExtension](metadata(certStatusType, name), CertificateStatus{})
		if c.manager.Revoke(name) != nil {
			c.metrics.CertificateObserved(name, time.Time{}, true)
			if err := r.Modify(ctx, res, func(val resource.Resource) error {
				*val.(*certStatusResource).TypedSpec() = CertificateStatus{
					Revision: active.Revision, Name: name, Reason: certRevocationFailed, ObservedAt: time.Now().UTC(),
				}
				return nil
			}); err != nil {
				return err
			}
			continue
		}
		if err := r.Destroy(ctx, res.Metadata()); err != nil && !state.IsNotFoundError(err) {
			return err
		}
	}
	return nil
}

func (c *certificateController) reconcileOne(
	ctx context.Context,
	active sourceSpec,
	cert manifest.Certificate,
	policyRev policy.Revision,
	policyReady bool,
) CertificateStatus {
	now := time.Now().UTC()
	status := CertificateStatus{
		Revision:   active.Revision,
		Name:       cert.Metadata.Name,
		DNSNames:   slices.Clone(cert.Spec.DNSNames),
		ObservedAt: now,
	}
	if !active.Fresh {
		status.Reason = "source_unverified"
		return status
	}
	if active.graph.managementPending() {
		status.Reason = "management_handoff_unavailable"
		return status
	}
	if !policyReady {
		status.Reason = "policy_waiting_for_ack"
		return status
	}
	plan, ok := active.graph.dnsPlans[cert.Spec.DNSProviderRef.Name]
	if !ok || plan.config.Cloudflare == nil {
		status.Reason = "dns_provider_unavailable"
		c.metrics.CertificateObserved(cert.Metadata.Name, time.Time{}, true)
		return status
	}
	provider := c.dnsProvider(active.graph.dns[cert.Spec.DNSProviderRef.Name], cert.Spec.DNSProviderRef.Name, plan.config, policyRev)
	res, err := c.manager.Ensure(ctx, certs.EnsureRequest{
		Name:        cert.Metadata.Name,
		DNSNames:    cert.Spec.DNSNames,
		DNSProvider: provider,
	})
	if err != nil {
		status.Reason = "certificate_issuance_failed"
		c.metrics.CertificateObserved(cert.Metadata.Name, time.Time{}, true)
		return status
	}
	status.Generation = res.Generation
	status.NotAfter = res.NotAfter
	status.Ready = true
	status.Reason = "certificate_ready"
	c.metrics.CertificateObserved(cert.Metadata.Name, res.NotAfter, false)
	return status
}

func (c *certificateController) dnsProvider(grant policy.DNSGrant, providerName string, spec manifest.DNSProviderSpec, rev policy.Revision) certmagic.DNSProvider {
	if c.newProvider != nil {
		return c.newProvider(providerName, spec, rev)
	}
	cf := spec.Cloudflare
	return &certs.CloudflareDNS01Provider{
		ZoneID:         cf.ZoneID,
		Zone:           cf.Zone,
		AllowedDomains: spec.AllowedDomains,
		Token: func(ctx context.Context) (string, error) {
			if c.authority == nil {
				return "", instancedns.ErrCredentialUnavailable
			}
			return c.authority.ResolveDNSGrant(ctx, grant)
		},
	}
}
