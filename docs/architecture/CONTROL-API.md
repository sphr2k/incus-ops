# Operator control API and CLI remote contract

Target specification for [ADR-038](../adr/038-operator-control-api.md) and [#350](https://github.com/sphr2k/incus-ops/issues/350), not a description of released behavior. This API supersedes the legacy file-based `status.json` readback (`--status-file`, `--reconciler` Incus File API and `IncusOps.spec.statusConsumerRef`, [OPERATIONS.md](OPERATIONS.md#read-only-deployment-status)), which becomes deprecated upon implementation and is removed after coordinated CI and deployment cutover.

This contract defines a narrow, authenticated operator and CI interface on `reconcile` for live inspection, sanitized activity streaming, federated rollout verification, and explicit reconcile triggers. It does not introduce a generic CRUD API, out-of-band manifest apply, browser UI or additional runtime role.

## 1. Transport, listener topology and boundaries

- **Embedded in `reconcile`:** The control API runs inside the existing `reconcile` process as a ConnectRPC (`connectrpc.com/connect/v2`) `http.Handler` serving `incusops.control.v1.ControlService` over HTTPS (supporting HTTP/2 and HTTP/1.1 for standard HTTPS ingress compatibility, including server-streaming RPCs).
- **Disabled by default:** The listener starts only when explicitly configured with TLS server material and at least one enabled authentication rule (OIDC trust rule and/or trusted mTLS client rule). Invalid or incomplete auth configuration fails closed at startup rather than serving unauthenticated traffic.
- **Two access paths, one service surface:**
  - **Primary (OIDC via ingress):** Reached over HTTPS through the deployment's ingress proxy (e.g., behind WireGuard ingress per [ADR-027](../adr/027-wireguard-ingress.md) or private HTTPS ingress) by both human operators (Dex) and hosted CI workflows (GitHub Actions Workload Identity Federation). The ingress forwards `Authorization: Bearer <token>` to `reconcile`; `reconcile` itself validates the JWT rather than trusting unauthenticated proxy headers.
  - **Fallback / break-glass (mTLS direct):** Reached directly over the private management network at the reconciler's TLS listener without depending on Ingress or any OIDC issuer. TLS uses `VerifyClientCertIfGiven` when both OIDC and mTLS are active, or `RequireAndVerifyClientCert` when only mTLS is enabled.
- **Isolation from reconciliation:** Listener bind failures, client disconnects, JWKS refresh errors, or slow stream consumers must never block the reconcile loop, journal writes, or broker communication. Enforce explicit request body limits, read/write timeouts (exempting active streams via per-message write deadlines), and bounded concurrent RPCs and stream subscribers.

## 2. Authentication and authorization (`mTLS OR OIDC`, two fixed roles)

Every RPC passes through a single Connect/HTTP authentication and authorization middleware before reaching any handler.

### Roles

| Role | Allowed RPCs | Typical principals |
| --- | --- | --- |
| `readonly` | `GetStatus`, `ListResources`, `GetResource`, `ListJournal`, `WatchEvents` | GitHub Actions rollout verification workflows, read-only operators, scoped mTLS automation |
| `admin` | All `readonly` RPCs plus `TriggerReconcile` | Human operators (via Dex admin group), break-glass mTLS admin cert, explicitly authorized promotion workflows |

No fine-grained per-resource RBAC or custom policy language is included in v1.

### Authentication mechanisms (evaluated per request)

1. **Verified mTLS client certificate (direct management path):**
   - Accepted only when the TLS connection presents a valid client certificate chain matching an explicitly configured trusted operator CA or pinned client certificate fingerprint rule, each bound to either `readonly` or `admin`.
   - Supports reusing the operator's trusted Incus admin client certificate (mapped to `admin`) so break-glass access requires no separate operator PKI.
   - Peer identity is never inferred from client-supplied headers (`X-Forwarded-*` or similar).
2. **Verified OIDC Bearer JWT (ingress or direct path — multi-issuer):**
   - Required when no verified mTLS client certificate is present and one or more OIDC trust rules are configured.
   - `reconcile` evaluates configured OIDC issuer rules independently, verifying the JWT signature against each issuer's JWKS (fetched over HTTPS with bounded caching and refresh backoff), allowed signing algorithms, `iss`, `aud`, `exp` and `nbf`.
   - **Human operators (Dex / RFC 8628):** Match `iss`, `aud` and explicit `groups` or `sub`/`email` allowlist, granting the configured role (`admin` or `readonly`). Compatible with the standalone Dex workload ([projects/dex/README.md](../../projects/dex/README.md)).
   - **Hosted CI (GitHub Actions Workload Identity Federation):** Match `iss: https://token.actions.githubusercontent.com`, a dedicated `aud` (e.g., `incus-ops-control`), and exact required claims (`repository`, `ref`, `job_workflow_ref`, and optional `environment`), granting `readonly` (or `admin` only for an explicitly pinned promotion workflow that needs `TriggerReconcile`). No static CI tokens or self-hosted status runner are required.
   - Every OIDC rule must require at least one non-empty identity/claim constraint beyond `iss` and `aud`; wildcard or unrestricted issuer rules are rejected at startup.
3. **Fail closed:**
   - Missing credentials, expired or malformed tokens, unknown issuer, wrong audience, unreachable JWKS with no valid cached key, or untrusted certificates return `Unauthenticated`.
   - Authenticated identities failing claim matchers or calling an RPC outside their granted role return `PermissionDenied`.
   - No anonymous health/status fallback on the control listener (keep readiness probes on the dedicated metrics Unix socket per [OPERATIONS.md](OPERATIONS.md#incus-ops-metrics)).

## 3. Service contract (`incusops.control.v1.ControlService`)

The wire contract lives in versioned Protobuf under `projects/incus-ops/internal/controlapi/wire/v1/control.proto` (working path) and generates both the server handler interface and typed Go CLI client:

```protobuf
service ControlService {
  // Read-only introspection (readonly, admin)
  rpc GetStatus(GetStatusRequest) returns (GetStatusResponse);
  rpc ListResources(ListResourcesRequest) returns (ListResourcesResponse);
  rpc GetResource(GetResourceRequest) returns (GetResourceResponse);
  rpc ListJournal(ListJournalRequest) returns (ListJournalResponse);
  rpc WatchEvents(WatchEventsRequest) returns (stream WatchEventsResponse);

  // Bounded GitOps action (admin)
  rpc TriggerReconcile(TriggerReconcileRequest) returns (TriggerReconcileResponse);
}
```

### Method semantics

| Method | Role | Behavior and invariants |
| --- | --- | --- |
| `GetStatus` | `readonly` | Returns the same versioned, sanitized deployment summary schema used by `status.json` (active/applied Git revision, source verification, observer state, release/role digests, broker ACK/material readiness, handoff, volume maintenance, conditions). |
| `ListResources` | `readonly` | Lists current status-quo resources by default: resources in the accepted Git snapshot plus any resource with an active pending operation or blocker. Excludes settled historical records (`orphaned_instance_absent`, retired intents) and out-of-Git retained records unless explicitly requested via filter flags (`include_retained`, `include_history`). Supports filters (`kind`, `pool`, `member`, `state`) and bounded pagination/limits. |
| `GetResource` | `readonly` | Returns redacted effective desired fields, observed state, conditions, last action and managed-field diff (using existing ownership planners) for one resource. |
| `ListJournal` | `readonly` | Returns active pending operations by default, and bounded retired/historical records (e.g., settled absent/orphaned or retired intents with operation kind, resource key, state, settled revision and sanitized error class) when `include_history` is requested, without mutating the journal. |
| `WatchEvents` | `readonly` | Streams sanitized controller activity events (reconcile cycle start/end, Git fetch/verification outcome, resource plan/apply/skip decisions, native operation outcomes, errors), optionally replaying a bounded in-memory tail before following live events. |
| `TriggerReconcile` | `admin` | Wakes the existing reconcile loop immediately and optionally requests a fresh Git source fetch (`refresh_source`). Coalesces rapid triggers and enforces a minimum rate limit. Returns a bounded `run_id` and accepted/coalesced state so clients can correlate completion via `WatchEvents` or `GetStatus`. |

### GitOps and single-writer invariants

- `TriggerReconcile` only schedules work through the existing reconcile pipeline. It never accepts manifests, overrides, or resource mutations in the RPC payload.
- Signed Git commit verification, policy epoch/generation high-water rules, broker ACK gating, and single-writer ownership/member fences apply identically to triggered and periodic reconcile passes.
- Future mutating actions (such as explicit `Pause`/`Resume`) require a separate design amendment and approval; they are excluded from v1.

## 4. Redaction, boundedness and failure isolation

- **Secret-safe by construction:** No RPC response or streamed event may contain secret values, Doppler or provider tokens, ACME or TLS private keys, launch contracts, raw `Configuration` secret projections, or unredacted native Incus error bodies/configs. Reuse the sanitized projection helpers from `internal/deploymentstatus`.
- **Non-blocking event fan-out:** Reconcile publishes structured events into a fixed-size in-memory ring buffer. Slow subscribers that fall behind receive an explicit `dropped_count` / truncation event (or stream reset) rather than applying backpressure to reconciliation.
- **Auditability:** Emit bounded, redacted audit events (actor identity class/issuer/subject or client-cert fingerprint, granted role, method, outcome, `run_id`) for mutating RPCs and auth failures without logging bearer tokens or raw certificates.

## 5. CLI remote configuration, CI usage and legacy retirement

`incus-ops` mirrors native Incus remote ergonomics for humans while supporting zero-secret federated CI execution:

- **Remote store (interactive operators):** Stored under `$INCUS_OPS_CONF` (default `~/.config/incus-ops/`, mode `0700`) with named remotes, active default remote, auth type (`oidc` or `tls`), pinned server certificate (when not using public WebPKI), and cached OIDC tokens (mode `0600`).
- **Remote management:**
  - `incus-ops remote add <name> <url> --auth-type oidc|tls [--server-cert <path>] [--client-cert <path> --client-key <path>]`
  - `incus-ops remote list`, `incus-ops remote switch <name>`, `incus-ops remote remove <name>`
  - For `--auth-type oidc`, the CLI discovers OIDC configuration from the server/issuer, runs the RFC 8628 Device Authorization Grant (printing the verification URL and user code), and transparently refreshes tokens on subsequent invocations.
- **Non-interactive CI authentication (GitHub Actions OIDC):**
  - Supports stateless invocation without a local remote store, e.g. `incus-ops status --control-url https://... --oidc-github-actions --oidc-audience <aud> --expect-revision SHA --expect-digest sha256:... -o json` (requesting a short-lived JWT directly from `ACTIONS_ID_TOKEN_REQUEST_URL` / `ACTIONS_ID_TOKEN_REQUEST_TOKEN`) or passing a pre-minted JWT via environment variable/file.
  - Preserves documented JSON reason codes and exit codes (`0` healthy/verified, `1` error/unavailable, `2` usage, `3` unverified rollout).
  - **Trust-boundary note:** When hosted CI verifies a rollout solely through `reconcile`'s ConnectRPC API without a self-hosted runner on the management network, the role digests, fingerprints and handoff state come from `reconcile`'s own Incus readback rather than an independent Incus API client. Operators and optional direct mTLS checks retain independent Incus API cross-checking when required.
- **Operator commands (targeting active remote or `--remote <name>`):**
  - `incus-ops status [-o text|json] [--expect-revision SHA --expect-digest sha256:...]` — deployment-level health, active/applied Git revision, role digests, broker readiness, pending operation count and active blockers.
  - `incus-ops get <kind> [name] [--include-retained] [--include-history] [-o text|json]` — **current status quo by default** (desired resources in the accepted Git snapshot plus any actively pending/blocking resources; hides settled `orphaned_instance_absent` and out-of-Git `resource_retained` entries unless explicitly requested). Kind-appropriate table columns (e.g., power/state, sync, drift/reason, member — omitting irrelevant empty columns like `POOL` on `Instance`).
  - `incus-ops describe <kind> <name>` — redacted effective desired fields, live observed state, conditions, last action and diff.
  - `incus-ops diff <kind> <name>` — managed-field diff between accepted desired and observed state.
  - `incus-ops journal [--history] [-o text|json]` — active pending journal operations by default; `--history` shows bounded settled/retired/absent historical records.
  - `incus-ops events [-f] [--tail N]` — sanitized live controller activity stream.
  - `incus-ops sync [--refresh-source] [--wait]` — trigger an immediate reconcile cycle and optionally wait for completion.
- **Deprecation and cutover of legacy `status.json` readback:**
  - **Deprecation window:** Once ConnectRPC status and federated GitHub Actions CI verification are released, `status.json` projection, `IncusOps.spec.statusConsumerRef`, `--status-file`, and `--reconciler` Incus File API readback are formally deprecated (emitting deprecation notices on CLI use) and retained only long enough for promotion workflows and deployments to cut over cleanly.
  - **Removal:** After verified cutover, remove `status.json` file publication, `statusConsumerRef` mount wiring, and the legacy CLI file-readback flags so only one status transport remains (matching the broker IPC retirement pattern in [ADR-020](../adr/020-broker-control-rpc.md)).

## 6. Boundary tests

Implementation under [#350](https://github.com/sphr2k/incus-ops/issues/350) must verify:

- Auth & role matrix:
  - Valid human OIDC JWT (Dex fixture, allowed admin group) granted `admin` (`GetStatus` + `TriggerReconcile`).
  - Valid GitHub Actions OIDC JWT (synthetic issuer fixture matching exact `aud`, `repository`, `ref`, `job_workflow_ref`) granted `readonly` (`GetStatus` succeeds, `TriggerReconcile` rejected with `PermissionDenied`).
  - Valid mTLS client certs mapped to `admin` (including pinned Incus admin cert fixture) and `readonly` (verifying `PermissionDenied` on `TriggerReconcile`).
  - Fail-closed rejection (`Unauthenticated` / `PermissionDenied` / startup error) for missing auth, expired or bad-signature JWT, unknown issuer, wrong audience, mismatched `repository`/`ref`/`job_workflow_ref`, disallowed group, untrusted client cert, unrestricted OIDC rule without claim matchers, and disabled listener mode.
- Redaction: synthetic secret material, tokens and private keys never appear in `GetStatus`, `GetResource`, `ListJournal`, `WatchEvents` or audit records.
- Isolation: stalled/disconnected `WatchEvents` subscribers and JWKS outages do not block periodic or triggered reconciliation.
- GitOps safety: `TriggerReconcile` coalesces bursts, triggers immediate Git re-verification, still rejects unverified/invalid Git revisions, and reports exact completion/failure for `sync --wait`.
- Status-quo vs. history separation: `ListResources` / `incus-ops get` omits settled `orphaned_instance_absent` and out-of-Git `resource_retained` entries by default while still surfacing active blockers, includes live retained resources with `--include-retained`, and exposes historical settled records via `ListJournal` / `incus-ops journal --history`.
- CLI & CI ergonomics: `remote add/switch/list/remove`, OIDC device login + refresh flow, stateless GitHub Actions OIDC token acquisition against a mock token endpoint, mTLS direct fallback with pinned server cert, exact `--expect-revision` / `--expect-digest` exit semantics over ConnectRPC, and deprecation notices on legacy `--status-file` / `--reconciler` flags during the transition window.
- Disposable Incus integration: live `status`, `get`, `describe`, `diff`, `journal`, `events` and `sync --wait` against a disposable Incus environment over both mTLS and local OIDC fixtures (human device-flow issuer and federated CI issuer).
