# GitHub Issues — single actionable backlog

**Read when:** creating, triaging, relating or closing work. Issues/Epics own planned work and acceptance; PRs, CI and runtime checks supply evidence.

## Owner and scope
- incus-ops: public code, reusable APIs, examples, compatibility tests and generic integrations.
- Private deployment repo: actual host installation, credentials, DNS, production migration and private configuration. Cross-repo work links its owning issue. Never publish private operational evidence.
- Search open and closed issues and PRs first. Use exactly one type, priority and area label (see [labels](triage-labels.md)).

## Minimal issue contract
- Outcome/problem: observable result and why.
- Scope/invariants: important constraints, ownership and exclusions.
- Acceptance: concrete proof (tests, CI, deployment observation or approval), not microscopic implementation steps.
- Optional context: authoritative code, ADR links, dependencies and prior work.

Epics group independently deliverable outcomes using native subissues; represent blockers with native dependencies where supported. No parallel tasks.md or local writable issue ledger. Historical plans are provenance only.

## PR, rollout and closure
Use Refs OWNER/REPO#NUMBER when merge does not meet full acceptance; Closes OWNER/REPO#NUMBER only if merge satisfies all criteria. Verify final diff, tests and architectural changes; verify operational gates separately. Close completed with evidence, not planned only with reason/successor. Keep externally blocked acceptance open with its next concrete action. Epics close only when required children and parent acceptance are satisfied. Use gh issue view/list/search and gh api for native subissues/dependencies.

For documentation covered by Coordinator source acceptance, keep the owning issue open until the Coordinator returns `record_acceptance`. Link the verified protected Actions run in the issue before closing it.
