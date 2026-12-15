package engine

import (
	"testing"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

// Readback separates material that will arrive on its own from material that
// will not: an outage or a refused push is pending, a denied source unhealthy.
func TestMaterialDeliveryIsReportedByWhetherItRecovers(t *testing.T) {
	for reason, want := range map[string]deploymentstatus.Condition{
		materialDelivered:   {State: deploymentstatus.Verified, Reason: materialDelivered},
		materialUnavailable: {State: deploymentstatus.Pending, Reason: materialUnavailable},
		materialPushBlocked: {State: deploymentstatus.Pending, Reason: materialPushBlocked},
		materialDenied:      {State: deploymentstatus.Unhealthy, Reason: materialDenied},
		"":                  {State: deploymentstatus.Unknown, Reason: "material_unreported"},
		"something_new":     {State: deploymentstatus.Unknown, Reason: "material_unreported"},
	} {
		if got := materialCondition(reason); got != want {
			t.Errorf("material reason %q = %+v, want %+v", reason, got, want)
		}
	}
}
