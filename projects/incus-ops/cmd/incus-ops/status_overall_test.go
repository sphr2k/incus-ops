package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v4"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

// convergedStatus is a report whose published evidence is complete and current.
func convergedStatus(now time.Time) deploymentstatus.Deployment {
	revision, digest := strings.Repeat("a", 40), "sha256:"+strings.Repeat("b", 64)
	verified := deploymentstatus.Condition{State: deploymentstatus.Verified, Reason: "test_verified"}
	fingerprint := strings.Repeat("d", 64)
	pending := 0
	role := func(kind, name string) deploymentstatus.Role {
		return deploymentstatus.Role{Role: kind, Name: name, State: "Running", Architecture: "x86_64", Fingerprint: fingerprint,
			PlatformDigest: "sha256:" + strings.Repeat("c", 64), ObservedAt: now, StartedAt: now.Add(-time.Hour)}
	}
	resource := func(name string) deploymentstatus.Resource {
		return deploymentstatus.Resource{Kind: "Instance", Name: name, Project: "example", Accepted: true,
			Reconciliation: verified, Health: deploymentstatus.Condition{State: deploymentstatus.NotApplicable, Reason: "service_not_declared"}}
	}
	d := deploymentstatus.Deployment{
		SchemaVersion: deploymentstatus.SchemaVersion, ServerID: uuid.New(), ControllerID: uuid.New(), Project: "example",
		PublishedAt: now, ActiveRevision: revision, AppliedRevision: revision,
		Source:      deploymentstatus.Source{Condition: verified, CandidateRevision: revision, VerifiedAt: now, ValidUntil: now.Add(time.Minute)},
		Observation: verified, Journal: verified, PendingOps: &pending, Handoff: verified,
		Release: deploymentstatus.Release{Condition: verified, ManagementIdentity: strings.Repeat("e", 64), PinnedDigest: digest,
			Version: "v0.1.0", SourceRevision: strings.Repeat("f", 40),
			Roles: []deploymentstatus.Role{role("reconciler", "reconcile"), role("broker", "broker")}},
		Broker: deploymentstatus.Broker{Condition: verified, PolicyEpoch: uuid.New(), PolicyGeneration: 1, PolicyHash: fingerprint,
			Session: uuid.New(), ObservedAt: now},
		Resources: []deploymentstatus.Resource{resource("reconcile"), resource("broker")},
	}
	d.Conditions = []deploymentstatus.Condition{d.Source.Condition, d.Observation, d.Journal, d.Handoff, d.Release.Condition, d.Broker.Condition,
		{State: deploymentstatus.Verified, Reason: "rollout_converged"}}
	return d
}

func TestStatusOverallFollowsWorstCurrentEvidence(t *testing.T) {
	unhealthy := deploymentstatus.Condition{State: deploymentstatus.Unhealthy, Reason: "resource_health_unverified"}
	for _, test := range []struct {
		name          string
		change        func(*deploymentstatus.Deployment)
		state, reason string
	}{
		{"all evidence converged", func(*deploymentstatus.Deployment) {}, "Healthy", "rollout_converged"},
		{"source verified but evaluation failed", func(d *deploymentstatus.Deployment) {
			d.Resources[0].Health = unhealthy
			d.Conditions[len(d.Conditions)-1] = unhealthy
		}, "Unhealthy", "resource_health_unverified"},
		{"failed condition published after verified ones", func(d *deploymentstatus.Deployment) {
			d.Conditions = append(d.Conditions, deploymentstatus.Condition{State: deploymentstatus.Unhealthy, Reason: "role_not_running"})
		}, "Unhealthy", "role_not_running"},
		{"evaluation missing", func(d *deploymentstatus.Deployment) {
			d.ActiveRevision, d.AppliedRevision = "", ""
			d.Conditions = d.Conditions[:len(d.Conditions)-1]
		}, "Unknown", "status_unevaluated"},
		{"no conditions at all", func(d *deploymentstatus.Deployment) {
			*d = deploymentstatus.Deployment{SchemaVersion: d.SchemaVersion, ServerID: d.ServerID, ControllerID: d.ControllerID,
				Project: d.Project, PublishedAt: d.PublishedAt}
		}, "Unknown", "status_unevaluated"},
		{"stale evidence", func(d *deploymentstatus.Deployment) {
			d.PublishedAt = d.PublishedAt.Add(-deploymentstatus.MaxAge - time.Minute)
		}, "Unknown", "status_stale"},
		{"condition state this version does not know", func(d *deploymentstatus.Deployment) {
			d.Conditions = append(d.Conditions, deploymentstatus.Condition{State: "Healthy", Reason: "claimed"})
		}, "Unknown", "status_condition_invalid"},
		{"condition without a state", func(d *deploymentstatus.Deployment) {
			d.Conditions = append(d.Conditions, deploymentstatus.Condition{})
		}, "Unknown", "status_condition_invalid"},
		{"file claims its own overall state", func(d *deploymentstatus.Deployment) {
			d.Observation = deploymentstatus.Condition{State: deploymentstatus.Unknown, Reason: "observation_incomplete"}
			d.Overall = &deploymentstatus.Condition{State: deploymentstatus.Healthy, Reason: "rollout_converged"}
		}, "Unknown", "observation_incomplete"},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := convergedStatus(time.Now().Add(-time.Second))
			test.change(&status)
			raw, err := json.Marshal(status)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "status.json")
			if err := os.WriteFile(file, raw, 0600); err != nil {
				t.Fatal(err)
			}
			for _, format := range []string{"json", "yaml"} {
				var out, diagnostics bytes.Buffer
				if got := run([]string{"status", "--status-file", file, "-o", format}, &out, &diagnostics); got != 0 {
					t.Fatalf("%s exit %d: %s", format, got, diagnostics.String())
				}
				var payload struct {
					Overall deploymentstatus.Condition `json:"overall" yaml:"overall"`
				}
				decode := json.Unmarshal
				if format == "yaml" {
					decode = yaml.Unmarshal
				}
				if err := decode(out.Bytes(), &payload); err != nil {
					t.Fatal(err)
				}
				if payload.Overall.State != test.state || payload.Overall.Reason != test.reason {
					t.Fatalf("%s overall = %+v, want %s/%s", format, payload.Overall, test.state, test.reason)
				}
			}
			var out, diagnostics bytes.Buffer
			if got := run([]string{"status", "--status-file", file}, &out, &diagnostics); got != 0 {
				t.Fatalf("human exit %d: %s", got, diagnostics.String())
			}
			header, _, _ := strings.Cut(out.String(), "SUMMARY")
			if !strings.Contains(header, test.state) || !strings.Contains(header, test.reason) {
				t.Fatalf("human header lacks %s/%s:\n%s", test.state, test.reason, header)
			}
			if test.state != "Healthy" && strings.Contains(header, "Healthy") {
				t.Fatalf("human header reports Healthy:\n%s", header)
			}
		})
	}
}
