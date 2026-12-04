# Architecture and decision documentation

**Read when:** changes affect components, APIs, trust boundaries, lifecycle or durable design.

## Ownership of truth
- Code, schemas, configuration and generated artifacts own mechanically discoverable facts (versions, flags, pins, resources). Link rather than duplicate.
- Architecture explains non-obvious boundaries, responsibility, identity/data/control flows, invariants, failure and recovery.
- ADRs record consequential decisions, context, alternatives, tradeoffs, consequences and supersession. Routine bug fixes, renames or pin updates need no ADR.
- GitHub Issues are the sole task and acceptance ledger. No parallel planning checklist or OpenSpec requirement.

## Check twice
Before implementing read relevant docs/ADRs and actual source; identify contested assumptions. Before completion compare final diff/tests/safe runtime observation to acceptance; update affected contracts and ADRs in the same PR only if material semantics/rationale changed. Do not make mandatory empty doc edits. Distinguish intended design, implemented behavior and observed live state. If approval/compatibility prevents verification, retain a specific issue gate. Keep private deployment settings out of public docs.
