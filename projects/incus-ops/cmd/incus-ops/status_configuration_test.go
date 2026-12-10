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

// Readback shows, per activation scope, what the workload has applied and
// what is published beyond that, with the blocker that keeps them apart.
func TestDescribeShowsConfigurationDeliveryPerScope(t *testing.T) {
	write := func(age time.Duration) string {
		t.Helper()
		status := convergedStatus(time.Now().Add(-age))
		status.Resources = append(status.Resources, deploymentstatus.Resource{
			Kind: "Instance", Name: "app", Project: "example", Accepted: true,
			Reconciliation: deploymentstatus.Condition{State: deploymentstatus.Verified, Reason: "configuration_restart_pending"},
			Health:         deploymentstatus.Condition{State: deploymentstatus.NotApplicable, Reason: "service_not_declared"},
			Configuration: &deploymentstatus.ConfigurationDelivery{
				Restart:   deploymentstatus.ScopeDelivery{State: deploymentstatus.ScopeRestartPending, Reason: "configuration_restart_pending", AppliedGeneration: 3, PublishedGeneration: 4},
				Live:      deploymentstatus.ScopeDelivery{State: deploymentstatus.ScopeApplied, Reason: "configuration_applied", AppliedGeneration: 7, PublishedGeneration: 7},
				CheckedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			},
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
	describe := func(file string, format ...string) string {
		t.Helper()
		var out, diagnostics bytes.Buffer
		args := append([]string{"describe", "instance", "app", "--status-file", file}, format...)
		if code := run(args, &out, &diagnostics); code != 0 {
			t.Fatalf("describe exit %d: %s", code, diagnostics.String())
		}
		return out.String()
	}

	file := write(time.Second)
	human := describe(file)
	for _, want := range []string{"CONFIGURATION DELIVERY", "RestartPending configuration_restart_pending", "Applied configuration_applied", "generation 3", "generation 4", "generation 7", "2026-01-02T03:04:05Z"} {
		if !strings.Contains(human, want) {
			t.Fatalf("describe lacks %q:\n%s", want, human)
		}
	}
	var payload struct {
		Configuration *deploymentstatus.ConfigurationDelivery `json:"configuration"`
	}
	if err := json.Unmarshal([]byte(describe(file, "-o", "json")), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Configuration == nil || payload.Configuration.Restart.State != deploymentstatus.ScopeRestartPending ||
		payload.Configuration.Restart.AppliedGeneration != 3 || payload.Configuration.Restart.PublishedGeneration != 4 ||
		payload.Configuration.Live.State != deploymentstatus.ScopeApplied || payload.Configuration.Live.AppliedGeneration != 7 {
		t.Fatalf("json delivery = %+v", payload.Configuration)
	}

	// Stale evidence says nothing about the workload now.
	stale := write(deploymentstatus.MaxAge + time.Minute)
	if human := describe(stale); strings.Contains(human, "CONFIGURATION DELIVERY") || strings.Contains(human, "generation 3") {
		t.Fatalf("stale report still shows delivery evidence:\n%s", human)
	}
	payload.Configuration = nil
	if err := json.Unmarshal([]byte(describe(stale, "-o", "json")), &payload); err != nil || payload.Configuration != nil {
		t.Fatalf("stale json delivery = %+v, %v", payload.Configuration, err)
	}
}
