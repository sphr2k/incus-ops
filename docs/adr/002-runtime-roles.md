# ADR-002 — Eine Go-Codebase, drei Rollen, zwei permanente OCI-Instanzen

**Status:** Accepted-for-design; supersedes den Management-Systemcontainer der früheren architecture.md und secret-broker-plan.md.

**Entscheidung:** `reconcile`, `broker`, `init` als unabhängige Subcommands desselben Release-Binaries. Reconciler und Broker in getrennten nativen OCI-Instanzen. Init als statisches gemountetes Binary vor Original-Entrypoint; kein dauerhaft laufender dritter Prozess. Bootstrap extern via Admin-Client. Kein systemd oder eigener Management-Systemcontainer.

**Alternativen:** Ein Prozess für alle Rollen (einfacher IPC, aber gekoppelte Credentials/Fehlerdomänen); Debian-Systemcontainer (unnötiger Host-in-Host-Betrieb); Pod-/Sidecar-Abstraktion (unnötig).

**Folgen:** Rollenspezifische private Volumes und Berechtigungen; zwei Prozesse mit einem Release-Artefakt, Policy-Vertrag als IPC. Kein harter Schutz gegen vertrauenswürdigen Reconciler mit breiter Incus-Verwaltung. Self-update nicht MVP.

## Revision — split executable artifacts

**Decision:** Retain one Go codebase, module, version and release pipeline, but compile three focused executables. The three runtime roles and two permanent OCI instances remain unchanged.

| Executable | Responsibility | Distribution |
| --- | --- | --- |
| `incus-ops` | Operator CLI, external bootstrap/enroll, plan/apply, validation/render and read-only diagnostics | Versioned standalone CLI for macOS/Linux |
| `incus-ops-runtime` | Reconcile, broker, management handoff/recovery, internal workers and telemetry | Pinned management OCI image |
| `incus-ops-init` | Minimal workload launch contract, authorized secret injection and exec | Included in the same OCI image; staged into the existing read-only workload delivery path |

Bootstrap remains an external administrative operation owned by the CLI and hands off to the autonomous runtime. Regular management upgrades remain Git-driven and do not require the CLI. Shared manifest, validation, native mapping and bootstrap/planning packages preserve one semantic contract. No additional daemon, module, external API or release channel is introduced. CLI presentation dependencies should remain outside runtime/init; init must not depend on Incus, GitOps, COSI or provider SDKs.

**Alternatives:** Keep the monolithic binary (simpler packaging, but workstation tooling and the full runtime are linked into workload init); independently release each role (unnecessary version skew and distribution complexity). The selected boundary separates build/link and distribution concerns without changing runtime roles or trust boundaries.

**Consequences:** Multi-executable OCI packaging, explicit artifact provenance and compatible migration of existing binary paths, launch contracts and management handoff are required. The actual dependency and size benefits must be measured, not presumed. Retained data, credentials, journal identity and broker authorization survive transition; no silent replacement of an in-use init binary. The management image retains `/ko-app/incus-ops` as a compatibility link. Existing journal launch records retain their wrapper; new records select a content-addressed init binary mounted read-only. The first new record limits downgrade to a coordinated recovery from a compatible checkpoint. Implementation and acceptance: [#160](https://github.com/sphr2k/incus-ops/issues/160).
