# ADR-022 — Unified automatic SemVer releases

**Status:** Accepted design; implementation pending.

## Context

The existing protected-main workflow verifies CLI and management OCI artifacts, but consumes run-derived CLI prerelease versions and a moving management tag rather than product releases. HPC demonstrates automatic version allocation but its component-specific versions and custom substring-based bump logic are not the desired model. With the executable split in ADR-002 / #160, one coherent product version becomes particularly important.

## Decision

| Concern | Policy |
| --- | --- |
| Product version | One SemVer for CLI, runtime and init; initial release v0.1.0 |
| Allocation | CI calculates from merged Conventional Commits and previous product release; use a maintained pinned versioning tool, preferably GitHub Tag Action in calculation mode |
| Before 1.0 | Fix/perf/dependency fix -> patch; feature or breaking change -> minor; explicit approval for 1.0 |
| After 1.0 | Conventional SemVer major/minor/patch |
| Non-release changes | Docs/tests and CI-only changes that do not alter shipped artifacts; release-relevant build inputs must be classified |
| Version identity | Immutable protected Git tag, exact source commit, matching executable versions and OCI metadata |
| Distribution | One GitHub Release for discovery, signed CLI and management OCI indices, and one signed OCI release record binding their digests; keep the GitHub JSON copy until consumers have been verified |
| Release channels | SemVer only; no candidate versions, moving main-amd64 or latest |
| Staging | Prefer digest-only/local staging; temporary tags only when technically required for verification, never consumed, bounded cleanup |
| Deployment | The verified promotion workflow is the sole writer of paired CLI and management runtime version-and-digest pin PRs. Renovate manages other dependencies. |
| Manifest API | Independent of product SemVer |

Build and verify once for each allocated release. Retain the existing supply-chain verification, attestations, SBOM, signatures and immutable digest readback. Reuse shared CI rather than duplicating release machinery in incus-ops. The complete release is visible to consumers only after both artifact families pass verification; draft/recovery and completion gating are required because GitHub and GHCR do not provide a cross-system transaction. Serialized allocation and idempotent retry must not move tags, overwrite published assets, or notify deployment consumers of incomplete releases.

## Alternatives

- HPC-style independent component versions: unnecessary version skew for one product.
- Custom version calculation: avoid maintaining an incomplete Conventional Commits parser.
- Release Please with a recurring release PR: useful for deliberately batched releases, but extra ceremony for continuous delivery.
- Keep candidate and development channels: additional consumption paths without a demonstrated requirement.

## Consequences

The release pipeline owns product version allocation, not individual developers or deployment repositories. Commit classification and explicit compatibility/migration notes matter. A protected tag must bind to the exact built source; orchestration must account for GitHub token-trigger restrictions and partial publication. Historical pinned artifacts remain available. No production cutover is implied by implementing release support.

Supersedes the consumption approach of #124 / PR #129 after migration; complements ADR-002 and #160. Implementation and acceptance: [#162](https://github.com/sphr2k/incus-ops/issues/162). Shared CI dependencies and detailed test gates are tracked there.
