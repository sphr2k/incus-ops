---
name: incus-ops-autopilot
description: Deliver an Incus change through verified deployment.
disable-model-invocation: true
---

# Incus Ops autopilot

Invoking this skill authorizes routine delivery of the requested change through protected merge, release and deployment acceptance. Continue without routine confirmation. Honor explicit scope and stopping points, and the approval boundaries in the applicable repository instructions.

1. Read the current repository's AGENTS.md. Own and coordinate the work as it requires, check dependencies and overlapping changes, and use an isolated branch or worktree.
2. Implement, run the prescribed checks, review the diff and resolve applicable CI and review findings. Integrate the exact checked head through the repository's protected PR process.
   For skill-only changes, use the applicable skill verification rather than triggering unrelated product builds or rollouts.
3. Follow runtime changes through the authorized release and GitOps deployment, including work across incus-ops and homelab-incus when needed. Use the repositories' current verification procedures to confirm the exact revision and release, both management roles, target health and issue-specific acceptance. A green build or source merge alone is not a green deployment.
4. Verify actual acceptance before closing the issue. For non-runtime changes, verify their applicable acceptance. Investigate and fix failed gates within the authorized scope; stop promotion on failed or unknown readback. If blocked or a separately required approval is necessary, record the evidence and next action and report it.
