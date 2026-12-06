package engine

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
)

type orphanInventory interface {
	GetInstance(context.Context, string) (*api.Instance, string, error)
	Operation(context.Context, uuid.UUID) (*api.Operation, error)
	NoActiveProjectOperations(context.Context) bool
}

type orphanEvidence struct {
	ctx         context.Context
	native      orphanInventory
	project     string
	source      sourceSpec
	listChecked bool
	listIdle    bool
}

// absent proves an old, undesired Instance cannot take part in the current
// deployment. The journal and all original recovery intents are preserved.
func (e *orphanEvidence) absent(entry journal.Entry) bool {
	if !e.source.Fresh || entry.Key.Kind != manifest.InstanceKind || entry.Key.Project != e.project ||
		!entry.Key.IsNativeResource() || e.source.graph == nil || e.activeInstance(entry.Key) {
		return false
	}
	if entry.Pending != nil {
		if !e.inactive(entry.Pending) {
			return false
		}
	} else if entry.Applied == nil || !e.previous(entry.Applied.Revision) {
		return false
	}

	// A successful inventory can still be authorization-filtered. Require
	// Incus's direct 404 for this scoped instance after checking any intent.
	instance, _, err := e.native.GetInstance(e.ctx, entry.Key.Name)
	return instance == nil && api.StatusErrorCheck(err, http.StatusNotFound)
}

func (e *orphanEvidence) previous(rev journal.Revision) bool {
	return rev.Generation > 0 && rev.Generation < e.source.Revision.Generation && rev.Commit != e.source.Revision.Commit
}

func (e *orphanEvidence) inactive(intent *journal.Intent) bool {
	if !e.previous(intent.Revision) || (intent.Phase != journal.Uncertain && intent.Phase != journal.Submitted) {
		return false
	}
	if intent.Operation == uuid.Nil {
		if !e.listChecked {
			e.listChecked = true
			e.listIdle = e.native.NoActiveProjectOperations(e.ctx)
		}
		return e.listIdle
	}
	op, err := e.native.Operation(e.ctx, intent.Operation)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return op == nil
	}
	return err == nil && op != nil && op.ID == intent.Operation.String() && incusapi.TerminalOperationStatus(op.StatusCode)
}

func (e *orphanEvidence) activeInstance(key manifest.Identity) bool {
	g := e.source.graph
	if _, exists := g.nodes[nativeID(key)]; exists || g.managementRole(key) || manifest.ManagementName(key.Name) {
		return true
	}
	for _, node := range g.nodes {
		for _, dependency := range node.requires {
			if dependency.Kind == observer.InstanceType && dependency.Project == key.Project && dependency.Name == key.Name {
				return true
			}
		}
	}
	return false
}
