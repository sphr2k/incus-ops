# Operator control API and CLI remote contract

Contract for [ADR-038](../adr/038-operator-control-api.md), implemented under [#350](https://github.com/sphr2k/incus-ops/issues/350). The API replaces the file-based `status.json` readback (`--status-file`, `--reconciler` and `IncusOps.spec.statusConsumerRef`, [OPERATIONS.md](OPERATIONS.md#read-only-deployment-status)). The legacy path is deprecated and stays only until deployments and CI have cut over.

The API is a narrow, authenticated operator and CI interface on `reconcile`. It reads the reconciler's existing read model, journal and event stream and can wake the Git source poll. It has no generic CRUD, no out-of-band apply, no browser UI and adds no runtime role.

## 1. Transport, listener and declaration

- `reconcile` serves `incusops.control.v1.ControlService` ([proto](../../projects/incus-ops/internal/controlapi/wire/v1/control.proto)) with ConnectRPC over HTTPS, HTTP/2 and HTTP/1.1, including the server stream of `WatchEvents`. Regenerate the Go code with `go generate ./internal/controlapi` (pinned `protoc-gen-go` and `protoc-gen-connect-go`; set `PROTOC` to a `protoc` binary).
- The listener runs only while the accepted Git revision declares `IncusOps.spec.controlAPI`. `reconcile` applies a changed declaration from the accepted, signature-verified revision within seconds, without a management handoff; the field is excluded from the management identity. Removing it stops the listener. A listener failure is reported as a `control_api` event and retried; it never stops reconciliation.
- Declare the field only after every role runs a release that knows it: older releases reject unknown fields and would refuse the revision.

```yaml
spec:
  controlAPI:
    port: 8443                       # default 8443, 1024-65535
    oidc:
      - name: "operators"
        issuer: "https://dex.example.org"
        audience: "incus-ops"         # Dex: the client ID
        role: "admin"
        deviceClientID: "incus-ops"   # advertised for CLI device login
        jwksURL: "http://dex.internal:5556/keys"  # optional, skips discovery
        claims:
          groups: ["platform-admins"]
      - name: "rollout-readback"
        issuer: "https://token.actions.githubusercontent.com"
        audience: "incus-ops-control"
        role: "readonly"
        claims:
          repository: ["example/deployment"]
          ref: ["refs/heads/main"]
          job_workflow_ref: ["example/deployment/.github/workflows/readback.yml@refs/heads/main"]
    clientCertificates:
      - name: "break-glass"
        fingerprint: "<sha256 of the DER certificate, as incus config trust list shows it>"
        role: "admin"
```

Every value is public trust configuration. Each OIDC rule needs an HTTPS issuer, an audience, a role and at least one claim with non-empty, non-wildcard allowed values; `iss`, `aud`, `exp`, `nbf` and `iat` cannot be claim matchers. A string claim must equal an allowed value, an array claim (such as `groups`) must contain one. All listed claims must match. Rule and certificate names are unique.

- **Server identity:** `reconcile` generates an ECDSA P-256 key once in `control-api/` next to its journal (private, persistent volume) and serves a self-signed certificate that it reissues before expiry for the same key. Clients pin the SHA-256 of the public key (`sha256:<hex>`), which the `control_api` event reports as `ServerPin` when the listener starts. The hostname does not identify the server.
- **Ingress:** expose the listener by SNI with TLS passthrough. `reconcile` then terminates TLS itself, so both client certificates and bearer tokens reach it; it never trusts forwarded identity headers.
- **Isolation:** requests are limited to 64 KiB, 16 concurrent unary calls and 8 streams (`resource_exhausted` beyond). A stream ends after one hour. Event publishing never waits for a subscriber.

## 2. Authentication and authorization

Every request passes one middleware before any handler. It fails closed.

| Role | Methods | Typical principals |
| --- | --- | --- |
| `readonly` | `GetStatus`, `ListResources`, `GetResource`, `ListJournal`, `WatchEvents` | CI rollout verification, read-only automation |
| `admin` | all `readonly` methods and `TriggerReconcile` | operators, break-glass certificate |

1. **mTLS:** a presented client certificate whose DER SHA-256 matches a `clientCertificates` entry and is within its validity period grants that role. The operator's Incus admin certificate can be reused this way.
2. **Bearer JWT:** otherwise `Authorization: Bearer <JWT>` is verified against the rules of its issuer: signature from the issuer's JWKS (discovery or `jwksURL`, cached 15 minutes, refetched for unknown keys at most every 30 seconds, last good keys kept up to 24 hours), `exp`/`nbf` with 60 seconds leeway and the rule's audience. The highest role among the matching rules wins.
3. Missing credentials, an untrusted certificate, an unknown issuer, a bad signature, an expired token or a wrong audience answer `unauthenticated` (HTTP 401) with `X-IncusOps-OIDC-Issuer`, `-ClientID` and `-Audience` naming the device login. A valid token that matches no rule's claims, or a role below the method's, answers `permission_denied` (HTTP 403).
4. Failures and every `TriggerReconcile` emit an `audit` event with method, outcome, auth method, rule, issuer and subject or certificate fingerprint, never a token or certificate. Failure records are limited to one per second with a count of suppressed ones.

## 3. Service contract

The status methods carry the canonical deployment status document, the same read model that `status.json` and `incus-ops status -o json` use ([#441](https://github.com/sphr2k/incus-ops/issues/441) owns its evolution), as JSON with its own `schemaVersion`. The client evaluates freshness and convergence with its own clock, as for a file.

| Method | Behaviour |
| --- | --- |
| `GetStatus` | The latest sampled document (sampled every 5 seconds). With `expect_revision` and `expect_digest`, `native_verification` holds the exact rollout check including the reconciler's own native readback of both roles and the absence of a handoff worker. |
| `ListResources` | The document with the selected resources. By default the status quo: resources in the accepted snapshot and every resource that still needs attention. `include_retained` adds out-of-Git resources the reconciler retains, `include_history` adds proven-absent orphans. `kind`, `name` and `pool` select. |
| `GetResource` | The document with exactly one resource; `not_found` or an ambiguity error otherwise. |
| `ListJournal` | Pending operations, and with `include_history` applied, retained and retired records: kind, name, project, pool, member, state, action, phase, revision and settled revision. Markers, digests, native UUIDs and launch data are never included. Default limit 256, maximum 2048. |
| `WatchEvents` | Replays up to `tail` buffered events, then follows new ones unless `no_follow`. Events are the reconciler's sanitized transitions (source, action, health, coverage, DNS, broker policy) plus `control_api` and `audit` records. The buffer keeps 512 events; a subscriber that falls behind gets `dropped` on its next event. |
| `TriggerReconcile` | Wakes the Git source poll: the same fetch, signature verification, acceptance and handoff fences as a periodic poll, so it cannot apply anything Git did not authorize. Triggers before the poll starts join it (`coalesced`); a new poll within 5 seconds of the last trigger waits for the rest of that interval. With `wait`, it returns the poll's outcome (`source_fresh`, active and candidate revision, reason) within two minutes. |

## 4. CLI

`incus-ops status`, `get`, `describe`, `diff`, `journal`, `events` and `sync` read the control API. `--status-file` and `--reconciler` still work for `status`, `get`, `describe` and `diff`, print a deprecation notice and cannot be combined with the API flags.

- **Remotes:** `incus-ops remote add <name> <https-origin> --auth-type oidc|tls`, `remote list`, `remote switch`, `remote remove` and `remote login`. The store is `$INCUS_OPS_CONF/config.json` (default `~/.config/incus-ops`, file mode `0600`). `remote add` pins the server key from `--server-pin` or `--server-cert`, or shows the presented key for confirmation (`--accept-certificate` skips the prompt). TLS remotes store the paths of `--client-cert` and `--client-key`. OIDC remotes take the issuer and client from the server's 401 answer (or `--oidc-issuer`, `--oidc-client-id`) and run the RFC 8628 device authorization grant: the CLI prints a URL and code, and caches the tokens in `oidctokens/<remote>.json` (`0600`). The ID token is the bearer; it is refreshed with the refresh token when it expires. When that fails, `incus-ops remote login <name>` signs in again.
- **Without a store:** `--control-url <origin>` with `--server-pin` or `--server-cert`, and one credential: `--client-cert`/`--client-key`, `--token-file`, `INCUS_OPS_TOKEN`, or `--oidc-github-actions --oidc-audience <aud>`, which requests a workflow identity token from `ACTIONS_ID_TOKEN_REQUEST_URL` (the job needs `permissions: id-token: write`). `--remote <name>` selects a stored remote.
- `get` shows the status quo; `--include-retained` and `--include-history` widen it. `journal --history` adds settled records. `events --tail N [-f]` prints JSON lines. `sync [--wait]` triggers a poll; with `--wait` it also waits until a document sampled after the trigger shows the active revision applied and healthy, and exits 1 otherwise.
- `status --expect-revision <sha> --expect-digest <sha256:…>` keeps its semantics: the client evaluates the report, and when that verifies, the result is the server's native verification. A transport or credential failure exits 2, an unverified rollout 1, with the reason in the JSON.

**Trust boundary:** over the API the role fingerprints, start times and handoff state come from the reconciler's own Incus readback, not from an independent Incus client. Where that matters, verify additionally over the Incus API with `--status-file` during the transition or directly with `incus`.

## 5. Retirement of the file readback

1. Release the API, declare `controlAPI` in the deployment, and move CI rollout verification to GitHub Actions OIDC with a `readonly` rule.
2. Remove the CI and runner use of `statusConsumerRef` and `--status-file`.
3. A follow-up release removes the `status.json` publication, the `statusConsumerRef` mount wiring and the `--status-file`/`--reconciler` flags, like the broker file IPC retirement in [ADR-020](../adr/020-broker-control-rpc.md).
