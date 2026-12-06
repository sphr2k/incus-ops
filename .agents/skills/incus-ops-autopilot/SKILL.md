---
name: incus-ops-autopilot
description: Apply incus-ops build, protected integration and GitOps verification rules when delivering a claimed GitHub issue.
---

# Incus Ops delivery

Use this skill alongside the central workflow skill required by [AGENTS.md](../../../AGENTS.md). Follow [ADR-023](../../../docs/adr/023-agent-autopilot.md) for Full-send authority and the protected delivery path.

1. **Validate on the Sprite.** Use the prescribed remote Go environment and follow the IncusOS and single-writer invariants in AGENTS.md. Reserve affected domains from the [project policy](../../../.workflow/policy.json).
2. **Integrate through protected main.** Verify the current required checks against the exact PR head and current base. Match the exact checked head at squash merge. Require both the coordinator's authorized next action and the existing protected integration check.
3. **Verify runtime changes.** Follow CI publication through the immutable SemVer release and the authorized GitOps rollout. Verify source inclusion, the exact desired revision, both platform digests, a fresh broker ACK, completed handoff and issue-specific live checks. Use XPS readback when the issue targets XPS. Keep private operational evidence in the deployment repository.
4. **Stop promotion on failed or unknown readback.** Use the reviewed recovery path. Obtain the approvals required by AGENTS.md for destructive operations and credential, trust or network changes. Runtime issues require runtime evidence before closure.
