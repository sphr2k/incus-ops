# ADR-042 — Mutually pinned self-signed broker control

**Status:** Accepted (2026-12-12). Implemented under [#500](https://github.com/sphr2k/incus-ops/issues/500). Replaces the broker-control consumer of [ADR-041](041-internal-certificate-issuer.md) and refines the transport trust of [ADR-020](020-broker-control-rpc.md), [ADR-031](031-incus-cluster-placement.md) and [CLUSTER-DEPLOYMENT.md §4](../architecture/CLUSTER-DEPLOYMENT.md#4-broker-control-and-member-scoped-security-state).

## Original context

The reconciler runs a broker `ops-broker-<member>` on every enrolled member except the original one and reaches it over ConnectRPC with mTLS. ADR-041 planned to authenticate both sides with leaves from an internal control CA: the reconciler would sign the broker's key and certificate, write them onto the broker's volume and rotate them before they expire. That moves a private key over the wire. It also needs renewal, restarts on every renewal and a rotation overlap, and a CA whose loss invalidates every broker.

The reconciler already has an authenticated channel to every member: the Incus API over mTLS with the pinned cluster server certificate. Through it, the reconciler creates the broker and its volumes and marks them with its owner, and the Incus file API reads and writes exactly those volumes. Anything it reads from or writes to its own broker's volume that way comes provably from, or reaches, that volume, protected in transit.

## Decision

- **No CA for broker control.** Each side holds one Ed25519 key and presents a self-signed certificate derived from it. The certificate has exactly the control identity URI SAN `incus-ops://control/v1/deployments/<deployment>/…` with its role's extended key usage (server for the broker, client for the reconciler), a fixed validity of 2000-01-01 to 9999-12-31 (RFC 5280 "no well-defined expiration") and a serial derived from the public key. Ed25519 signatures are deterministic, so the certificate, and with it the pin (SHA-256 of its DER), is a pure function of the key and identity. Nothing expires, and nothing renews or restarts.
- **The broker owns its key.** On its first start the broker creates its key on its private state volume (`/ops-state/control/key.pem`, mode 0600, published by a link so it is never replaced). It then writes its certificate atomically to its exchange volume (`ops-broker-tls:/broker/cert.pem`, mode 0644). Later starts load the same key and rewrite the same certificate. The private key never leaves the instance, and the reconciler never reads it.
- **The reconciler owns its key** in its retained certificate storage (`<cert-storage-dir>/incus-ops-control/reconciler.key`, mode 0600, directory 0700), created once.
- **Pin exchange through the Incus file API.**
  - Before the broker's first start, the reconciler creates the exchange volume's root-owned `/reconciler` directory and atomically writes `/reconciler/pins` (root, mode 0444; one lowercase hex pin per line). The broker cannot change whom it trusts. Before every verification, during handshakes and on every request, the broker reloads that file when it changed. A missing or malformed file admits no reconciler.
  - After the start, the reconciler reads `/broker/cert.pem` through the file API. It checks that the certificate is one self-signed certificate with exactly the broker's identity and records the pin in the journal per enrollment and broker incarnation (the instance's `volatile.uuid`). From then on its client for that enrollment accepts that pin only.
  - When the reconciler starts a new incarnation, it first removes any certificate left on kept volumes, so only what that broker publishes is read. Until the pin is known the member reports `member_broker_pin_pending` and its bound workloads stay held.
- **Verification on the pinned path** requires exactly one peer certificate whose pin is enrolled and which carries the expected identity and usage (`PeerTrust.verifyPinned`). It checks no chain, hostname or validity dates. The TLS server asks for any client certificate and decides in `VerifyConnection`. The CA path (`NewPeerTrust`, operator `-control-*` flags) is unchanged and still checks chain, hostname and clock.
- **Lifecycle.**
  - A restart, crash or rebuild of the broker keeps the instance and its state, so the same key and pin stay; the reconciler rereads nothing.
  - A fully recreated broker is a new incarnation, and its certificate is read again on the same trust basis as the first time. With its state lost, that also means a new key and a new pin.
  - A new reconciler key (lost storage) is written to each broker's pin file before the next connection to that broker. An offline member gets it on its return.
  - Unenrolling a member deletes its pin from the journal and clears it from the client at once. A reconciler that starts without a member in its enrollment forgets that member's pin before it connects anywhere.
- **Cluster configuration.** A member whose broker the runtime runs names its `origin` and `epoch` only. `pins` there are rejected (`ValidateMemberBrokers`), because a second, operator-provided trust source would go stale. Everything else stays strictly validated. The primary member can omit its broker block. The managed reconciler discovers that broker's private NIC endpoint and verifies its certificate on the owned exchange volume. The primary uses the deployment UUID as its transport member in standalone mode and switches to the enrolled member ID on cluster admission. A runtime without managed member brokers still requires operator pins for explicitly declared peers (`Validate`).
- **Bootstrap and cutover of the primary broker.** A new primary starts with an empty trust set and publishes its certificate. The reconciler stages its pin and authenticates before starting controllers. During an existing deployment's handoff, the worker preserves the old policy and session before stopping the broker. It stages a temporary pin after both roles stop, then verifies a new mTLS session and the same policy revision. The successor replaces the temporary pin with its retained identity before opening the journal.

- **The internal issuer stays** for later consumers (ADR-041). Broker control does not use it, and the runtime does not open it. `brokercontrol.IssueMemberCredentials` remains, unused by the runtime.

## Alternatives considered

| Alternative | Finding |
| --- | --- |
| Internal control CA (ADR-041 stage 2) | The reconciler generates and ships the broker's private key. Leaves expire, so renewal, a restart per renewal and an overlap protocol are needed. Losing the CA invalidates every broker. The CA adds nothing the pinned Incus channel does not already prove. |
| Broker CSR signed by the control CA | Keeps the key in the broker, but still needs expiry, renewal and rotation, and the CSR travels the same file API channel that carries a pin. |
| Operator-provided certificates and pins | Manual work per member and per rotation; ruled out in ADR-041. |
| ECDSA P-256 self-signed certificates | ECDSA signatures are randomized, so the pin would change on every start unless the certificate were persisted separately; Ed25519 makes it a function of the key. |

## Consequences

- No credential in broker control expires; a clock skew or a stopped member cannot break or revive trust.
- The Incus API trust (the pinned cluster server certificate and the reconciler's Incus client certificate) is the root of broker control trust. Whoever can write a member broker's volumes through Incus can already replace the broker itself.
- Losing a broker's state volume is a new key: the reconciler accepts it only for a new incarnation. If the volume is lost but the instance kept, the old pin no longer matches and the member stays held. Recreating the broker resolves it.
- Rotating either key on purpose is "delete the key, recreate the broker" or "replace the reconciler key"; overlap windows are not needed because the pin file and the journal pin change atomically per broker.
