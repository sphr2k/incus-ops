// Package material implements the reconciler-side central material authority
// defined by ADR-032. It resolves localFile, Doppler, and CertMagic inputs
// centrally, enforces protected-source exclusions (including provider aliases),
// deduplicates refreshes across members, resolves purpose-bound management
// credentials directly inside reconcile, and produces bounded workload
// MaterialBundles for enrolled member brokers.
package material

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	defaultRefreshInterval = 15 * time.Minute
	maxSecretBytes         = policy.MaxResolutionBody
	maxTokenBytes          = 1024
)

var (
	ErrProtectedSource    = errors.New("workload projection references a protected credential source")
	ErrPurposeDenied      = errors.New("credential purpose or scope is not authorized")
	ErrSourceMissing      = errors.New("required material source or key is missing")
	ErrSourceDenied       = errors.New("material provider denied access")
	ErrSourceUnavailable  = errors.New("material provider is unavailable")
	ErrCertificateUnready = errors.New("certificate material is not ready or expired")
	ErrMaterialOversized  = errors.New("rendered workload material exceeds size limit")
	ErrInvalidProjection  = errors.New("invalid workload material projection")
)

// DopplerReader fetches selected keys from one Doppler project/config using a
// reconciler-private service token.
type DopplerReader interface {
	Resolve(ctx context.Context, project, config, token string, keys []string) (map[string]string, error)
}

// DopplerReaderFunc adapts a function to DopplerReader.
type DopplerReaderFunc func(ctx context.Context, project, config, token string, keys []string) (map[string]string, error)

func (f DopplerReaderFunc) Resolve(ctx context.Context, project, config, token string, keys []string) (map[string]string, error) {
	return f(ctx, project, config, token, keys)
}

// CertificateReader reads coherent certificate projections directly from
// reconcile's private CertMagic storage (implemented by *certs.Manager).
type CertificateReader interface {
	ReadProjection(ctx context.Context, name string) (certs.Projection, error)
}

// Config configures the central material authority inside reconcile.
type Config struct {
	CredentialsDir string
	Doppler        DopplerReader
	Certs          CertificateReader
	Now            func() time.Time
}

type cachedEntry struct {
	value     string
	fetchedAt time.Time
}

type cachedSnapshot struct {
	entries map[string]cachedEntry
}

type bindingState struct {
	incarnation uuid.UUID
	revision    uint64
	generation  string
	digest      [sha256.Size]byte
	issuedAt    time.Time
	freshUntil  time.Time
	env         map[string]string
	files       map[string]string
}

// ResolveResult returns the compiled workload MaterialBundle along with whether
// effective outputs changed relative to the binding's previous generation.
type ResolveResult struct {
	Bundle  brokercontrol.MaterialBundle
	Changed bool
}

// RegistryCredentials holds purpose-bound registry pull credentials resolved
// directly inside reconcile for one pinned origin and repository.
type RegistryCredentials struct {
	Registry   string
	Repository string
	Username   string
	Password   string
}

// Authority owns provider resolution, deduplicated refresh, effective-output
// comparison, and protected-source enforcement in reconcile.
type Authority struct {
	credentialsDir string
	doppler        DopplerReader
	certs          CertificateReader
	nowFn          func() time.Time

	mu        sync.Mutex
	snapshots map[string]*cachedSnapshot
	bindings  map[string]*bindingState
	// resident is the highest delivery revision a broker reported for an
	// incarnation. The authority's own counter lives in memory, so after a
	// restart or a denial it continues above what the broker already holds.
	resident map[string]residentRevision
}

type residentRevision struct {
	incarnation uuid.UUID
	revision    uint64
}

