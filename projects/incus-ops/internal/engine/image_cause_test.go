package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestImageImportCauseIsLoggedOncePerChange(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	logger := zap.New(core)
	var q workQueue
	wrong := fmt.Errorf("%w: the imported image is x86_64, declared %q", incusapi.ErrOCIImage, "aarch64")

	q.logImageCause(logger, "Instance/demo", wrong)
	q.logImageCause(logger, "Instance/demo", wrong)
	q.logImageCause(logger, "Instance/demo", errDependency)
	q.logImageCause(logger, "Instance/demo", fmt.Errorf("%w: the import ended as Failure", incusapi.ErrOCIImage))

	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("logged %d times, want once per distinct cause", len(entries))
	}
	if cause := fmt.Sprint(entries[0].ContextMap()["error"]); !strings.Contains(cause, "x86_64") || !strings.Contains(cause, "aarch64") {
		t.Fatalf("cause: %s", cause)
	}
}

func TestRefusedSubmissionCauseIsLogged(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	var q workQueue
	refused := &reconcile.SubmitError{Class: reconcile.ErrRecovery, Action: journal.Update,
		Cause: `Invalid device "ops-secret-0123456789ab": Attaching disks not backed by a pool is forbidden`}

	q.logImageCause(zap.New(core), "Instance/demo", refused)
	q.logImageCause(zap.New(core), "Instance/demo", refused)
	q.logImageCause(zap.New(core), "Instance/demo", reconcile.ErrRecovery)

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("logged %d times, want once", len(entries))
	}
	if cause := fmt.Sprint(entries[0].ContextMap()["error"]); !strings.Contains(cause, "ops-secret-0123456789ab") {
		t.Fatalf("cause: %s", cause)
	}
}

func TestStatusReasonNamesNativeRefusals(t *testing.T) {
	submit := func(class error) error { return &reconcile.SubmitError{Class: class, Action: journal.Update} }
	for want, err := range map[string]error{
		"native_change_rejected":            submit(reconcile.ErrUnsupported),
		"native_change_failed":              submit(reconcile.ErrRecovery),
		"lifecycle_change_required":         reconcile.ErrUnsupported,
		"native_effect_unconfirmed":         errors.Join(reconcile.ErrRecovery, context.DeadlineExceeded),
		"secret_mount_forbidden_by_project": reconcile.ErrSecretMountForbidden,
		// A specific reason wins over the class it is joined with.
		"image_import_unavailable": errors.Join(reconcile.ErrRecovery, incusapi.ErrOCIImage),
		"apply_blocked":            errors.New("unclassified"),
	} {
		if got := statusReason(err); got != want {
			t.Errorf("%v: reason %s, want %s", err, got, want)
		}
	}
}

func TestRefusalDetailCarriesOnlyTheNativeCause(t *testing.T) {
	refused := &reconcile.SubmitError{Class: reconcile.ErrUnsupported, Action: journal.Update,
		Cause: `Invalid device "ops-secret-0123456789ab" on container "app": Attaching disks not backed by a pool is forbidden`}
	if got := refusalDetail(errors.Join(reconcile.ErrUnsupported, refused)); got != refused.Cause {
		t.Fatalf("detail = %q, want the native cause", got)
	}
	if got := refusalDetail(reconcile.ErrRecovery); got != "" {
		t.Fatalf("detail without a native cause = %q, want empty", got)
	}
	if got := refusalDetail(fmt.Errorf("check: %w", reconcile.ErrSecretMountForbidden)); got != reconcile.ErrSecretMountForbidden.Error() {
		t.Fatalf("pre-check detail = %q, want the fixed project sentence", got)
	}
}
