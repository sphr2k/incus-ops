# ADR-023 — Protected delivery and verified GitOps rollout

**Status:** Accepted and active.

## Context

Multiple agents implement independent issues concurrently. The repository currently separates merge authorization from implementation, and downstream deployment promotion checks the health of the existing management roles before merging a digest update. Neither a source merge nor this pre-merge gate proves that the new release is healthy. The desired default is autonomous issue delivery through verified acceptance, without a separate approval for every routine step.

## Decision

| Concern | Contract |
| --- | --- |
| Default | Full-send for implementation requests on actionable issues. Explicit analysis, specification-only, full-stop and no-merge requests override. |
| Agent | Own the issue, develop, test, review the diff, respond to feedback, merge within policy, verify acceptance and close |
| CI | Allocate SemVer, build/test/attest and publish complete immutable releases |
| Deployment automation | Sole automated promotion writer; update verified version and digest in Git; validate and serialize per target |
| Runtime | Converge accepted desired revision and complete management handoff |
| Completion | Fresh post-deployment evidence of the exact revision and release, plus issue-specific acceptance |
| Coordination | Independent branches/worktrees; shared caches only; protected integration and serialized release/promotion, not globally serialized agents |
| State | GitHub Issues remain the task ledger; CI/rollout evidence is durable and machine-readable |
| Workflow | The shared workflow skill owns the common delivery procedure and modes. AGENTS.md selects the repository default. Operations defines the Incus checks. |

### Concurrency and ownership

One isolated branch/worktree per agent/issue, with native validation in GitHub Actions. Check active PRs/claims and dependencies before work; coordinate overlapping contracts. Required checks must cover the current integration state. Use a native merge queue if supported; otherwise strict up-to-date required checks and exact-head merge guards. Never bypass server-side protection. In the owner-approved private deployment repository where GitHub protection is unavailable, the repository instructions and installed Git hooks prohibit direct commits and pushes to main. Promotion verifies the current validation head and base, matches the exact head at merge, and verifies the resulting parent and tree before advancing. These controls are procedural and local. The forge can still accept writes outside them. The public source repository requires server-side protection.

The external workflow coordinator owns claims, leases and contract reservations for registered coding sessions. The shared workflow skill invokes the coordinator for these operations. Protected integration and private GitOps promotion enforce their own delivery requirements alongside the coordinator gates. Pause if a required gate blocks or the rules cannot be satisfied together. GitHub Issues retain acceptance authority.

Release allocation/publication is serialized per product (ADR-022). Deployment promotion is serialized per target across automated sources. Compatible changes can coalesce into one release or deployment; preserve required migration order, prevent stale overwrites, retain durable progress and catch up missed events. Do not rely on an ephemeral CI queue alone for correctness.

### Read-only verification boundary

The minimum operator CLI surface is status (including strict expected revision/digest verification), get, describe and diff. Versioned JSON and exit semantics are mandatory for automated status checks. The runtime exposes a sanitized bounded status projection through a supported read-only retrieval path; no public COSI API, new database or direct production mutation by the agent. Verify freshness, accepted/applied deployment revision, release source identity, actual platform digests of both roles, policy acknowledgment, journal/handoff/operation state and required resource/feature checks. Running alone is not readiness. The immutable release record connects source commit to artifact digests.

An issue can close after a later compatible deployment if the source change is included, not reverted or disabled, and its individual acceptance is proven. Non-runtime work closes on its actual acceptance. Agents leave an open issue with durable evidence and next action if their session ends or a gate is blocked.

### Safety and activation

Routine compatible source merges, preapproved GitOps rollouts and non-destructive fix-forward are autonomous. Persistent data loss, irreversible migrations, destructive production operations outside the approved lifecycle, credential, trust or network cutovers, incompatible rollback and security-policy bypass require explicit approval. A failed or unknown rollout stops further promotion until safely resolved.

Activation required owner approval and end-to-end evidence for CLI/status (#165), unified SemVer publication (#162), protected source merge and private GitOps promotion and readback. The first compatible fix-forward proved exact deployment verification with the [immutable v0.1.1 release](https://github.com/sphr2k/incus-ops/releases/tag/v0.1.1). Executable separation (#160) was coordinated with the release work.

## Alternatives

- Manual approval at every merge and deployment: safe but unnecessary friction for routine compatible changes.
- Agents directly deploying after merge: competing writers and weak provenance.
- Global agent scheduler or lock: limits independent development without solving target-level correctness.
- Dedicated deployment per issue: unnecessary releases and rollout contention.

## Consequences

The agent remains responsible for acceptance, not for personally executing release/deployment operations. CI can continue independently of an agent session; durable evidence permits later resumption. More than one issue may be satisfied by a single verified rollout. The project needs strict merge protection, release identity, target-level promotion serialization, fresh post-deployment verification and a documented recovery path.

The operational procedure lives in [Operations](../architecture/OPERATIONS.md#verify-delivery).

Implementation and acceptance: [#166](https://github.com/sphr2k/incus-ops/issues/166), [#165](https://github.com/sphr2k/incus-ops/issues/165), [#162](https://github.com/sphr2k/incus-ops/issues/162). Actual deployment wiring and activation belong to the private deployment repository.