func NewAuthority(cfg Config) (*Authority, error) {
	if cfg.CredentialsDir != "" && !filepath.IsAbs(cfg.CredentialsDir) {
		return nil, errors.New("material authority credentials directory must be an absolute path")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Authority{
		credentialsDir: cfg.CredentialsDir,
		doppler:        cfg.Doppler,
		certs:          cfg.Certs,
		nowFn:          nowFn,
		snapshots:      make(map[string]*cachedSnapshot),
		bindings:       make(map[string]*bindingState),
	}, nil
}

func (a *Authority) now() time.Time {
	return a.nowFn().UTC()
}

// ProtectedIndex tracks every {canonicalSource, key} referenced by protected
// management, provider-token, registry pullAuth, or DNS/ACME paths so workload
// projections cannot read them even through equivalent provider aliases.
type ProtectedIndex struct {
	keys map[protectedKey]bool
}

type protectedKey struct {
	source string
	key    string
}

func canonicalLocalSource(spec policy.LocalSource) string {
	dir := path.Clean("/" + strings.TrimPrefix(spec.Directory, "/"))
	return "local:" + spec.Volume + ":" + dir
}

func canonicalDopplerSource(project, config string) string {
	return "doppler:" + project + "/" + config
}

func canonicalProviderSource(src policy.ProviderSource) string {
	switch {
	case src.LocalFile != nil:
		return canonicalLocalSource(*src.LocalFile)
	case src.Doppler != nil:
		return canonicalDopplerSource(src.Doppler.Project, src.Doppler.Config)
	default:
		return ""
	}
}

func canonicalManifestProvider(spec manifest.SecretProviderSpec) string {
	switch {
	case spec.LocalFile != nil:
		return canonicalLocalSource(policy.LocalSource{
			Volume:    spec.LocalFile.Volume,
			Directory: spec.LocalFile.Directory,
		})
	case spec.Doppler != nil:
		return canonicalDopplerSource(spec.Doppler.Project, spec.Doppler.Config)
	default:
		return ""
	}
}

// BuildProtectedIndex compiles all protected {canonicalSource, key} pairs from
// the accepted manifest set. Equivalent provider aliases pointing at the same
// underlying localFile volume/directory or Doppler project/config map to the
// same canonical source and are automatically excluded.
func BuildProtectedIndex(set manifest.Set) ProtectedIndex {
	providers := make(map[string]manifest.SecretProviderSpec, len(set.Providers))
	for _, p := range set.Providers {
		providers[p.Metadata.Name] = p.Spec
	}
	idx := ProtectedIndex{keys: make(map[protectedKey]bool)}
	mark := func(ref manifest.DirectSecretRef) {
		if ref.Provider == "" || ref.Key == "" {
			return
		}
		if spec, ok := providers[ref.Provider]; ok {
			if src := canonicalManifestProvider(spec); src != "" {
				idx.keys[protectedKey{source: src, key: ref.Key}] = true
			}
		}
	}
	if set.IncusOps != nil {
		creds := set.IncusOps.Spec.Credentials
		mark(creds.IncusClientCertificate)
		mark(creds.IncusClientKey)
		if creds.GitToken != nil {
			mark(*creds.GitToken)
		}
	}
	for _, p := range set.Providers {
		if p.Spec.Doppler != nil {
			mark(p.Spec.Doppler.TokenRef)
		}
	}
	for _, dp := range set.DNSProviders {
		if dp.Spec.Cloudflare != nil {
			mark(dp.Spec.Cloudflare.TokenRef)
		}
	}
	for _, inst := range set.Instances {
		if inst.Spec.Source != nil && inst.Spec.Source.OCI != nil && inst.Spec.Source.OCI.PullAuth != nil {
			mark(inst.Spec.Source.OCI.PullAuth.Username)
			mark(inst.Spec.Source.OCI.PullAuth.Password)
		}
	}
	return idx
}

func (p ProtectedIndex) IsProtected(src policy.ProviderSource, key string) bool {
	if len(p.keys) == 0 {
		return false
	}
	canon := canonicalProviderSource(src)
	return canon != "" && p.keys[protectedKey{source: canon, key: key}]
}

// ResolveDNSGrant resolves the token of a compiled policy.DNSGrant inside
// reconcile, from a local file or a Doppler config. It always reads the
// provider: a DNS write must not use a token that was revoked meanwhile.
func (a *Authority) ResolveDNSGrant(ctx context.Context, grant policy.DNSGrant) (string, error) {
	if grant.ZoneID == "" {
		return "", ErrPurposeDenied
	}
	token, err := a.resolveManagementProjection(ctx, grant.Token)
	if err != nil {
		return "", err
	}
	if len(token) > policy.DNSCredentialMaxBytes || strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) {
		return "", ErrSourceMissing
	}
	return token, nil
}

