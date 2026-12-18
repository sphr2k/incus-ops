package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type bindingError struct {
	reason     string
	detail     string
	actionable bool
	nextStep   string
}

func (e *bindingError) Error() string {
	if e.detail != "" {
		return e.reason + ": " + e.detail
	}
	return e.reason
}

func (e *bindingError) Unwrap() error { return errBinding }

func statusDiagnostic(err error) (reason, detail string, actionable bool, nextStep string) {
	if err == nil {
		return "", "", false, ""
	}
	var be *bindingError
	if errors.As(err, &be) && be.reason != "" {
		return be.reason, be.detail, be.actionable, be.nextStep
	}
	reason = statusReason(err)
	actionable, nextStep = defaultNextStep(reason)
	return reason, "", actionable, nextStep
}

func defaultNextStep(reason string) (actionable bool, nextStep string) {
	switch reason {
	case "secret_binding_revoked":
		return true, "Check SecretProvider credentials and restart or re-sync the instance."
	case "adoption_approval_required":
		return true, "Approve adoption of the existing Incus resource or remove the conflicting native resource."
	case "name_conflict", "ownership_conflict":
		return true, "Remove or rename the conflicting Incus resource, or adopt it explicitly."
	case "file_mount_conflict":
		return true, "Resolve overlapping file or mount paths in the Configuration declarations."
	case "live_file_update_unsupported":
		return true, "Enable allowRestart or restart the instance to apply file changes."
	case "network_change_requires_migration":
		return true, "Manually migrate or recreate the instance for the network change."
	case "image_rebuild_snapshots_present":
		return true, "Delete existing instance snapshots before rebuilding the root image."
	case "image_import_unavailable":
		return true, "Verify the OCI/disk image reference, architecture, and registry access."
	case "project_unavailable":
		return true, "Ensure the target Incus project is provisioned (e.g. via OpenTofu)."
	case "network_unavailable":
		return true, "Ensure the referenced Incus network is provisioned (e.g. via OpenTofu)."
	case "pool_unavailable":
		return true, "Ensure the referenced Incus storage pool is provisioned (e.g. via OpenTofu)."
	case "management_storage_protected":
		return true, "Remove references to protected management storage from workload manifests."
	case "instance_exited_after_start":
		return true, "Inspect the instance console/logs in Incus to diagnose why the workload exited."
	case "apply_paused":
		return true, "Resume reconciliation when maintenance is complete."
	case "member_unavailable":
		return false, "Wait for the cluster member to reconnect, or check member health."
	case "member_rejected":
		return true, "Check cluster member enrollment and placement constraints."
	case "member_launch_unavailable", "member_broker_pending":
		return false, "Wait for the member broker and launcher to become ready."
	case "dependency_pending":
		return false, "Wait for upstream dependencies (volumes or instances) to converge."
	case "authority_unavailable":
		return false, "Wait for leader/authority lock to stabilize."
	default:
		return false, ""
	}
}

func formatMemberContext(member, msg string) string {
	if member == "" {
		return msg
	}
	return fmt.Sprintf("member %s: %s", member, msg)
}

func formatNodeConfigRefs(n node) string {
	if n.instance == nil || len(n.instance.Spec.ConfigurationRefs) == 0 {
		return ""
	}
	names := make([]string, 0, len(n.instance.Spec.ConfigurationRefs))
	for _, ref := range n.instance.Spec.ConfigurationRefs {
		if ref.Name != "" {
			names = append(names, ref.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func formatBindingContext(n node, member, msg string) string {
	var parts []string
	if cfgs := formatNodeConfigRefs(n); cfgs != "" {
		parts = append(parts, "Configuration "+cfgs)
	}
	if n.binding != nil && n.binding.Provider != "" {
		parts = append(parts, "provider "+n.binding.Provider)
	}
	if member != "" {
		parts = append(parts, "member "+member)
	}
	if len(parts) == 0 {
		return msg
	}
	return fmt.Sprintf("%s (%s)", msg, strings.Join(parts, ", "))
}

func formatPolicyBindingContext(binding policy.Binding, member, msg string) string {
	var parts []string
	if binding.Instance != "" {
		if binding.Project != "" {
			parts = append(parts, fmt.Sprintf("Instance %s/%s", binding.Project, binding.Instance))
		} else {
			parts = append(parts, "Instance "+binding.Instance)
		}
	}
	if binding.Provider != "" {
		parts = append(parts, "provider "+binding.Provider)
	}
	if member != "" {
		parts = append(parts, "member "+member)
	}
	if len(parts) == 0 {
		return msg
	}
	return fmt.Sprintf("%s (%s)", msg, strings.Join(parts, ", "))
}
