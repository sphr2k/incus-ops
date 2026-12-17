package incusapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"
)

var (
	ErrUnsafeMutation = errors.New("unsafe Incus mutation parameters")
	// ErrNotDispatched proves that only preflight reads were made.
	ErrNotDispatched = errors.New("mutation stopped during Incus preflight")
)

// Writer exposes the operations used by native reconciliation. The observer
// keeps its read-only Client. Instance and volume deletion are outside this API.
type Writer struct {
	*Client
	files sync.Mutex
}

func NewWriter(client *Client) (*Writer, error) {
	if client == nil || (client.Clustered() && client.member == "") {
		return nil, ErrUnsafeMutation
	}
	return &Writer{Client: client}, nil
}

// CheckVolumeProject ensures the effective storage project is the requested
// one. Incus can otherwise route custom volumes to the default project.
func (w *Client) CheckVolumeProject(ctx context.Context) error {
	if w.Project() == api.ProjectDefaultName {
		return nil
	}
	project, err := w.GetProject(ctx)
	if err != nil {
		return err
	}
	if project == nil || project.Name != w.Project() || project.Config["features.storage.volumes"] != "true" {
		return ErrUnsafeMutation
	}
	return nil
}

func (w *Writer) CreateInstance(ctx context.Context, payload api.InstancesPost) (uuid.UUID, error) {
	if payload.Start || payload.Ephemeral || payload.Stateful || payload.Restore != "" || payload.Source.Type != "image" {
		return uuid.Nil, ErrUnsafeMutation
	}
	if w.member != "" {
		// Instance names are project-wide. A member of a Cluster checks the
		// name against every member's instances, not only its own, so a
		// conflict stops here instead of being refused after dispatch.
		all, err := listInventory[api.Instance](ctx, w.Client, "/1.0/instances", true)
		if err == nil {
			_, err = memberItems(w.Client, all, func(item api.Instance) string { return item.Location })
		}
		if err != nil {
			return uuid.Nil, errors.Join(ErrNotDispatched, err)
		}
		if w.shared && slices.ContainsFunc(all, func(item api.Instance) bool { return item.Name == payload.Name }) {
			return uuid.Nil, errors.Join(ErrNotDispatched, ErrUnsafeMutation)
		}
	}
	return operationID(w.server.WithContext(ctx).CreateInstance(payload))
}

func (w *Writer) UpdateInstance(ctx context.Context, name, etag string, payload api.InstancePut) (uuid.UUID, error) {
	if !ExactETag(etag) || payload.Stateful || payload.Restore != "" {
		return uuid.Nil, ErrUnsafeMutation
	}
	if w.member != "" {
		if err := verifyMemberUpdate(etag, func() (*api.Instance, string, error) {
			return w.GetInstance(ctx, name)
		}); err != nil {
			return uuid.Nil, err
		}
	}
	op, err := w.server.WithContext(ctx).UpdateInstance(name, payload, etag)
	if op == nil && instanceUpdateDenied(err) {
		return uuid.Nil, errors.Join(ErrUnsafeMutation, err)
	}
	return operationID(op, err)
}