// ResolveRegistryGrant resolves the pull credentials of a compiled
// policy.RegistryGrant inside reconcile. Both values must come from the same
// provider source.
func (a *Authority) ResolveRegistryGrant(ctx context.Context, grant policy.RegistryGrant) (policy.RegistryCredentials, error) {
	// Sources hold pointers, and a grant decoded from a policy bundle never
	// shares them; compare what they name.
	if grant.AuthorizeOnly || canonicalProviderSource(grant.Username.Source) == "" ||
		!reflect.DeepEqual(grant.Username.Source, grant.Password.Source) {
		return policy.RegistryCredentials{}, ErrPurposeDenied
	}
	username, err := a.resolveManagementProjection(ctx, grant.Username)
	if err != nil {
		return policy.RegistryCredentials{}, err
	}
	password, err := a.resolveManagementProjection(ctx, grant.Password)
	if err != nil {
		return policy.RegistryCredentials{}, err
	}
	if len(username)+len(password) > maxSecretBytes {
		return policy.RegistryCredentials{}, ErrMaterialOversized
	}
	return policy.RegistryCredentials{Username: username, Password: password}, nil
}

// VerifyDoppler proves that the token of a declared Doppler provider reads
// exactly the declared project and config. Bootstrap uses it so a deployment
// never starts with a token for another configuration.
func (a *Authority) VerifyDoppler(ctx context.Context, source policy.DopplerSource) error {
	const projectKey, configKey = "DOPPLER_PROJECT", "DOPPLER_CONFIG"
	now := a.now()
	values, _, err := a.readProviderSource(ctx, policy.ProviderSource{Doppler: &source}, []string{configKey, projectKey}, now, now)
	if err != nil {
		return err
	}
	if values[projectKey] != source.Project || values[configKey] != source.Config {
		return ErrSourceDenied
	}
	return nil
}

// resolveManagementProjection renders one scalar management credential from
// its provider source. Management credentials are purpose-bound by their
// compiled grant and never reach a workload.
func (a *Authority) resolveManagementProjection(ctx context.Context, projection policy.Projection) (string, error) {
	plan, err := projection.Plan()
	if err != nil || projection.Structured != nil || projection.Certificate != nil || len(plan.Keys) != 1 {
		return "", ErrPurposeDenied
	}
	now := a.now()
	values, _, err := a.readProviderSource(ctx, projection.Source, plan.Keys, now, now)
	if err != nil {
		return "", err
	}
	rendered, err := plan.Render(values)
	rendered = strings.TrimSpace(rendered)
	if err != nil || rendered == "" {
		return "", ErrSourceMissing
	}
	return rendered, nil
}

// ResolveDNS resolves the purpose-bound Cloudflare API token directly inside
// reconcile for an authorized DNSProvider and zone/name set without using any
// broker socket.
func (a *Authority) ResolveDNS(ctx context.Context, set manifest.Set, providerName, zone string, names []string) (string, error) {
	var target *manifest.DNSProvider
	for i := range set.DNSProviders {
		if set.DNSProviders[i].Metadata.Name == providerName {
			target = &set.DNSProviders[i]
			break
		}
	}
	if target == nil || target.Spec.Cloudflare == nil {
		return "", ErrPurposeDenied
	}
	if zone != "" && !strings.EqualFold(target.Spec.Cloudflare.Zone, zone) {
		return "", ErrPurposeDenied
	}
	for _, name := range names {
		if !dnsNameAllowed(name, target.Spec.AllowedDomains) {
			return "", ErrPurposeDenied
		}
	}
	return a.resolveDirectRef(ctx, set, target.Spec.Cloudflare.TokenRef)
}

func dnsNameAllowed(name string, allowed []string) bool {
	name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	if name == "" {
		return false
	}
	for _, pattern := range allowed {
		p := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(pattern)), ".")
		if p == name {
			return true
		}
		if strings.HasPrefix(p, "*.") {
			suffix := p[1:] // ".example.test"
			if strings.HasSuffix(name, suffix) && len(name) > len(suffix) {
				return true
			}
		}
	}
	return false
}

// ResolveRegistry resolves purpose-bound OCI pull credentials directly inside
// reconcile for the exact canonical registry origin and repository.
func (a *Authority) ResolveRegistry(ctx context.Context, set manifest.Set, registry, repository string) (RegistryCredentials, error) {
	for _, inst := range set.Instances {
		if inst.Spec.Source == nil || inst.Spec.Source.OCI == nil || inst.Spec.Source.OCI.PullAuth == nil {
			continue
		}
		oci := inst.Spec.Source.OCI
		if oci.Registry != registry || oci.Repository != repository {
			continue
		}
		user, err := a.resolveDirectRef(ctx, set, oci.PullAuth.Username)
		if err != nil {
			return RegistryCredentials{}, err
		}
		pass, err := a.resolveDirectRef(ctx, set, oci.PullAuth.Password)
		if err != nil {
			return RegistryCredentials{}, err
		}
		return RegistryCredentials{
			Registry:   oci.Registry,
			Repository: oci.Repository,
			Username:   user,
			Password:   pass,
		}, nil
	}
	return RegistryCredentials{}, ErrPurposeDenied
}

