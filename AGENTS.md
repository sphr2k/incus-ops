# incus-ops agent workflow

This repository owns the public incus-ops implementation, resource/API contracts, architecture, examples and backlog. Real deployment manifests and credentials belong in a separate private configuration repository. GitHub Issues are the **only actionable task/acceptance tracker**; PRs, tests and runtime observations supply evidence, not a second task list.

Implementation requests for actionable issues default to the [full-send workflow](.agents/skills/incus-ops-autopilot/SKILL.md) under [ADR-023](docs/adr/023-agent-autopilot.md). Explicit analysis, specification-only, full-stop and no-merge requests override this default. The guardrails below apply to every workflow.

## Route and complete work

1. Search and read the owning [GitHub issue](docs/agents/issue-tracker.md), dependencies and relevant source. Create an issue only if no suitable one exists. An Epic is optional; use native subissues for independently deliverable outcomes.
2. Before editing consult [architecture/ADR policy](docs/agents/architecture.md), accepted decisions and authoritative upstream source. Never invent a required OpenSpec Change or another tasks.md ledger.
3. Implement in an isolated branch or worktree. Run deterministic tests, review the final diff, and resolve PR and CI feedback. Squash-merge the exact checked head through protected `main` once the required checks pass against the current base. Refresh and revalidate after the base advances.
4. Follow runtime changes through CI publication and the authorized GitOps rollout. Verify the exact deployed revision and immutable release with fresh, read-only status and the required health and feature checks. Pause promotion after a failed or unknown readback and follow the reviewed recovery path.
5. Compare the result to issue acceptance and update affected contracts. Close only with verified evidence. Leave the issue open with the remaining gate if acceptance is blocked.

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
- Preserve persistent data. Routine compatible rollouts to authorized targets use CI and GitOps. Obtain explicit approval for data loss, irreversible migrations, destructive rebuild, restore or pruning, credential, trust or network cutovers, incompatible rollbacks, and security-policy bypasses.
- Preserve the three-role architecture, native API semantics and single-writer ownership. Verify capability gates against the pinned server. Do not claim source inspection as runtime validation.
- Never commit actual credentials, deployment-specific endpoints, personal data or private configuration. Use synthetic fixtures; redact evidence and logs. Review public diffs for disclosure before push.
- Cloudflare work: prefer the official cf CLI; if unsupported, document the specific limitation and use a reviewed supported path. No unapproved resource or routing changes.
- Documentation-only commits include [skip ci]; code, manifests and CI changes do not.
- Work to verifiable acceptance or a concrete blocker; never claim unrun checks.
