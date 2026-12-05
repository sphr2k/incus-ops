# incus-ops agent workflow

This repository owns the public incus-ops implementation, resource/API contracts, architecture, examples and backlog. Real deployment manifests and credentials belong in a separate private configuration repository. GitHub Issues are the **only actionable task/acceptance tracker**; PRs, tests and runtime observations supply evidence, not a second task list.

## Route and complete work

1. Search and read the owning [GitHub issue](docs/agents/issue-tracker.md), dependencies and relevant source. Create an issue only if no suitable one exists. An Epic is optional; use native subissues for independently deliverable outcomes.
2. Before editing consult [architecture/ADR policy](docs/agents/architecture.md), accepted decisions and authoritative upstream source. Never invent a required OpenSpec Change or another tasks.md ledger.
3. Implement in the code-owning repo. Keep deterministic tests, actual PR/CI feedback and scoped verification. Prepare a PR without merging unless merge permission is explicit. If available, use repository-installed Codex full-stop/full-send workflows respectively; no compulsory extra-model review or arbitrary subagent loops.
4. Before completion compare the final diff and observed behavior to issue acceptance and architecture/ADR implications. Update meaningful contracts in the same change; do not duplicate mechanically discoverable configuration in prose.
5. Close only on verified acceptance. A merged PR is not proof of rollout; record remaining external gates.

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

- Run Go builds and tests remotely. For ad hoc checks, reuse the Fly Sprite `homelab-ops` via `sprite exec -s homelab-ops -- <command>` and keep its Go build and module caches between runs. Local execution is prohibited, including via Docker or OrbStack.
- IncusOS remains immutable; use supported API operations, no host hooks, SSH hacks, host packages or privileged bypass.
- Preserve persistent data. Obtain explicit approval before destructive or production-impacting operations, including rebuild/restore, pruning, credential or networking cutover. No skill or merge permission overrides this.
- Preserve the three-role architecture, native API semantics and single-writer ownership. Verify capability gates against the pinned server. Do not claim source inspection as runtime validation.
- Never commit actual credentials, deployment-specific endpoints, personal data or private configuration. Use synthetic fixtures; redact evidence and logs. Review public diffs for disclosure before push.
- Cloudflare work: prefer the official cf CLI; if unsupported, document the specific limitation and use a reviewed supported path. No unapproved resource or routing changes.
- Documentation-only commits include [skip ci]; code, manifests and CI changes do not.
- Work to verifiable acceptance or a concrete blocker; never claim unrun checks.