func (a *Authority) resolveDirectRef(ctx context.Context, set manifest.Set, ref manifest.DirectSecretRef) (string, error) {
	var provider *manifest.SecretProvider
	for i := range set.Providers {
		if set.Providers[i].Metadata.Name == ref.Provider {
			provider = &set.Providers[i]
			break
		}
	}
	if provider == nil || provider.Spec.LocalFile == nil {
		return "", ErrPurposeDenied
	}
	raw, err := readLocalFile(a.credentialsDir, policy.LocalSource{
		Volume:    provider.Spec.LocalFile.Volume,
		Directory: provider.Spec.LocalFile.Directory,
	}, ref.Key, maxTokenBytes)
	if err != nil {
		return "", err
	}
	val := strings.TrimSpace(string(raw))
	clear(raw)
	if val == "" {
		return "", ErrSourceMissing
	}
	return val, nil
}

// RetainBindings drops RAM state for revoked or removed bindings immediately.
func (a *Authority) RetainBindings(active map[string]bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, st := range a.bindings {
		if !active[id] {
			clear(st.env)
			clear(st.files)
			delete(a.bindings, id)
		}
	}
	for id := range a.resident {
		if !active[id] {
			delete(a.resident, id)
		}
	}
}

// ObserveResident records the delivery revision a broker reports as resident
// for one incarnation, so the next issued revision is higher. A broker keeps
// its resident revision for its whole session and rejects a lower one.
func (a *Authority) ObserveResident(binding string, incarnation uuid.UUID, revision uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if current, ok := a.resident[binding]; ok && current.incarnation == incarnation && current.revision >= revision {
		return
	}
	if a.resident == nil {
		a.resident = make(map[string]residentRevision)
	}
	a.resident[binding] = residentRevision{incarnation: incarnation, revision: revision}
}

// residentFloor is the revision a broker already holds for this incarnation.
// The authority lock must be held.
func (a *Authority) residentFloor(binding policy.Binding) uint64 {
	if resident, ok := a.resident[binding.ID]; ok && resident.incarnation == binding.ResourceID {
		return resident.revision
	}
	return 0
}

// InvalidateCache clears cached provider snapshots (e.g., on explicit rotation
// or revocation fence).
func (a *Authority) InvalidateCache() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, snap := range a.snapshots {
		clear(snap.entries)
		delete(a.snapshots, k)
	}
}

