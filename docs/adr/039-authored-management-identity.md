# ADR-039 — Management identity binds authored input

**Status:** Accepted. Implemented in [#453](https://github.com/sphr2k/incus-ops/issues/453); validation of identity changes in [#426](https://github.com/sphr2k/incus-ops/issues/426). Refines the management handoff in [Operations](../architecture/OPERATIONS.md#3-releases-und-management-updates) and [ADR-030](030-modular-control-plane.md).

## Context

The management identity binds the configuration of the broker and reconciler roles. Bootstrap writes it to both roles, the reconciler compares each Git revision against it, and a handoff plan names the identity of the target (`To`). The handoff helper runs the target release and recomputes `To` from the staged snapshot before it fences the old roles.

Up to v0.30, the identity hashed the decoded management configuration after the release had applied its defaults. v0.29.0 derived a new `boot.autorestart` default for the roles (ADR-037). The v0.28 reconciler staged the upgrade with an identity without that key; the v0.29.0 helper computed a different identity for the same snapshot and crash-looped. The plan stayed `staged`, the reconciler reported `management_upgrade_blocked` and refused every newer revision, including the fix release. [#449](https://github.com/sphr2k/incus-ops/pull/449) removed the derived keys from the identity. The next derived default would break the handoff the same way.

## Decision

**Identity scheme 2 hashes authored input.** The identity covers the specs of the `IncusOps` resource, both role `Instance`s, their networks and the secret providers they read, exactly as the operator wrote them (KYAML-normalized JSON, before any default), plus the target OCI image of each role. Metadata other than name and project is excluded. Like scheme 1, it excludes the workload attachments `statusConsumerRef`, `scrapeDiscoveryConsumerRefs` and `prune`. A release that changes a default therefore cannot change the identity. A change to the authored management resources or to the release digest does.

**Snapshots carry the authored input.** Decoding Git records it, and the journal snapshot and the plan snapshot store it next to the typed resources (`managementInput`). A later release reproduces scheme 2 by hashing those bytes, not by decoding again with its own defaults.

**A release accepts its scheme and the one before it.** The plan records the scheme of `To` in `IdentityScheme`; plans written by releases before scheme 2 omit it and use scheme 1. The reconciler accepts a revision whose identity matches the active identity under either scheme, so an installation keeps its scheme-1 identity until the next management handoff, which stages scheme 2. Scheme 1 stays unchanged and is pinned by a golden test. `ManagementTransition` still compares the decoded configuration, because both of its sets come from the same release.

**A mismatch before fencing aborts the plan.** While a plan is `staged`, nothing has changed on the roles. If the helper cannot decode the snapshot or reproduce `To`, it marks the plan `aborted` with the concrete reason and stays idle instead of crash-looping. The old reconciler removes the idle helper and admits Git revisions again. It does not stage the same aborted plan again; it names the reason in `management_upgrade_blocked`.

**A newer revision supersedes a plan that has not fenced.** While a plan is `staged`, the old reconciler keeps polling Git at its normal interval. A newer revision marks the plan `aborted` (`superseded by revision …`), removes the helper and is then admitted normally: it activates if it keeps the active identity, or stages its own plan. Only `fenced` and later phases are binding. The helper and the reconciler serialize the `staged` → `fenced` transition and the supersede through a short lease on the handoff volume, so a helper never fences a superseded plan.

**Validation blocks unapproved identity changes.** A revision that changes the identity makes the running reconciler hand both roles over, or blocks it if the handoff cannot execute the change. `incus-ops validate --management-base <dir> <dir>` compares the candidate with the revision the reconciler runs and fails unless the change is approved. A digest change of the shared image alone is the release path and needs no approval. The approval is the annotation `incus-ops.io/approve-management-change` on `IncusOps`, whose value is the identity being replaced. It is excluded from the identity and applies only to the revision that adds it: an approval the base already carried, or one in a revision that does not change the identity, fails validation, so nothing can be approved in advance. Afterwards the annotation is stale and validation warns. A change the handoff cannot execute fails even when approved. An invalid base is not compared, with a warning, so that the revision repairing it is not blocked.

This is a deliberate exception to the general rule against approval gates: the issue owner decided to block identity changes unless the revision opts in (#426), because an unreviewed identity change moves both management roles at once.

Validation needs the active identity without access to the target. A GitOps repository compares each pull request with its base revision: the protected branch is what the reconciler runs or is about to run, and protected integration requires the base in the head's history. Validation compares identities of the current scheme on both sides. On an installation that still runs a scheme-1 identity, an authored edit that leaves the decoded configuration unchanged is admitted without a handoff, but validation rejects it as not executable; this false rejection ends with the first scheme-2 handoff. A validator newer than the running reconciler may accept settings changes that the older reconciler cannot hand over; promote the release before such a change. Comparing with the live identity would need Incus access in CI and would not see the change a merged but not yet applied revision makes.

**CI stages with the previous release.** The PR check checks out the newest stable release tag, stages fixtures through that release's own staging code and executes the plans with the current build. It also requires that the current build sees no management change in the unchanged revision. Any divergence fails the build before release.

## Consequences

- The first handoff after this release changes the identity of both roles to scheme 2. No manifest change is needed.
- An authored edit that does not change the decoded configuration, for example spelling out a default, now changes the identity. On its own, validation rejects it because no handoff can execute it; together with a digest upgrade it passes as part of that upgrade.
- Releases before this one cannot read snapshots with `managementInput` or plans with `IdentityScheme` or `aborted`. A downgrade across this release uses the [manual recovery path](../runbooks/management-recovery.md#roll-back-a-management-binary).
- The abort and supersede rules help only when the staging release already has them. The v0.30 → v0.31 handoff depends on scheme-1 compatibility, which the cross-release check proves against v0.30.

## Alternatives

- **Keep removing derived keys from the decoded identity (#449).** Each new default needs a new exception, and nothing detects a missed one.
- **Hash the raw Git files.** Formatting, comments and template output would change the identity.
- **Approve with a boolean field.** It would stay approved for every later change until someone removes it.
- **Clear a stuck plan by hand.** Recovery needs host access and an operator; the system cannot repair itself with a fix release.
