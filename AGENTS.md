# incus-ops agent workflow

This repository owns the public incus-ops implementation, resource/API contracts, architecture, examples and backlog. Real deployment manifests and credentials belong in a separate private configuration repository. GitHub Issues are the **only actionable task/acceptance tracker**; PRs, tests and runtime observations supply evidence, not a second task list.

## Delivery workflow

Implementation requests default to Full-send under [ADR-023](docs/adr/023-agent-autopilot.md). Load the centrally maintained [workflow skill](https://github.com/sphr2k/workflow/blob/main/.agents/skills/workflow/SKILL.md) before claiming an implementation issue or editing source. Use its shared Full-send or Full-stop mode. Honor explicit analysis, specification-only, full-stop and no-merge requests.

Claim the [GitHub issue](docs/agents/issue-tracker.md) and reserve affected contracts through the coordinator using the [project policy](.workflow/policy.json). Pause implementation and record the blocker in the issue if the workflow skill or coordinator is unavailable, the lease becomes stale, or applicable rules conflict.

Use [Operations](docs/architecture/OPERATIONS.md#verify-delivery) for Incus validation, protected integration and runtime acceptance. Keep the issue open until its applicable evidence gates pass.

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

- Use the repository's GitHub Actions workflows for Go builds and tests, including the disposable native Incus fixtures where required. Local Go builds and tests remain prohibited.
- IncusOS remains immutable; use supported API operations, no host hooks, SSH hacks, host packages or privileged bypass.
- Preserve persistent data. Routine compatible rollouts to authorized targets use CI and GitOps. Obtain explicit approval for data loss, irreversible migrations, destructive rebuild, restore or pruning, credential, trust or network cutovers, incompatible rollbacks, and security-policy bypasses.
- Preserve the three-role architecture, native API semantics and single-writer ownership. Verify capability gates against the pinned server. Do not claim source inspection as runtime validation.
- Never commit actual credentials, deployment-specific endpoints, personal data or private configuration. Use synthetic fixtures; redact evidence and logs. Review public diffs for disclosure before push.
- Cloudflare work: prefer the official cf CLI; if unsupported, document the specific limitation and use a reviewed supported path. No unapproved resource or routing changes.
- Documentation-only commits include [skip ci]; code, manifests and CI changes do not.
- Work to verifiable acceptance or a concrete blocker; never claim unrun checks.
