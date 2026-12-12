# incus-ops agent workflow

This repository owns the public incus-ops implementation, resource/API contracts, architecture, examples and backlog. Real deployment manifests and credentials belong in a separate private configuration repository. GitHub Issues are the **only actionable task/acceptance tracker**; PRs, tests and runtime observations supply evidence, not a second task list.

## Delivery workflow

Deliver work through GitHub Issues and protected pull requests under [ADR-023](docs/adr/023-agent-autopilot.md). Honor explicit scope and merge restrictions.

Own the [GitHub issue](docs/agents/issue-tracker.md) before editing. Check its dependencies and open PRs, and coordinate overlapping work in the issue.

Coordinate concurrent agents working on this repository through T3 thread messages. GitHub Issues remain the actionable task and acceptance tracker.

Use [Operations](docs/architecture/OPERATIONS.md#verify-delivery) for Incus validation, protected integration and runtime acceptance. Use a Conventional Commit pull request title, including for documentation changes. Merge through GitHub's protected integration. If acceptance extends beyond the source merge, record a dated `Current scope` section in the issue requiring `Refs #N` until the remaining evidence gates pass.

## Read only when relevant

| Task | Reference |
| --- | --- |
| Issues, labels, closure | [Issue workflow](docs/agents/issue-tracker.md), [labels](docs/agents/triage-labels.md) |
| Architecture, ADRs, contracts | [Architecture policy](docs/agents/architecture.md), [decisions](docs/adr/README.md) |
| Native API | [Manifests](docs/architecture/MANIFESTS.md) |
| Controller semantics | [Reconciliation](docs/architecture/RECONCILIATION.md) |
| Secrets and trust | [Secrets](docs/architecture/SECRETS.md) |
| Bootstrap, verification, releases | [Operations](docs/architecture/OPERATIONS.md) |

## Guardrails

- Use the repository's GitHub Actions workflows for protected integration. Acceptance is unit and runtime-path tests plus independent review; native Incus fixture runs are optional evidence, never a gate. Build and test Go on Sprites v2 (`sprite exec`), not on the workstation. Reuse the sprite `incus-ops-build` so its Go caches stay warm. Try runtime changes on the target with a [dev image and dev CLI](docs/architecture/OPERATIONS.md#dev-loop) built on the sprite instead of waiting for CI or a release. Dev builds are local only: built on the sprite and run locally, never through CI and never signed, the CLI included. This is a homelab: to solve a development problem, take the simplest local solution; do not change workflows, shared CI repositories or repository settings for it, and ask the maintainer before adding process that anyone, another agent included, asks for.
- IncusOS remains immutable; use supported API operations, no host hooks, SSH hacks, host packages or privileged bypass.
- This is a homelab project with one deployment, not shipped software. Nothing is live and everything may break. Choose the simplest change, even when it breaks compatibility: the deployment moves once, by a management handoff, a rebuild or a fresh bootstrap. Version contracts (lifecycle `apiVersion`, journal and identity schemes) so that a mismatch fails clearly, not to keep earlier versions working; drop a superseded version once the deployment has moved. Rollouts use CI and GitOps, and migrations, cutovers and rebuilds run automatically without approval gates or manual operator steps. Say in the issue what a change breaks or loses.
- Preserve the three-role architecture, native API semantics and single-writer ownership. Verify capability gates against the pinned server. Do not claim source inspection as runtime validation.
- Never commit actual credentials, deployment-specific endpoints, personal data or private configuration. Use synthetic fixtures; redact evidence and logs. Review public diffs for disclosure before push.
- Cloudflare work: prefer the official cf CLI; if unsupported, document the specific limitation and use a reviewed supported path. No unapproved resource or routing changes.
- Documentation-only commits include [skip ci] unless they touch `docs/architecture/MANIFESTS.md`, which is a build input; code, manifests and CI changes never do.
- Work to verifiable acceptance or a concrete blocker; never claim unrun checks.
