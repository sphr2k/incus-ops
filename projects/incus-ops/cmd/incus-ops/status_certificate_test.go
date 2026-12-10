package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

// A Certificate whose issuance failed is not converged, in strict evaluation
// and in what an operator reads, while an issued one shows its expiry.
func TestCertificateIssuanceReachesReadback(t *testing.T) {
	expiry := time.Date(2027, 3, 4, 5, 6, 7, 0, time.UTC)
	certificate := func(condition deploymentstatus.Condition, lifecycle *deploymentstatus.CertificateLifecycle) string {
		t.Helper()
		status := convergedStatus(time.Now().Add(-time.Second))
		status.Resources = append(status.Resources, deploymentstatus.Resource{
			Kind: "Certificate", Name: "edge", Project: "example", Accepted: true,
			Reconciliation: condition, Certificate: lifecycle,
			Health: deploymentstatus.Condition{State: deploymentstatus.NotApplicable, Reason: "service_not_declared"},
		})
		raw, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "status.json")
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	overall := func(file string) deploymentstatus.Condition {
		t.Helper()
		var out, diagnostics bytes.Buffer
		if code := run([]string{"status", "--status-file", file, "-o", "json"}, &out, &diagnostics); code != 0 {
			t.Fatalf("status exit %d: %s", code, diagnostics.String())
		}
		var payload struct {
			Overall deploymentstatus.Condition `json:"overall"`
		}
		if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Overall
	}

	issued := certificate(deploymentstatus.Condition{State: deploymentstatus.Verified, Reason: "certificate_ready"},
		&deploymentstatus.CertificateLifecycle{NotAfter: expiry, ObservedAt: time.Now()})
	if got := overall(issued); got.State != deploymentstatus.Healthy {
		t.Fatalf("issued certificate: overall = %+v", got)
	}
	var out, diagnostics bytes.Buffer
	if code := run([]string{"describe", "certificate", "edge", "--status-file", issued}, &out, &diagnostics); code != 0 ||
		!strings.Contains(out.String(), "2027-03-04T05:06:07Z") || !strings.Contains(out.String(), "certificate_ready") {
		t.Fatalf("describe exit %d lacks the issuance evidence:\n%s%s", code, out.String(), diagnostics.String())
	}

	failed := certificate(deploymentstatus.Condition{State: deploymentstatus.Unhealthy, Reason: "certificate_issuance_failed"}, nil)
	if got := overall(failed); got.State == deploymentstatus.Healthy || got.Reason != "resource_not_converged" {
		t.Fatalf("failed issuance: overall = %+v", got)
	}
}