// Incus reports synchronous pre-dispatch validation and admission denials on
// PUT /1.0/instances/{name} (HTTP 400/403/422) without creating an async
// operation. HTTP 412 is left intact so callers classify it as a stale ETag.
func instanceUpdateDenied(err error) bool {
	var status api.StatusError
	if !errors.As(err, &status) {
		return false
	}
	switch status.Status() {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

// ChangePower takes a freshly checked instance identity at its caller. The
// native state endpoint in Incus 7.7 does not enforce If-Match.
func (w *Writer) ChangePower(ctx context.Context, name, action string) (uuid.UUID, error) {
	if action != "start" && action != "stop" && action != "restart" {
		return uuid.Nil, ErrUnsafeMutation
	}
	if err := w.checkInstanceMember(ctx, name); err != nil {
		return uuid.Nil, err
	}
	return operationID(w.server.WithContext(ctx).UpdateInstanceState(name, api.InstanceStatePut{
		Action: action, Timeout: 30,
	}, ""))
}

// ForceStop kills an instance whose guest ignored the clean stop. The caller
// sends it only after a clean stop of the same incarnation ended without an
// effect.
func (w *Writer) ForceStop(ctx context.Context, name string) (uuid.UUID, error) {
	if err := w.checkInstanceMember(ctx, name); err != nil {
		return uuid.Nil, err
	}
	return operationID(w.server.WithContext(ctx).UpdateInstanceState(name, api.InstanceStatePut{
		Action: "stop", Force: true,
	}, ""))
}

func (w *Writer) CreateVolume(ctx context.Context, pool string, payload api.StorageVolumesPost) (uuid.UUID, error) {
	if payload.Type != "custom" || payload.Restore != "" || (payload.Source.Type != "" && payload.Source.Type != "none") {
		return uuid.Nil, ErrUnsafeMutation
	}
	if err := w.CheckVolumeProject(ctx); err != nil {
		return uuid.Nil, errors.Join(ErrNotDispatched, err)
	}
	if w.member != "" {
		if _, err := w.ListCustomVolumes(ctx, pool); err != nil {
			return uuid.Nil, errors.Join(ErrNotDispatched, err)
		}
	}
	return uuid.Nil, w.server.WithContext(ctx).CreateStoragePoolVolume(pool, payload)
}

func (w *Writer) UpdateVolume(ctx context.Context, pool, name, etag string, payload api.StorageVolumePut) (uuid.UUID, error) {
	if !ExactETag(etag) || payload.Restore != "" {
		return uuid.Nil, ErrUnsafeMutation
	}
	if err := w.CheckVolumeProject(ctx); err != nil {
		return uuid.Nil, errors.Join(ErrNotDispatched, err)
	}
	if w.member != "" {
		if err := verifyMemberUpdate(etag, func() (*api.StorageVolume, string, error) {
			return w.GetCustomVolume(ctx, pool, name)
		}); err != nil {
			return uuid.Nil, err
		}
	}
	return uuid.Nil, w.server.WithContext(ctx).UpdateStoragePoolVolume(pool, "custom", name, payload, etag)
}

// verifyMemberUpdate denies dispatch if fresh placement evidence does not
// identify the same revision the caller planned to update. The native PUT
// must still carry the original ETag to guard against a subsequent change.
func verifyMemberUpdate[T any](expected string, read func() (*T, string, error)) error {
	resource, etag, err := read()
	if err != nil {
		return errors.Join(ErrNotDispatched, err)
	}
	if resource == nil || !ExactETag(expected) || etag != expected {
		return errors.Join(ErrNotDispatched, ErrUnsafeMutation)
	}
	return nil
}

// WaitOperation polls the scoped API until a final result or cancellation.
func (w *Writer) WaitOperation(ctx context.Context, id uuid.UUID) (*api.Operation, error) {
	return waitOperation(ctx, id, w.Operation)
}

func waitOperation(ctx context.Context, id uuid.UUID, read func(context.Context, uuid.UUID) (*api.Operation, error)) (*api.Operation, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		op, err := read(ctx, id)
		if err != nil {
			return nil, err
		}
		if op == nil || op.ID != id.String() {
			return nil, errors.New("native operation identity does not match")
		}
		if op.StatusCode.IsFinal() {
			return op, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func ExactETag(etag string) bool {
	return strings.TrimSpace(etag) == etag && etag != "" && !strings.ContainsAny(etag, "*\r\n,")
}

func operationID(op incus.Operation, err error) (uuid.UUID, error) {
	if op == nil {
		if err == nil {
			err = errors.New("native response did not contain an operation")
		}
		return uuid.Nil, err
	}
	id, parseErr := uuid.Parse(op.Get().ID)
	if parseErr != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("native response contained an invalid operation identity")
	}
	return id, err
}

// EnsureGuestDirectory prepares a flat mount target on a stopped instance.
// A pre-existing file or symlink is a conflict, and no existing path is removed.
func (w *Writer) EnsureGuestDirectory(ctx context.Context, instance, target string) error {
	if !strings.HasPrefix(target, "/ops-") || strings.ContainsAny(target[1:], "/\\\x00\r\n") {
		return ErrUnsafeMutation
	}
	if err := w.checkInstanceMember(ctx, instance); err != nil {
		return err
	}
	client := w.server.WithContext(ctx)
	content, details, err := client.GetInstanceFile(instance, target)
	if content != nil {
		_ = content.Close()
	}
	if err == nil {
		if details == nil || details.Type != "directory" {
			return ErrUnsafeMutation
		}
		return nil
	}
	if !api.StatusErrorCheck(err, http.StatusNotFound) {
		return err
	}
	return client.CreateInstanceFile(instance, target, incus.InstanceFileArgs{
		Type: "directory", Mode: 0755, Content: strings.NewReader(""),
	})
}

// CheckRenameIdentityProject verifies that the pinned Incus server strips
// caller-supplied volatile.uuid during backup import for this instance type.
func (w *Writer) CheckRenameIdentityProject(ctx context.Context, instanceType string) error {
	var restriction string
	switch api.InstanceType(instanceType) {
	case api.InstanceTypeContainer:
		restriction = "restricted.containers.lowlevel"
	case api.InstanceTypeVM:
		restriction = "restricted.virtual-machines.lowlevel"
	default:
		return ErrUnsafeMutation
	}
	project, err := w.GetProject(ctx)
	if err != nil {
		return err
	}
	if project == nil || project.Name != w.Project() || !util.IsTrue(project.Config["restricted"]) ||
		project.Config[restriction] == "allow" {
		return ErrUnsafeMutation
	}
	return nil
}

// RenameStoppedInstance requires the caller's single-writer guarantee. Incus
// does not take a conditional ETag on the rename endpoint. The last reads
// narrow the check-to-dispatch window and cannot fence external replacement.
func (w *Writer) RenameStoppedInstance(ctx context.Context, from, to, etag, incarnation string) (uuid.UUID, error) {
	if from == "" || from == to || to == "" || incarnation == "" || !ExactETag(etag) {
		return uuid.Nil, ErrUnsafeMutation
	}
	if _, _, err := w.GetInstance(ctx, to); !api.StatusErrorCheck(err, http.StatusNotFound) {
		return uuid.Nil, errors.Join(ErrNotDispatched, ErrUnsafeMutation, err)
	}
	live, tag, err := w.GetInstance(ctx, from)
	if err != nil || live == nil || live.Name != from || tag != etag ||
		live.Config["volatile.uuid"] != incarnation || live.StatusCode != api.Stopped || live.Ephemeral || live.Stateful {
		return uuid.Nil, errors.Join(ErrNotDispatched, ErrUnsafeMutation, err)
	}
	return operationID(w.server.WithContext(ctx).RenameInstance(from, api.InstancePost{Name: to}))
}