// ResolveBinding resolves all authorized inputs for one policy.Binding,
// enforcing protected-source exclusions (including aliases), deduplicated
// provider refresh, coherent CertMagic projections, and opaque generation
// stability on no-op refreshes.
func (a *Authority) ResolveBinding(
	ctx context.Context,
	protected ProtectedIndex,
	policyRev policy.Revision,
	session uuid.UUID,
	binding policy.Binding,
	freshSince time.Time,
) (ResolveResult, error) {
	if !policyRev.Valid() || session == uuid.Nil || !policy.ValidBindingID(binding.ID) || binding.ResourceID == uuid.Nil {
		return ResolveResult{}, ErrInvalidProjection
	}

	now := a.now()
	ids := collectBindingKeys(binding)
	if len(ids) == 0 {
		return ResolveResult{}, ErrInvalidProjection
	}

	type sourceGroup struct {
		source policy.ProviderSource
		keys   map[string]bool
	}
	groups := make(map[string]*sourceGroup)
	certNeeds := make(map[policy.CertificateSource]bool)
	plans := make(map[string]policy.ProjectionPlan, len(ids))
	projs := make(map[string]policy.Projection, len(ids))

	for _, id := range ids {
		proj, ok := binding.Outputs[id]
		if !ok {
			return ResolveResult{}, ErrInvalidProjection
		}
		plan, err := proj.Plan()
		if err != nil {
			return ResolveResult{}, ErrInvalidProjection
		}
		plans[id] = plan
		projs[id] = proj
		for _, inp := range plan.Inputs {
			if inp.Certificate != nil {
				certNeeds[*inp.Certificate] = true
				continue
			}
			if protected.IsProtected(inp.Source, inp.Key) {
				return ResolveResult{}, ErrProtectedSource
			}
			rawKey, _ := json.Marshal(inp.Source)
			g := groups[string(rawKey)]
			if g == nil {
				g = &sourceGroup{source: inp.Source, keys: make(map[string]bool)}
				groups[string(rawKey)] = g
			}
			g.keys[inp.Key] = true
		}
	}

	// Default freshness bound from binding refresh interval (15m default).
	ttl := binding.RefreshInterval
	if ttl <= 0 {
		ttl = defaultRefreshInterval
	}
	freshUntil := now.Add(ttl)

	// Resolve batched provider sources with deduplication across members/bindings.
	fetchedBySource := make(map[string]map[string]string, len(groups))
	for srcKey, g := range groups {
		vals, exp, err := a.readProviderSource(ctx, g.source, slices.Sorted(maps.Keys(g.keys)), freshSince, now)
		if err != nil {
			return a.handleResolveFailure(policyRev, session, binding, err, now)
		}
		fetchedBySource[srcKey] = vals
		if !exp.IsZero() && exp.Before(freshUntil) {
			freshUntil = exp
		}
	}

	// Resolve coherent certificate projections directly from reconcile's CertMagic storage.
	certValues := make(map[policy.CertificateSource]string, len(certNeeds))
	if len(certNeeds) > 0 {
		if a.certs == nil {
			return ResolveResult{}, ErrCertificateUnready
		}
		byName := make(map[string][]policy.CertificateSource)
		for cs := range certNeeds {
			byName[cs.Name] = append(byName[cs.Name], cs)
		}
		for certName, parts := range byName {
			proj, err := a.certs.ReadProjection(ctx, certName)
			if err != nil || !now.Before(proj.NotAfter) {
				clear(proj.KeyPEM)
				return ResolveResult{}, ErrCertificateUnready
			}
			if proj.NotAfter.Before(freshUntil) {
				freshUntil = proj.NotAfter
			}
			for _, part := range parts {
				switch part.Part {
				case policy.CertificateChain:
					certValues[part] = string(proj.ChainPEM)
				case policy.CertificatePrivateKey:
					certValues[part] = string(proj.KeyPEM)
				default:
					clear(proj.KeyPEM)
					return ResolveResult{}, ErrInvalidProjection
				}
			}
			clear(proj.KeyPEM)
		}
	}

	if !freshUntil.After(now) {
		return ResolveResult{}, ErrCertificateUnready
	}

	resolveSub := func(sub policy.Projection) (string, error) {
		subPlan, err := sub.Plan()
		if err != nil {
			return "", ErrInvalidProjection
		}
		if sub.Certificate != nil {
			raw, ok := certValues[*sub.Certificate]
			if !ok {
				return "", ErrCertificateUnready
			}
			return subPlan.RenderCertificate(raw)
		}
		srcKey, _ := json.Marshal(sub.Source)
		return subPlan.Render(fetchedBySource[string(srcKey)])
	}

	rendered := make(map[string]string, len(ids))
	for _, id := range ids {
		proj := projs[id]
		plan := plans[id]
		var (
			val string
			err error
		)
		if proj.Structured != nil {
			val, err = plan.RenderStructured(func(_ string, sub policy.Projection) (string, error) {
				return resolveSub(sub)
			})
		} else {
			val, err = resolveSub(proj)
		}
		if err != nil {
			return ResolveResult{}, ErrSourceMissing
		}
		rendered[id] = val
	}

	env := make(map[string]string, len(binding.Env))
	files := make(map[string]string, len(binding.Files))
	size := 0
	for target, sel := range binding.Env {
		v, ok := rendered[sel]
		if !ok || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return ResolveResult{}, ErrSourceMissing
		}
		size += len(target) + len(v)
		if size > maxSecretBytes {
			return ResolveResult{}, ErrMaterialOversized
		}
		env[target] = v
	}
	for target, sel := range binding.Files {
		v, ok := rendered[sel]
		if !ok || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return ResolveResult{}, ErrSourceMissing
		}
		size += len(target) + len(v)
		if size > maxSecretBytes {
			return ResolveResult{}, ErrMaterialOversized
		}
		files[target] = v
	}

	digest := outputDigest(env, files)

	a.mu.Lock()
	defer a.mu.Unlock()
	prev := a.bindings[binding.ID]
	if prev != nil && prev.incarnation == binding.ResourceID && prev.digest == digest {
		// No-op refresh: effective outputs are unchanged (Changed stays false so
		// consumers do not restart/reactivate). If a fresh source read advanced
		// the freshness deadline, issue a fresh delivery revision/generation so
		// the broker can accept the renewed freshness window.
		if freshUntil.After(prev.freshUntil) {
			prev.revision = max(prev.revision, a.residentFloor(binding)) + 1
			prev.generation = "mat-" + uuid.NewString()
			prev.issuedAt = now
			prev.freshUntil = freshUntil
		}
		return ResolveResult{
			Bundle: brokercontrol.MaterialBundle{
				Revision:           policyRev,
				Session:            session,
				Binding:            binding.ID,
				Incarnation:        binding.ResourceID,
				MaterialRevision:   prev.revision,
				MaterialGeneration: prev.generation,
				IssuedAt:           prev.issuedAt,
				FreshUntil:         prev.freshUntil,
				Env:                maps.Clone(env),
				Files:              maps.Clone(files),
			},
			Changed: false,
		}, nil
	}

	nextRev := a.residentFloor(binding) + 1
	if prev != nil && prev.incarnation == binding.ResourceID {
		nextRev = max(nextRev, prev.revision+1)
	}
	nextGen := "mat-" + uuid.NewString()
	if prev != nil {
		clear(prev.env)
		clear(prev.files)
	}
	a.bindings[binding.ID] = &bindingState{
		incarnation: binding.ResourceID,
		revision:    nextRev,
		generation:  nextGen,
		digest:      digest,
		issuedAt:    now,
		freshUntil:  freshUntil,
		env:         maps.Clone(env),
		files:       maps.Clone(files),
	}
	return ResolveResult{
		Bundle: brokercontrol.MaterialBundle{
			Revision:           policyRev,
			Session:            session,
			Binding:            binding.ID,
			Incarnation:        binding.ResourceID,
			MaterialRevision:   nextRev,
			MaterialGeneration: nextGen,
			IssuedAt:           now,
			FreshUntil:         freshUntil,
			Env:                env,
			Files:              files,
		},
		Changed: true,
	}, nil
}

