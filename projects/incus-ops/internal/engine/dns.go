package engine

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/instancedns"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const dnsStatusType = "DNSStatuses.incus-ops.io"

type dnsPlan struct {
	config       manifest.DNSProviderSpec
	publications []instancedns.Publication
	// projects are the deployment's projects, whose owned records the
	// provider removes once their hostname is no longer published.
	projects []string
	// elsewhere are the hostnames the deployment's other providers publish.
	elsewhere []string
}

// publishes reports whether the provider is configured to publish address
// records. An ACME-only provider has no target or owner.
func (p dnsPlan) publishes() bool {
	cfg := p.config.Cloudflare
	return len(p.publications) > 0 || (cfg != nil && cfg.Target != "" && cfg.Owner != "")
}

type dnsStatus struct {
	Revision, Reason string
	ObservedAt       time.Time
}

func (s dnsStatus) DeepCopy() dnsStatus { return s }

type dnsExtension struct{}

func (dnsExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: dnsStatusType, DefaultNamespace: observer.Namespace}
}

type dnsResource = typed.Resource[dnsStatus, dnsExtension]
type dnsProviderClient interface {
	instancedns.Records
	CheckZone(context.Context, string) error
}

type dnsController struct {
	store       *journal.Journal
	st          state.State
	rpc         *brokercontrol.Client
	epoch       uuid.UUID
	authority   *material.Authority
	newProvider func(string, string, string) dnsProviderClient
}

func (*dnsController) Name() string { return "DNSController" }
func (*dnsController) Inputs() []controller.Input {
	return []controller.Input{
		{Namespace: observer.Namespace, Type: sourceType, Kind: controller.InputWeak},
		{Namespace: observer.Namespace, Type: brokerPolicyType, Kind: controller.InputWeak},
	}
}
func (*dnsController) Outputs() []controller.Output {
	return []controller.Output{{Type: dnsStatusType, Kind: controller.OutputExclusive}}
}

func (c *dnsController) Run(ctx context.Context, r controller.Runtime, _ *zap.Logger) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	previous := make(map[string]dnsStatus)
	for ctx.Err() == nil {
		current := c.sync(ctx)
		for provider, status := range current {
			if previous[provider] == status {
				continue
			}
			empty := typed.NewResource[dnsStatus, dnsExtension](metadata(dnsStatusType, provider), dnsStatus{})
			if err := r.Modify(ctx, empty, func(value resource.Resource) error {
				*value.(*dnsResource).TypedSpec() = status
				return nil
			}); err != nil {
				return err
			}
		}
		for provider := range previous {
			if _, ok := current[provider]; !ok {
				if err := r.Destroy(ctx, metadata(dnsStatusType, provider)); err != nil && !state.IsNotFoundError(err) {
					return err
				}
			}
		}
		previous = current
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

func (c *dnsController) sync(ctx context.Context) map[string]dnsStatus {
	statuses := make(map[string]dnsStatus)
	active, err := readSource(ctx, c.st)
	if err != nil || active.graph == nil {
		return statuses
	}
	prepared, policyErr := c.store.PreparedPolicy(ctx, c.epoch)
	ack, ackErr := readBrokerAck(ctx, c.rpc, prepared.Revision)
	for _, provider := range slices.Sorted(maps.Keys(active.graph.dnsPlans)) {
		plan := active.graph.dnsPlans[provider]
		reason := "dns_waiting_for_source"
		if active.Fresh && !active.graph.inclusion.Partial() && !active.graph.managementPending() {
			reason = "dns_waiting_for_broker"
			if !plan.publishes() {
				reason = "dns_idle"
			} else if policyErr == nil && ackErr == nil && prepared.Source == active.Revision &&
				ack.Current(prepared.Revision, time.Now(), brokerAckMaxAge) {
				// Without publications the provider still removes the
				// records it owns.
				reason = c.reconcileProvider(ctx, active.graph.dns[provider], plan, prepared)
				if reason == "dns_ready" && len(plan.publications) == 0 {
					reason = "dns_idle"
				}
			}
		}
		statuses[provider] = dnsStatus{Revision: active.Revision.Commit, Reason: reason, ObservedAt: time.Now().UTC()}
	}
	return statuses
}

// reconcileProvider publishes the records of one DNS provider. The token is
// resolved by the reconciler's own authority from the grant compiled into the
// accepted snapshot the acknowledged policy was prepared from.
func (c *dnsController) reconcileProvider(ctx context.Context, grant policy.DNSGrant, plan dnsPlan, prepared journal.PolicyPublication) string {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cfg := plan.config.Cloudflare
	if c.authority == nil || grant.ZoneID != cfg.ZoneID {
		return "dns_credential_unavailable"
	}
	token, err := c.authority.ResolveDNSGrant(ctx, grant)
	if err != nil {
		return "dns_credential_unavailable"
	}
	api := c.newProvider(cfg.ZoneID, cfg.Zone, token)
	if err := api.CheckZone(ctx, cfg.Zone); err != nil {
		return "dns_zone_unavailable"
	}
	guarded := dnsWriter{Records: api, submit: func(write func() error) error {
		return c.store.SubmitDNSPolicy(ctx, prepared, func() error {
			ack, err := readBrokerAck(ctx, c.rpc, prepared.Revision)
			if err != nil || !ack.Current(prepared.Revision, time.Now(), brokerAckMaxAge) {
				return instancedns.ErrCredentialUnavailable
			}
			return write()
		})
	}}
	_, err = instancedns.Sync(ctx, instancedns.Config{Zone: cfg.Zone, Target: cfg.Target, Owner: cfg.Owner, AllowedDomains: plan.config.AllowedDomains, Projects: plan.projects, Published: plan.elsewhere}, plan.publications, guarded, true)
	if err != nil {
		return "dns_reconcile_blocked"
	}
	return "dns_ready"
}

type dnsWriter struct {
	instancedns.Records
	submit func(func() error) error
}

func (w dnsWriter) Create(ctx context.Context, record instancedns.Record) error {
	return w.submit(func() error { return w.Records.Create(ctx, record) })
}
func (w dnsWriter) Update(ctx context.Context, id string, record instancedns.Record) error {
	return w.submit(func() error { return w.Records.Update(ctx, id, record) })
}
func (w dnsWriter) Delete(ctx context.Context, id string) error {
	return w.submit(func() error { return w.Records.Delete(ctx, id) })
}
