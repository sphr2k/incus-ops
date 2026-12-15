package engine

import (
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/sphr2k/incus-ops/internal/incusapi"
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
