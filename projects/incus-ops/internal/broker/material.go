package broker

import (
	"errors"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/policy"
)

var (
	errMaterialInvalid  = errors.New("invalid workload material bundle")
	errMaterialStale    = errors.New("stale workload material revision")
	errMaterialConflict = errors.New("conflicting workload material bundle")
	errMaterialExpired  = errors.New("workload material expired")
)

// residentMaterial holds pre-resolved authorized workload values in RAM only.
// It is never persisted to disk, journal, status, or logs.
type residentMaterial struct {
	incarnation  uuid.UUID
	revision     uint64
	generation   string
	issuedAt     time.Time
	freshUntil   time.Time
	env          map[string]string
	files        map[string]string
	certificates policy.CertificateGenerations
	digest       scopeDigest
}

func (b *Binding) nowTime() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

func (b *Binding) clearMaterialLocked() {
	if b.material == nil {
		return
	}
	clear(b.material.env)
	clear(b.material.files)
	b.material = nil
}

// installMaterial atomically validates and installs a complete workload
// material generation into RAM for this binding. Exact retries are idempotent;
// partial, foreign, expired, older, or conflicting bundles are rejected.
func (b *Binding) installMaterial(req *pb.PushMaterialRequest, now time.Time) error {
	if req == nil || b.lifetime.Err() != nil {
		return errMaterialInvalid
	}
	incarnation, err := uuid.Parse(req.GetIncarnation())
	if err != nil || incarnation == uuid.Nil || b.resourceID == uuid.Nil || incarnation != b.resourceID {
		return errMaterialInvalid
	}
	rev := req.GetMaterialRevision()
	gen := req.GetMaterialGeneration()
	if rev == 0 || !brokercontrol.ValidMaterialGeneration(gen) {
		return errMaterialInvalid
	}
	if req.GetIssuedAtUnixNano() <= 0 || req.GetFreshUntilUnixNano() <= req.GetIssuedAtUnixNano() {
		return errMaterialInvalid
	}
	issuedAt := time.Unix(0, req.GetIssuedAtUnixNano())
	freshUntil := time.Unix(0, req.GetFreshUntilUnixNano())
	if !freshUntil.After(now) {
		return errMaterialExpired
	}

	// Require exact destination match: no missing destinations (no partial
	// delivery) and no extra unauthorized destinations.
	reqEnv := req.GetEnv()
	reqFiles := req.GetFiles()
	if len(reqEnv) != len(b.env) || len(reqFiles) != len(b.files) {
		return errMaterialInvalid
	}
	size := 0
	env := make(map[string]string, len(b.env))
	for target := range b.env {
		val, ok := reqEnv[target]
		if !ok || !utf8.ValidString(val) || strings.ContainsRune(val, 0) {
			return errMaterialInvalid
		}
		size += len(target) + len(val)
		if size > maxResponseBytes {
			return errMaterialInvalid
		}
		env[target] = val
	}
	files := make(map[string]string, len(b.files))
	for target := range b.files {
		val, ok := reqFiles[target]
		if !ok || !utf8.ValidString(val) || strings.ContainsRune(val, 0) {
			return errMaterialInvalid
		}
		size += len(target) + len(val)
		if size > maxResponseBytes {
			return errMaterialInvalid
		}
		files[target] = val
	}
	certificates, err := brokercontrol.ParseCertificateGenerations(req.GetCertificates())
	if err != nil {
		return errMaterialInvalid
	}
	candidate := policy.Resolution{Env: env, Files: files}
	if body, err := b.encodeResolution(candidate); err != nil {
		return errMaterialInvalid
	} else {
		clear(body)
	}
	digest := b.scopeDigest(candidate)

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lifetime.Err() != nil {
		return errMaterialInvalid
	}
	if cur := b.material; cur != nil {
		switch {
		case rev < cur.revision:
			return errMaterialStale
		case rev == cur.revision:
			// Exact retries are idempotent; resending cannot alter payload or extend freshness.
			if cur.incarnation == incarnation &&
				cur.generation == gen &&
				cur.issuedAt.Equal(issuedAt) &&
				cur.freshUntil.Equal(freshUntil) &&
				cur.digest == digest && cur.certificates.Equal(certificates) {
				return nil
			}
			return errMaterialConflict
		default:
			// Higher revision must not reuse an existing generation ID with
			// altered bytes or extended freshness.
			if cur.generation == gen {
				return errMaterialConflict
			}
		}
	}
	b.clearMaterialLocked()
	b.material = &residentMaterial{
		incarnation:  incarnation,
		revision:     rev,
		generation:   gen,
		issuedAt:     issuedAt,
		freshUntil:   freshUntil,
		env:          env,
		files:        files,
		certificates: certificates,
		digest:       digest,
	}
	return nil
}

// materialReadiness returns metadata-only readiness for this binding.
func (b *Binding) materialReadiness(now time.Time) (brokercontrol.MaterialReadiness, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.material == nil {
		return brokercontrol.MaterialReadiness{}, false
	}
	return brokercontrol.MaterialReadiness{
		Incarnation:        b.material.incarnation,
		MaterialRevision:   b.material.revision,
		MaterialGeneration: b.material.generation,
		IssuedAt:           b.material.issuedAt,
		FreshUntil:         b.material.freshUntil,
		Ready:              b.lifetime.Err() == nil && now.Before(b.material.freshUntil),
		Certificates:       b.material.certificates.Clone(),
	}, true
}

// resolvePushed serves resident RAM material when present. It returns handled=true
// if this binding is backed by pushed material (so expired material fails closed
// instead of falling back to a local provider).
func (b *Binding) resolvePushed(liveOnly bool) (policy.Resolution, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.material == nil {
		return policy.Resolution{}, false, nil
	}
	if b.lifetime.Err() != nil {
		return policy.Resolution{}, true, ErrProviderUnavailable
	}
	if !b.nowTime().Before(b.material.freshUntil) {
		return policy.Resolution{}, true, ErrProviderUnavailable
	}
	if liveOnly {
		files := make(map[string]string)
		for target, val := range b.material.files {
			if b.fileActivations[target] == policy.ActivationLive {
				files[target] = val
			}
		}
		return policy.Resolution{
			Env: map[string]string{}, Files: files,
			Certificates: policy.CertificateGenerations{Live: maps.Clone(b.material.certificates.Live)},
		}, true, nil
	}
	return policy.Resolution{
		Env:          maps.Clone(b.material.env),
		Files:        maps.Clone(b.material.files),
		Certificates: b.material.certificates.Clone(),
	}, true, nil
}
