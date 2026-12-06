# incus-ops agent workflow

This repository owns the public incus-ops implementation, resource/API contracts, architecture, examples and backlog. Real deployment manifests and credentials belong in a separate private configuration repository. GitHub Issues are the **only actionable task/acceptance tracker**; PRs, tests and runtime observations supply evidence, not a second task list.

## Delivery workflow

Implementation requests default to Full-send under [ADR-023](docs/adr/023-agent-autopilot.md). For every actionable implementation request, load the centrally maintained [workflow skill](https://github.com/sphr2k/workflow/blob/main/.agents/skills/workflow/SKILL.md) before claiming work or modifying source.

The coordinator governs selection, ownership, leases, reservations, delivery phases and evidence gates. Apply the [incus-ops-autopilot skill](.agents/skills/incus-ops-autopilot/SKILL.md) as additional project requirements. Satisfy all applicable coordinator and repository gates.

Pause implementation and record the blocker in the owning issue if the workflow skill or coordinator is unavailable, the lease becomes stale, or the rules cannot be satisfied together. Honor explicit analysis, specification-only, full-stop and no-merge requests.

## Route and complete work

1. Claim the [GitHub issue](docs/agents/issue-tracker.md) through the workflow skill before editing. The [project policy](.workflow/policy.json) defines priorities and reservation domains. Search before creating a new issue. Use native subissues for independently deliverable outcomes.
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