// handleResolveFailure preserves the last usable generation only on transient
// errors within its freshness bound. Explicit denial or missing inputs fence
// the binding immediately.
func (a *Authority) handleResolveFailure(
	policyRev policy.Revision,
	session uuid.UUID,
	binding policy.Binding,
	err error,
	now time.Time,
) (ResolveResult, error) {
	if errors.Is(err, ErrSourceDenied) || errors.Is(err, ErrSourceMissing) || errors.Is(err, ErrProtectedSource) {
		a.mu.Lock()
		if prev := a.bindings[binding.ID]; prev != nil {
			clear(prev.env)
			clear(prev.files)
			delete(a.bindings, binding.ID)
		}
		a.mu.Unlock()
		return ResolveResult{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	prev := a.bindings[binding.ID]
	if prev != nil && prev.incarnation == binding.ResourceID && now.Before(prev.freshUntil) {
		return ResolveResult{
			Bundle: brokercontrol.MaterialBundle{
				Revision:           policyRev,
				Session:            session,
				Binding:            binding.ID,
				Incarnation:        binding.ResourceID,
				MaterialRevision:   prev.revision,
				MaterialGeneration: prev.generation,
				IssuedAt:           prev.issuedAt,
				FreshUntil:         prev.freshUntil,
				Env:                maps.Clone(prev.env),
				Files:              maps.Clone(prev.files),
			},
			Changed: false,
		}, nil
	}
	return ResolveResult{}, err
}

func (a *Authority) readProviderSource(
	ctx context.Context,
	source policy.ProviderSource,
	keys []string,
	freshSince time.Time,
	now time.Time,
) (map[string]string, time.Time, error) {
	switch {
	case source.LocalFile != nil:
		out := make(map[string]string, len(keys))
		size := 0
		for _, k := range keys {
			if ctx.Err() != nil {
				return nil, time.Time{}, ErrSourceUnavailable
			}
			raw, err := readLocalFile(a.credentialsDir, *source.LocalFile, k, maxSecretBytes-size)
			if err != nil {
				return nil, time.Time{}, err
			}
			size += len(raw)
			out[k] = string(raw)
			clear(raw)
		}
		return out, now.Add(defaultRefreshInterval), nil

	case source.Doppler != nil:
		cfg := source.Doppler
		if a.doppler == nil {
			return nil, time.Time{}, ErrSourceUnavailable
		}
		cacheKey := fmt.Sprintf("doppler:%s/%s:%s:%s:%s", cfg.Project, cfg.Config, cfg.Token.Volume, cfg.Token.Directory, cfg.TokenKey)
		var missing []string
		result := make(map[string]string, len(keys))
		var earliestExp time.Time
		if cfg.MaxAge > 0 {
			a.mu.Lock()
			snap := a.snapshots[cacheKey]
			for _, k := range keys {
				if snap != nil {
					if entry, ok := snap.entries[k]; ok {
						keyExp := entry.fetchedAt.Add(cfg.MaxAge)
						if now.Before(keyExp) && (freshSince.IsZero() || !entry.fetchedAt.Before(freshSince)) {
							result[k] = entry.value
							if earliestExp.IsZero() || keyExp.Before(earliestExp) {
								earliestExp = keyExp
							}
							continue
						}
					}
				}
				missing = append(missing, k)
			}
			a.mu.Unlock()
			if len(missing) == 0 {
				return result, earliestExp, nil
			}
		} else {
			missing = keys
		}
		tokenRaw, err := readLocalFile(a.credentialsDir, cfg.Token, cfg.TokenKey, maxTokenBytes)
		if err != nil {
			return nil, time.Time{}, err
		}
		token := strings.TrimSpace(string(tokenRaw))
		clear(tokenRaw)
		if token == "" {
			return nil, time.Time{}, ErrSourceDenied
		}
		resolved, err := a.doppler.Resolve(ctx, cfg.Project, cfg.Config, token, missing)
		if err != nil {
			return nil, time.Time{}, err
		}
		for _, k := range missing {
			val, ok := resolved[k]
			if !ok {
				return nil, time.Time{}, ErrSourceMissing
			}
			result[k] = val
		}
		exp := now.Add(defaultRefreshInterval)
		if cfg.MaxAge > 0 {
			fetchedExp := now.Add(cfg.MaxAge)
			if earliestExp.IsZero() || fetchedExp.Before(earliestExp) {
				earliestExp = fetchedExp
			}
			exp = earliestExp
			a.mu.Lock()
			snap := a.snapshots[cacheKey]
			if snap == nil {
				snap = &cachedSnapshot{entries: make(map[string]cachedEntry, len(resolved))}
				a.snapshots[cacheKey] = snap
			}
			for _, k := range missing {
				snap.entries[k] = cachedEntry{value: resolved[k], fetchedAt: now}
			}
			a.mu.Unlock()
		}
		return result, exp, nil

	default:
		return nil, time.Time{}, ErrInvalidProjection
	}
}

func collectBindingKeys(b policy.Binding) []string {
	seen := make(map[string]bool, len(b.Env)+len(b.Files))
	out := make([]string, 0, len(b.Env)+len(b.Files))
	for _, k := range b.Env {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, k := range b.Files {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func outputDigest(env, files map[string]string) [sha256.Size]byte {
	raw, _ := json.Marshal([2]map[string]string{env, files})
	defer clear(raw)
	return sha256.Sum256(raw)
}

func readLocalFile(credentialsDir string, src policy.LocalSource, key string, maxBytes int) ([]byte, error) {
	if credentialsDir == "" || !filepath.IsAbs(credentialsDir) || !policy.ValidFileKey(key) || maxBytes <= 0 {
		return nil, ErrSourceMissing
	}
	root, err := os.OpenRoot(credentialsDir)
	if err != nil {
		return nil, ErrSourceUnavailable
	}
	defer func() { _ = root.Close() }()

	volRoot, err := root.OpenRoot(src.Volume)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSourceMissing
		}
		return nil, ErrSourceUnavailable
	}
	defer func() { _ = volRoot.Close() }()

	relDir := strings.TrimPrefix(path.Clean("/"+src.Directory), "/")
	target := key
	if relDir != "" && relDir != "." {
		target = path.Join(relDir, key)
	}
	f, err := volRoot.Open(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSourceMissing
		}
		return nil, ErrSourceUnavailable
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrSourceMissing
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, ErrSourceUnavailable
	}
	if len(data) > maxBytes {
		clear(data)
		return nil, ErrMaterialOversized
	}
	return data, nil
}
