package management

import (
	"errors"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/managementplan"
)

// A handoff names a renamed role before it reads or writes anything.
func TestScheduleNamesARenamedRole(t *testing.T) {
	previous := decodeSet(t, managementYAML("overlay", ""))
	doc := managementYAML("overlay", "")
	doc = strings.Replace(doc, "  brokerRef:\n    name: secrets\n", "  brokerRef:\n    name: vault\n", 1)
	doc = strings.Replace(doc, "  name: secrets\n", "  name: vault\n", 1)
	desired := decodeSet(t, doc)
	err := Coordinator{}.Schedule(t.Context(), strings.Repeat("a", 40), strings.Repeat("b", 40), previous, desired)
	var rename *managementplan.RenameError
	if !errors.Is(err, errUpgrade) || !errors.As(err, &rename) || rename.Reason() != managementplan.ReasonRoleRemoved ||
		!strings.Contains(err.Error(), "renamed from secrets to vault") {
		t.Fatalf("the renamed broker was not named: %v", err)
	}
}
