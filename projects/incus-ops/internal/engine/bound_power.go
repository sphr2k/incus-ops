package engine

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

type boundDaemonSample struct {
	revision    journal.Revision
	member      string
	resource    uuid.UUID
	incarnation uuid.UUID
	pid         int
	at          time.Time
	lastUsed    time.Time
}

// A conservative observation window covers an ordinary inventory resync. A
// daemon that changed while the controller was disconnected for longer may
// leave an Unmanaged instance stopped.
const boundDaemonSampleMaxAge = 10 * time.Minute

func (previous boundDaemonSample) replacedBy(next boundDaemonSample) bool {
	return previous.pid > 0 && next.pid > 0 && previous.pid != next.pid &&
		next.at.After(previous.at) && next.at.Sub(previous.at) <= boundDaemonSampleMaxAge &&
		previous.revision == next.revision && previous.member == next.member &&
		previous.resource == next.resource && previous.incarnation == next.incarnation &&
		previous.lastUsed.Equal(next.lastUsed)
}

// boundDaemonStart observes daemon replacement only for an opted-in bound
// Unmanaged workload. Incus lifecycle stop/shutdown events do not prove an
// unexpected exit for OCI containers, so stopped state never arms autoRestart.
func (q *workQueue) boundDaemonStart(ctx context.Context, native *incusapi.Writer, n node, rev journal.Revision, resource uuid.UUID) func(*api.Instance) bool {
	autoStart, _ := n.instance.Spec.StartPolicy()
	if n.instance.APIVersion != manifest.LifecycleVersion || n.instance.Spec.PowerState != "Unmanaged" || !autoStart || native == nil {
		q.boundDaemonSamples.Delete(n.key)
		return nil
	}
	pid := native.DaemonPID(ctx)
	if pid == 0 {
		return nil
	}
	live, tag, err := native.GetInstance(ctx, n.key.Name)
	if err != nil || live == nil || !incusapi.ExactETag(tag) {
		return nil
	}
	incarnation, err := uuid.Parse(live.Config["volatile.uuid"])
	marker, markerErr := journal.ReadMarker(live.Config)
	if err != nil || incarnation == uuid.Nil || markerErr != nil || marker.Resource != resource {
		q.boundDaemonSamples.Delete(n.key)
		return nil
	}
	current := boundDaemonSample{
		revision: rev, member: n.memberID(), resource: resource, incarnation: incarnation, pid: pid, at: time.Now(), lastUsed: live.LastUsedAt,
	}
	prior, ok := q.boundDaemonSamples.Swap(n.key, current)
	if !ok || !prior.(boundDaemonSample).replacedBy(current) || live.StatusCode != api.Stopped {
		return nil
	}
	return func(check *api.Instance) bool {
		id, err := uuid.Parse(check.Config["volatile.uuid"])
		return err == nil && id == incarnation && check.StatusCode == api.Stopped &&
			check.LastUsedAt.Equal(current.lastUsed) && time.Since(current.at) <= boundDaemonSampleMaxAge
	}
}
