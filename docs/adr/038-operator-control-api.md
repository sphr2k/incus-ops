# ADR-038 — Operator control API over ConnectRPC with OIDC and mTLS

**Status:** Accepted (2026-12-11), proposed 2026-12-09. [#350](https://github.com/sphr2k/incus-ops/issues/350) owns implementation and acceptance. Supersedes the file-based `status.json` readback (`--status-file`, `--reconciler` Incus File API, and `IncusOps.spec.statusConsumerRef`) once migration completes; released deployments retain the legacy path only through the coordinated cutover window.

## Context

Operator and CI introspection currently reads a bounded `status.json` projection through the Incus File API or a read-only `statusConsumerRef` volume mounted into a self-hosted runner container, using raw TLS certificate files passed to `incus-ops`. That path supports deterministic CI rollout verification (#165), but has four operational gaps:

- It exposes only a static snapshot with no live reconcile activity stream and no journal inspection.
- Operators cannot trigger an immediate reconcile cycle without waiting for the polling interval or restarting the container.
- Interactive CLI access requires handling raw Incus admin TLS credentials locally (or wrapping them in secret-fetching scripts), even though operator access to Incus itself already supports OIDC with TLS fallback.
- Automated rollout verification depends on a self-hosted runner or Incus File API entitlement workaround rather than short-lived federated CI identities.

The codebase already uses Protobuf with `connectrpc.com/connect/v2` for typed management RPC ([ADR-020](020-broker-control-rpc.md), [ADR-032](032-central-material-delivery.md)) and ships a standalone Dex workload supporting the Incus 7.7 OIDC Device Authorization Grant ([projects/dex/README.md](../../projects/dex/README.md)).

## Decision

- **Embed a narrow ConnectRPC endpoint in `reconcile`.** Expose a versioned service (`incusops.control.v1.ControlService`) directly from the existing `reconcile` role over HTTPS. Keep the three-role runtime boundary from [ADR-030](030-modular-control-plane.md); do not add a separate API server process, proxy daemon or sidecar. The listener stays disabled unless explicitly configured.
- **Dual authentication mirroring native Incus CLI (`mTLS OR OIDC`, fail closed) with multi-issuer OIDC and two fixed roles:**
  - **Two fixed roles (`readonly` and `admin`):**
    - `readonly`: `GetStatus`, `ListResources`, `GetResource`, `ListJournal`, `WatchEvents`.
    - `admin`: all `readonly` RPCs plus `TriggerReconcile`.
  - **OIDC (primary, via ingress — humans and CI):** `reconcile` supports a configured list of OIDC trust rules, each binding an issuer (`iss`), expected audience (`aud`), claim matchers, and a fixed role (`readonly` or `admin`):
    - *Human operators (e.g., Dex):* `incus-ops` CLI uses the OAuth 2.0 Device Authorization Grant (RFC 8628, matching native Incus CLI UX) and caches refreshable tokens locally. Rules match explicit admin groups or subjects.
    - *Hosted CI (GitHub Actions Workload Identity Federation):* Workflows request short-lived signed OIDC JWTs (`https://token.actions.githubusercontent.com`) with zero static secrets, matched strictly on `aud`, `repository`, `ref` and `job_workflow_ref` (and optional `environment`) — eliminating the need for a self-hosted status runner.
  - **mTLS (break-glass and direct management network):** `reconcile` also terminates TLS directly on its private management listener and maps explicitly trusted client certificates (pinned fingerprint or trusted CA, supporting reuse of the operator's trusted Incus admin client certificate as `admin`, or a dedicated scoped `readonly` cert) without depending on Ingress or any OIDC issuer.
  - All paths authenticate and authorize per request and fail closed on missing, expired, untrusted or unauthorized credentials.
- **Keep the API read-mostly with strictly bounded GitOps actions:**
  - Read-only RPCs: `GetStatus`, `ListResources` (current status quo by default — desired resources plus active blockers, keeping settled absent/retained history out of default `get` output unless explicitly requested), `GetResource` (including managed-field diff), `ListJournal` (active pending operations by default, bounded retired/absent history on request), and server-streaming `WatchEvents` (sanitized reconcile passes, decisions and errors).
  - Mutating RPC: `TriggerReconcile` wakes the existing reconcile loop (optionally requesting an immediate Git source fetch) and returns a bounded run identifier so `incus-ops sync --wait` can observe completion. It never accepts out-of-band manifests and never bypasses signed Git commit verification, broker policy ACK, or single-writer ownership fences.
- **Transport the canonical read model instead of computing a second one.** `GetStatus`, `ListResources` and `GetResource` carry the versioned deployment status document that `reconcile` already samples for `status.json` and that the CLI renders with `-o json` ([#441](https://github.com/sphr2k/incus-ops/issues/441) owns its evolution). The Protobuf envelope adds request filters and metadata; the document itself travels as its JSON encoding with its own `schemaVersion`, so read-model changes do not fork the wire contract. Strict rollout verification (`expect_revision`, `expect_digest`) runs server-side with the same evaluation the CLI uses, including the native role readback through `reconcile`'s own Incus client.
- **Configure the listener from the accepted Git revision.** `IncusOps.spec.controlAPI` declares the listener port, OIDC trust rules and trusted client certificate fingerprints. All values are public: issuers, audiences, claim values and certificate fingerprints, never secrets. `reconcile` applies a changed declaration from the accepted, signature-verified revision without a management handoff; the field is excluded from the management identity. Without the field the listener stays off.
- **Pin a reconciler-owned server key.** `reconcile` generates its TLS server key once and keeps it on its private, persistent journal volume. Clients pin the SHA-256 of the server's public key (SPKI), as native Incus remotes pin the server certificate, so the API needs neither a WebPKI certificate nor a secret delivery. Ingress forwards the API by SNI with TLS passthrough, so `reconcile` terminates TLS itself and sees both client certificates and bearer tokens.
- **Mirror Incus CLI remote ergonomics and retire legacy JSON file readback:**
  - Add named remotes (`incus-ops remote add/list/switch/remove`) supporting `--auth-type oidc|tls`, server certificate pinning and local user configuration (`~/.config/incus-ops` or `INCUS_OPS_CONF`), plus non-interactive CI bearer-token / GitHub Actions OIDC authentication for `status`, `get`, `describe`, `diff`, `journal`, `events` and `sync`.
  - Preserve exact CI rollout verification semantics (`--expect-revision`, `--expect-digest`, machine-readable `-o json` output, and exit codes from #165) over ConnectRPC.
  - **Deprecate and retire the legacy JSON file API:** mark `status.json` publication, `IncusOps.spec.statusConsumerRef`, `--status-file`, and `--reconciler` File API readback as deprecated once ConnectRPC status and federated CI verification ship, and remove them after coordinated deployment and promotion-workflow cutover.

## Alternatives considered

| Alternative | Trade-off |
| --- | --- |
| Keep Incus File API + self-hosted `statusConsumerRef` runner + wrapper scripts | Avoids a listener on `reconcile`, but requires maintaining a self-hosted runner for CI readback, offers no live events, journal queries or sync trigger, and forces raw TLS credential handling for routine access. |
| `incus exec` into `reconcile` over a local Unix socket | Reuses Incus authentication without a network listener, but grants `exec` privileges on the trusted reconciler, cannot serve hosted GitHub Actions OIDC directly, and complicates remote CLI UX. |
| OpenAPI-first REST + manual SSE | Standard HTTP/JSON, but adds a second API/codegen stack alongside ConnectRPC and requires custom SSE streaming and client maintenance. |
| Separate operator API server or reverse-proxy role | Isolates HTTP handling, but adds another permanent management role, deployment lifecycle and failure domain contrary to [ADR-030](030-modular-control-plane.md). |

## Consequences

- `reconcile` gains an authenticated network-reachable control listener. All responses and event streams must enforce strict redaction (never exposing secret values, provider tokens, private keys, launch contracts or raw credential-bearing Incus configuration), bounded memory/concurrency limits, and non-blocking event fan-out so slow clients or listener failures cannot stall reconciliation.
- Hosted GitHub Actions workflows can verify rollouts via Workload Identity Federation without static CI credentials or a self-hosted status runner. Note the trust-boundary tradeoff: verifying rollout solely through `reconcile`'s ConnectRPC API relies on `reconcile`'s own Incus readback (including reported role digests/fingerprints and handoff state) rather than an independent Incus API client; operators or direct mTLS checks retain independent Incus API verification whenever needed.
- Reusing `connectrpc.com/connect/v2` and Protobuf provides typed Go server interfaces, a generated CLI client, HTTP/JSON debuggability and first-class server streaming over standard HTTPS ingress without adding a second RPC framework.
- This qualifies the earlier v0.2 non-goal of "no API server" in [ARCHITECTURE.md](../architecture/ARCHITECTURE.md) strictly for this narrow, authenticated operator control surface; generic CRUD, out-of-band apply and Kubernetes-style admission remain explicitly out of scope.
- Retiring `status.json` and `IncusOps.spec.statusConsumerRef` eliminates the Incus File API entitlement workaround (where Incus 7.7 bundles file reads, writes and deletes) and avoids maintaining two parallel status surfaces long-term. A temporary overlap window is required so existing CI promotion checks remain functional until both runtime and callers cut over.
- Site-specific ingress hostnames, private management addresses, Dex and GitHub OIDC claim rules, admin group names and certificates belong exclusively in the private deployment repository ([ADR-014](014-public-repository.md)).

The [operator control API contract](../architecture/CONTROL-API.md) specifies transport, authentication, roles, service methods, redaction and CLI behavior. Implementation, tests and disposable Incus verification are tracked in [#350](https://github.com/sphr2k/incus-ops/issues/350).
