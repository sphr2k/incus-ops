# ADR-037 — Power policy owns host-start semantics

**Status:** Accepted; amended during implementation in [#417](https://github.com/sphr2k/incus-ops/issues/417) to keep workload crash recovery in `restartOnCrash`. Refines the power policy in [Manifests](../architecture/MANIFESTS.md) and the bound start order in [Secrets](../architecture/SECRETS.md#7-startupdaterevoke-reihenfolge); supersedes the explicit `boot.autostart` override introduced with [#413](https://github.com/sphr2k/incus-ops/issues/413). Tracked in [#417](https://github.com/sphr2k/incus-ops/issues/417).

> [ADR-043](043-resource-lifecycle.md#betriebszustand) removes the separate restartOnCrash option from the target model. The reconciler still owns automatic starts and restarts for secret-bound workloads. The implementation described below still supports `restartOnCrash`.

## Context

`powerState: Running` declares that an instance should run. Whether it runs again after a host start is currently controlled separately by the raw Incus keys `boot.autostart` and `boot.autorestart` in `incus.config`. Since #413, `boot.autostart` defaults to `"true"` for `Running` unbound instances, while the bound path forces `"false"`. An explicit manifest value still wins.

That gives two sources of intent. An explicit `"false"` on a `Running` instance silently disables recovery after a host start. On the bound path the raw value is overwritten without notice. A deployment set `boot.autostart: "false"` on both management roles; after a host reboot neither the broker nor the reconciler started, and bound workloads, whose post-start launch depends on the reconciler, stayed down too. No test or runtime evidence covers host start for bound workloads or management roles.

## Decision

`powerState` is the only author-facing statement of run intent. `Running` means running, including after a host or daemon start, under incus-ops rules. `Stopped` and `Unmanaged` keep their current meaning. Host start is not a separate opt-out.

incus-ops derives the native boot keys from the power state and the role:

| Role | `boot.autostart` | `boot.autorestart` | Who starts after host start |
| --- | --- | --- | --- |
| Unbound workload, `Running` | `"true"` (`"false"` with `restartOnCrash: false`) | unset | Incus; crash recovery via the reconciler's `restartOnCrash` |
| Secret-bound workload, `Running` | `"false"` | `"false"` | Reconciler, after a fresh broker ACK for the active revision and binding |
| Management role (broker, reconciler), `Running` | `"true"` | `"true"` | Incus |
| `Stopped` / `Unmanaged` | unset | unset | nobody / unmanaged |

`boot.autostart`, `boot.autostart.priority`, `boot.autostart.delay` and `boot.autorestart` are rejected in `incus.config` of managed instances, including management-role manifests applied through the external admin client. The derived values are owned fields; live drift is repaired under the existing ownership rules, and hand-set `boot.autostart.priority` or `boot.autostart.delay` overrides are removed.

Start order carries no correctness. Broker and reconciler run as peers on the same node and must converge from any start order: the reconciler retries an unavailable broker with backoff and does not fail its loop, and the broker waits for the first policy. No `boot.autostart.priority` ordering is used.

After its own start, the reconciler treats every `Running` bound workload it owns that is stopped as pending start and applies the normal pre-start checks (entrypoint, mounts, contract hash, broker ACK). The same applies when a `Running` bound workload exits unexpectedly: the reconciler relaunches it through the same checks, so bound workloads get crash recovery equivalent to `boot.autorestart` without bypassing the broker gate. These starts use the existing power path and therefore require the reconciler's power permission (`-allow-power`), which the management bootstrap sets; an explicit operator stop remains governed by the existing maintenance rules. Pending starts are processed sequentially, each with its own checks; no additional rate limit or jitter is introduced until measurements require it.

For management roles, `boot.autorestart: "true"` relies on Incus' bounded retry (pinned Incus 7.7: at most ten restarts per minute), because no controller supervises them. Workloads keep crash recovery in the reconciler's existing v1alpha2 `restartOnCrash` (journaled backoff, default true); a second native restart path would compete with it and defeat `restartOnCrash: false`. `restartOnCrash: false` therefore also disables native host start for unbound workloads. A deliberate "do not run" is expressed as `Stopped`.

Root replacement (`RecreateRoot`) and prune hold native boot off through a journaled update before stopping the instance; the update path restores the derived values. Boot keys are not part of the approved rebuild subject.

## Consequences

- Breaking for manifests that set the rejected keys; migration removes them. A deliberate "do not run after host start" becomes `Stopped` or a reconcile pause.
- v1alpha1 documents and stored snapshots must not start unexpectedly on binary upgrade; the derivation applies only where the effective power state is `Running`.
- The #413 explicit-override behavior and its tests are replaced.
- Acceptance requires runtime evidence on a disposable fixture: after a host reboot, both management roles, an unbound workload and a bound workload return to `Running`, in any start order of broker and reconciler; a killed bound workload is relaunched by the reconciler.

## Alternatives

- **Keep raw keys with a default (#413).** Simple, but keeps two sources of intent and allows a silent outage, as observed.
- **A separate `spec.autostart` field.** Duplicates `powerState: Running` and needs its own conflict rules.
- **Start ordering via `boot.autostart.priority`.** Hides missing retry behavior and breaks when a role restarts alone.
