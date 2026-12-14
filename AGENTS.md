# incus-ops agent workflow

This repository owns the public incus-ops implementation, resource/API contracts, architecture, examples and backlog. Real deployment manifests and credentials belong in a separate private configuration repository. GitHub Issues are the **only actionable task/acceptance tracker**; PRs, tests and runtime observations supply evidence, not a second task list.

## Delivery workflow

Deliver work through GitHub Issues and protected pull requests under [ADR-023](docs/adr/023-agent-autopilot.md). Honor explicit scope and merge restrictions.

Own the [GitHub issue](docs/agents/issue-tracker.md) before editing. Check its dependencies and open PRs, and coordinate overlapping work in the issue.

Coordinate concurrent agents working on this repository through T3 thread messages. GitHub Issues remain the actionable task and acceptance tracker.

Before starting a dev build, testing Go on Run Cloud or changing the dev image pin, follow the [shared dev loop](docs/architecture/OPERATIONS.md#dev-loop) for build and rollout claims, snapshot reuse and live acceptance. Run Go tests only with `~/scripts/dev-queue test`, never in an ad hoc sandbox or on the workstation: the queue records the exact commit, the outcome and the log.

When your change depends on another thread's Dev rollout, use the queue to find its rollout ID and run `~/scripts/dev-queue rollout-wait` for that ID. Verify the relevant live outcome before continuing. Use T3 messages to coordinate changes to the deployment.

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

- Use the repository's GitHub Actions workflows for protected integration. Acceptance requires unit and runtime-path tests plus independent review. Native Incus fixture runs are optional evidence.
- Use the simplest local solution for development problems. Keep workflows, shared CI repositories and repository settings out of development fixes. Ask the maintainer before adding process.
- IncusOS remains immutable; use supported API operations, no host hooks, SSH hacks, host packages or privileged bypass.
- No deployment of this project is live: everything may break. Rollouts use CI and GitOps. Do not ask for approval and do not add approval gates or manual operator steps; migrations, cutovers and rebuilds run automatically. Say in the issue what a change breaks or loses.
- Preserve the three-role architecture, native API semantics and single-writer ownership. Verify capability gates against the pinned server. Do not claim source inspection as runtime validation.
- Never commit actual credentials, deployment-specific endpoints, personal data or private configuration. Use synthetic fixtures; redact evidence and logs. Review public diffs for disclosure before push.
- Cloudflare work: prefer the official cf CLI; if unsupported, document the specific limitation and use a reviewed supported path. No unapproved resource or routing changes.
- Documentation-only commits include [skip ci]; code, manifests and CI changes do not. `docs/architecture/MANIFESTS.md` is a build input: a commit touching it never carries [skip ci], also not in the body.
- The reconciler is being redesigned from a minimal domain model (branch `docs/domain-model`: `GLOSSARY.md`, ADR-043, `docs/architecture/RECONCILIATION.md`). Until that model is merged, add no features, fixes or safeguards to the current reconciler, broker protocol or journal. Record a defect as a short issue with symptom and location. Changes needed to keep an existing deployment running are exempt.
- Work to verifiable acceptance or a concrete blocker; never claim unrun checks.
