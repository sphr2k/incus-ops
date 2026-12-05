package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

type coverageWatchState struct {
	state.State
	watching chan struct{}
}

func (s coverageWatchState) WatchKind(ctx context.Context, kind resource.Kind, updates chan<- state.Event, options ...state.WatchKindOption) error {
	err := s.State.WatchKind(ctx, kind, updates, options...)
	if err == nil && kind.Namespace() == observer.Namespace && kind.Type() == observer.CoverageType {
		close(s.watching)
	}
	return err
}

func TestRuntimeReportsObserverCoverage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	st := coverageWatchState{State: state.WrapCore(inmem.NewState()), watching: make(chan struct{})}
	loop, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	runtime := &Runtime{st: st, engine: loop}
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close() }()
	interrupt := context.AfterFunc(ctx, func() { _ = reader.CloseWithError(ctx.Err()) })
	defer interrupt()
	finished := make(chan error, 1)
	go func() {
		err := runtime.Run(ctx, writer)
		_ = writer.CloseWithError(err)
		finished <- err
	}()
	defer func() {
		cancel()
		_ = reader.Close()
		if err := <-finished; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-st.watching:
	case <-ctx.Done():
		t.Fatal("runtime did not subscribe to the observer's coverage")
	}

	last := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	scope := observer.Scope{Project: "fixture-project", Kind: observer.VolumeType, Pool: "fixture-pool"}
	complete := observer.CoverageSpec{Scope: scope, Connected: true, Complete: true, LastSuccess: last, Resyncs: 2}
	if err := st.Create(ctx, observer.NewCoverage(complete)); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(reader)
	report := func(expected observer.CoverageSpec) {
		t.Helper()
		var line struct {
			Kind     string
			Coverage observer.CoverageSpec
		}
		if err := decoder.Decode(&line); err != nil {
			t.Fatal(err)
		}
		if line.Kind != "coverage" || line.Coverage != expected {
			t.Fatalf("unexpected coverage status: %+v", line)
		}
	}
	report(complete)
	value, err := st.Get(ctx, scope.CoveragePointer())
	if err != nil {
		t.Fatal(err)
	}
	lost := observer.CoverageSpec{Scope: scope, Reason: "overflow", LastSuccess: last, Resyncs: 2, Failures: 1, Overflows: 1}
	*value.(*observer.Coverage).TypedSpec() = lost
	if err := st.Update(ctx, value); err != nil {
		t.Fatal(err)
	}
	report(lost)
}

func TestActionStatusEncodesRecoveryAndOmitsUnknownOperation(t *testing.T) {
	var output bytes.Buffer
	encoder := json.NewEncoder(&output)
	info := reconcile.RecoveryStatus{
		Action: journal.Update, Phase: journal.Submitting,
		Intent: uuid.New(), Revision: strings.Repeat("a", 40), Reason: "native_postcondition_mismatch",
	}
	active := strings.Repeat("b", 40)
	status := typed.NewResource[actionStatus, statusExtension](metadata(statusType, "fixture"), actionStatus{
		Revision: journal.Revision{Commit: active, Generation: 2}, Reason: "recovery_required", Recovery: info,
	})
	if err := encodeStatus(encoder, state.Event{Type: state.Updated, Resource: status}); err != nil {
		t.Fatal(err)
	}
	var record struct {
		Kind, Reason, Revision string
		Recovery               reconcile.RecoveryStatus
	}
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatal(err)
	}
	if record.Kind != "action" || record.Reason != "recovery_required" || record.Revision != active || record.Recovery != info ||
		bytes.Contains(output.Bytes(), []byte(`"Operation"`)) {
		t.Fatalf("unexpected recovery JSON: %s", output.Bytes())
	}

	output.Reset()
	status.TypedSpec().Recovery = reconcile.RecoveryStatus{}
	status.TypedSpec().Reason = ""
	status.TypedSpec().Ready = true
	if err := encodeStatus(encoder, state.Event{Type: state.Updated, Resource: status}); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(output.Bytes(), []byte(`"Recovery"`)) {
		t.Fatalf("settled action included recovery JSON: %s", output.Bytes())
	}
}
