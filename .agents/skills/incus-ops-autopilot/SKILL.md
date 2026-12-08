---
name: incus-ops-autopilot
description: Deliver the requested change through verified deployment.
disable-model-invocation: true
---

# Incus Ops autopilot

Invoking this skill authorizes routine delivery of the requested change through protected merge, release and deployment acceptance. Continue without asking for routine confirmation; honor explicit scope and stopping points. Follow [AGENTS.md](../../../AGENTS.md) and [ADR-023](../../../docs/adr/023-agent-autopilot.md), including their approval boundaries.

1. Own the GitHub issue, check dependencies and overlapping work, and coordinate through Agent Mail. Implement in an isolated worktree.
2. Validate through GitHub Actions, review the diff and resolve applicable CI and review findings. Integrate the exact checked head through protected GitHub controls.
3. For runtime changes, follow the immutable release and authorized GitOps promotion through the [delivery verification procedure](../../../docs/architecture/OPERATIONS.md#verify-delivery). Verify the exact deployed revision and release, both management roles, and issue-specific acceptance on the requested target. A green build or source merge alone is not a green deployment.
4. Close the issue only after its applicable acceptance is verified. For non-runtime changes, verify their actual acceptance. If a gate fails or is unknown, investigate and fix within the authorized scope; stop promotion on failed or unknown readback. If blocked or a separately required approval is necessary, record the evidence and next action in the issue and report it.
