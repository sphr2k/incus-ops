# incus-ops agent workflow

This repository owns the public incus-ops implementation, resource/API contracts, architecture, examples and backlog. Real deployment manifests and credentials belong in a separate private configuration repository. GitHub Issues are the **only actionable task/acceptance tracker**; PRs, tests and runtime observations supply evidence, not a second task list.

## Delivery workflow

Deliver work through GitHub Issues and protected pull requests under [ADR-023](docs/adr/023-agent-autopilot.md). Honor explicit scope and merge restrictions.

Own the [GitHub issue](docs/agents/issue-tracker.md) before editing. Check its dependencies and open PRs, and coordinate overlapping work in the issue.

Coordinate concurrent agents working on this repository through T3 thread messages. GitHub Issues remain the actionable task and acceptance tracker.

### Shared dev builds

Use the workstation-local `~/scripts/dev-queue` with project `incus-ops` to coordinate combined builds across the product and deployment worktrees.

- Register each test-ready product revision with `~/scripts/dev-queue add incus-ops --repo incus-ops --ref HEAD --owner <thread-id> --issue <number>`. Use your full T3 thread ID as the owner so the Build Coordinator can notify your thread. Run it from the topic worktree so the queue can retain the exact commit before it is pushed. Register a new revision after a fix. Remove your request once you no longer need it in subsequent builds.
- When you need a dev build, run `~/scripts/dev-queue claim incus-ops --owner <thread-id>`. The agent who wins the claim is the Build Coordinator for that digest. If another agent holds the claim, use `status` or `wait incus-ops <build-id> --timeout 60`. Check the captured revisions before relying on its result. Requests added during a build are eligible for the next claim.
- As Build Coordinator, build the prepared product checkout at the recorded revision using the Run Cloud dev loop below. Use `progress` to record the sandbox or job handle. Use `finish incus-ops <build-id> --owner <thread-id> --result <file>` with the verified `sourceRevision`, `version` and digest-qualified `image`. Record a failed build with `fail` after confirming the runner has stopped. A polling timeout is still an active claim.
- The Build Coordinator also owns the rollout of that exact dev digest. Open and merge the protected GitOps pin PR, record the queue build ID and your thread ID in the PR, and verify the live handoff, roles and affected workloads. Record the evidence in the owning issues.
- The Build Coordinator sends one T3 thread message after live verification to each distinct owner in the captured build requests with the build ID, digest, GitOps PR and live result. If the build or rollout is blocked, notify the affected owners with the concrete blocker. Protected integration and signed promotion follow the normal delivery workflow.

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
- Build and test Go on [Run Cloud Linux sandboxes](https://docs.run.cloud/sandboxes/run-sandbox) during the dev loop. Use **4 vCPU, 8 GiB RAM and `-p=1` per `go build`**. Use the Run Cloud API and load `RUN_CLOUD_API_KEY` locally with `keyring get runcloud api`. Put `GOTMPDIR` on the sandbox disk and reuse the Go caches from a snapshot for follow-up builds. See [#562](https://github.com/sphr2k/incus-ops/issues/562) for the benchmark and cache layout. Build the unsigned dev image and CLI outside CI from the unmerged topic commit and test runtime changes on the target. For development problems, use the simplest local solution. Keep workflows, shared CI repositories and repository settings out of development fixes. Ask the maintainer before adding process.
- IncusOS remains immutable; use supported API operations, no host hooks, SSH hacks, host packages or privileged bypass.
- No deployment of this project is live: everything may break. Rollouts use CI and GitOps. Do not ask for approval and do not add approval gates or manual operator steps; migrations, cutovers and rebuilds run automatically. Say in the issue what a change breaks or loses.
- Preserve the three-role architecture, native API semantics and single-writer ownership. Verify capability gates against the pinned server. Do not claim source inspection as runtime validation.
- Never commit actual credentials, deployment-specific endpoints, personal data or private configuration. Use synthetic fixtures; redact evidence and logs. Review public diffs for disclosure before push.
- Cloudflare work: prefer the official cf CLI; if unsupported, document the specific limitation and use a reviewed supported path. No unapproved resource or routing changes.
- Documentation-only commits include [skip ci]; code, manifests and CI changes do not. `docs/architecture/MANIFESTS.md` is a build input: a commit touching it never carries [skip ci], also not in the body.
- Work to verifiable acceptance or a concrete blocker; never claim unrun checks.
