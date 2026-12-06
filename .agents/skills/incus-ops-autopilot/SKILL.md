---
name: incus-ops-autopilot
description: Deliver an incus-ops issue through verified merge, immutable release and GitOps rollout when Full-send is authorized by the user or AGENTS.md.
---

# Incus Ops delivery

Follow [AGENTS.md](../../../AGENTS.md) for merge authority, runtime safeguards and activation. Explicit analysis, specification, full-stop and no-merge requests take precedence. Use the installed Full-send skill if available. The steps below also work without it.

1. **Own the issue.** Read its acceptance and blockers, then check open PRs and active ownership. Claim the work visibly, use an isolated worktree and link the PR to the issue. Coordinate shared interfaces and integration order before independently editing overlapping files.
2. **Verify the change.** Use the repository checks on the final diff. Run ad hoc Go checks on the prescribed Sprite. Re-read the relevant architecture and verify production-impacting behavior only through the authorized path. Keep private operational evidence in the deployment repository.
3. **Merge the checked head.** Fetch the latest base. Verify the current required checks, reviews and mergeability. Update and revalidate a stale branch. Use a conventional squash title and exact PR-head match. Follow the protected source branch and the approved private deployment fallback in [ADR-023](../../../docs/adr/023-agent-autopilot.md).
4. **Follow publication and convergence.** Track protected CI and GitOps through the immutable release record and deployment status. The release commit must contain the issue's source change. Verify the exact desired revision, both platform digests, fresh broker ACK, completed handoff and issue-specific smoke checks. Docs and other non-runtime work complete with their own checks. On a failed or unknown rollout, stop advancing promotion and use reviewed, non-destructive recovery or fix-forward within the authorized scope.
5. **Record acceptance.** Link the final PR head, merge commit and applicable release, deployment and observed evidence to the issue. Close only after proving its acceptance. If work stops before a gate, leave the issue open with the failing gate and the next concrete action. Keep the GitHub issue as the only task tracker.

Obtain explicit approval for destructive production operations, irreversible data changes, credential or trust changes, networking cutovers and incompatible rollback.
