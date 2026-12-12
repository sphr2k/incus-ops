# ADR-032 — Central material authority and member-local delivery

**Status:** Accepted and implemented. The credential cutover ([#461](https://github.com/sphr2k/incus-ops/pull/461)) moved provider credentials to the reconciler, which resolves material and pushes it to the broker of each instance's member ([#440](https://github.com/sphr2k/incus-ops/issues/440)); the brokers hold no provider credentials and the earlier broker-side provider resolution is removed ([#475](https://github.com/sphr2k/incus-ops/pull/475)). [#346](https://github.com/sphr2k/incus-ops/issues/346) records the decision.

**Implementation status (2026-12-11):** on a standalone deployment the reconciler is the material authority. It holds every provider credential, resolves workload material, DNS tokens and registry credentials itself, pushes workload material over the existing control connection and fences a start on the broker holding the issued generation ([#439](https://github.com/sphr2k/incus-ops/issues/439)). The broker takes no provider credential, serves only resident pushed material and no management credential; bootstrap stages every credential on the reconciler, and the management upgrade moves the credential volumes of existing deployments ([#440](https://github.com/sphr2k/incus-ops/issues/440), approved cutover). Still the target: the private mTLS endpoint in every topology, retiring the management Unix socket, and member-scoped dispatch on clusters. The certificate export volume and the broker's ignored credential arguments remain in the role layout until a later cleanup.

## Context

CertMagic runs in the reconciler and generates TLS private keys there. The broker owns Doppler and local-file resolution, while certificates reach the co-located broker through a mounted export volume. ADR-031 proposed an additional certificate pull path for remote brokers. Operating the same workload on a different member would change its certificate delivery path and the placement of provider authority.

The reconciler already holds broad Incus management privileges. Brokers still have a distinct purpose: they enforce local workload grants at member-local Unix sockets and can serve resident, usable material across a short control-plane interruption.

## Decision

- Run one active `reconcile` per deployment. It owns verified Git admission, native Incus operations, material authorization, Doppler and `localFile` resolution and refresh, purpose-scoped management credentials, and CertMagic issuance and renewal. Keep provider adapters and secret handling outside general planning and COSI state.
- Run one `broker` per enrolled workload member, including a standalone deployment's single member. It accepts and enforces member-scoped grants and serves pre-resolved workload values through its existing binding-specific Unix sockets. `init` retains startup and bounded Live materialization. The broker owns no provider credentials or native Incus write authority.
- The reconciler initiates all management communication through the broker's private, versioned **ConnectRPC over TCP with mTLS** endpoint in every topology. Push scoped material through a dedicated typed method on that same endpoint. Keep policy, status, readiness and receipt messages metadata-only. Retire the shared management Unix socket and certificate export mount at cutover.
- Persist the ACME account key and CertMagic's issued certificate/key state in reconciler-private retained storage. Push only the workload-authorized certificate projections, with chain and private key bound to one generation when both are granted. A broker keeps delivered bytes only in RAM. Its private durable state holds authorization metadata, including high-water and revocation evidence. Managed workload files use private volatile materialization.
- Broker readiness distinguishes listener, material and application state. Serve only usable material under the broker's current accepted grant. Preserve existing start/refresh claims and native apply fences. Reconnect or broker restart requires fresh session evidence and a matching material sync for missing data. The implementation contract sets the offline and rollback boundaries.

## Alternatives considered

| Alternative | Trade-off |
| --- | --- |
| Co-located export mount plus remote certificate RPC | Requires two certificate delivery paths and different provisioning by placement. |
| CertMagic on a designated broker | Preserves issuer separation from Git reconciliation but adds a privileged broker and a second distribution relationship for remote members. |
| Merge reconcile and broker into a single runtime role | Removes the local management protocol on one host. Multi-member workloads still require a local socket service on every other member. |

## Consequences

The reconciler becomes the concentrated trust boundary for provider credentials, ACME identity and TLS keys. A compromised broker can read the authorized bytes resident on its member. It receives only resolved workload material and its own transport identity, and has no access to the provider token or ACME account key. Each member can serve existing, usable grants during a short reconciler outage. A broker restart clears its material and needs an authenticated resync. Existing applications retain previously delivered bytes subject to their own lifecycle.

The [configuration delivery contract](../architecture/CONFIGURATION-DELIVERY.md#4-material-authority-and-broker) defines material identity, publication and expiry. The [cluster deployment contract](../architecture/CLUSTER-DEPLOYMENT.md#4-broker-control-and-member-scoped-security-state) defines member enrollment, transport and recovery. This ADR supersedes earlier provider ownership, export mount and management transport decisions in ADR-002, ADR-008, ADR-020, ADR-030 and ADR-031 where they conflict. The existing three roles, one native writer and native ownership fences remain in force. Persistent offline material caching from ADR-015 remains deferred. An incompatible trust or runtime cutover requires separate operator approval.
