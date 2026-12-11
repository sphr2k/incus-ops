# ADR-031 — Member-scoped placement and broker delivery on Incus clusters

**Status:** Proposed target architecture. [Epic #327](https://github.com/sphr2k/incus-ops/issues/327) owns implementation and acceptance. The single-member recovery mode in [#325](https://github.com/sphr2k/incus-ops/issues/325) is not multi-member support. This ADR does not authorize a live migration. Epic #327 is closed. Since [#498](https://github.com/sphr2k/incus-ops/issues/498) the runtime in cluster mode applies instances and local volumes on the member they are placed on; secret-bound launches and image-worker or private-registry imports on a member other than the original one stay held until [#499](https://github.com/sphr2k/incus-ops/issues/499) and [#500](https://github.com/sphr2k/incus-ops/issues/500), and adoption and journal recovery are refused in cluster mode. [#440](https://github.com/sphr2k/incus-ops/issues/440) owns the remaining wiring (verified against source on 2026-12-11).

## Context

An Incus cluster coordinates API state, not the contents of member-local pools. Instance names are project-wide; local custom volumes with the same pool and name can exist independently on multiple members. Untargeted instance creation and untargeted local volume creation do not make the same placement decision. AF_UNIX sockets are kernel-local even if their directory is on shared storage. A project may also span different CPU architectures. Allowing the existing writer to operate on an arbitrary cluster would conflate these boundaries with endpoint selection and weaken recovery and secret authorization.

## Decision

- **One reconciler and one authoritative journal per managed cluster/project**, with one active native writer. Keep Git admission, operation fencing and management handoff centralized. Deploy **one broker per enrolled workload member**. This changes role cardinality for cluster mode only; it does not add a per-workload sidecar or a second native writer.
- **Place explicitly per instance and declared local volume.** The TLS-pinned API endpoint is not placement and need not be the database leader. Initial support requires explicit placement even for stateless workloads; native automatic scheduling, shared pools, relocation and automatic failover are not part of this contract. State stays where it is unless an operator deliberately migrates it.
- **Make location and coverage first-class.** Keep project-wide instance identity and fence its observed location/incarnation. Include member identity in local-volume keys and operations. Missing coverage, an offline or replaced member, and an unexplained move are not evidence of deletion or permission to create elsewhere.
- **Reuse ConnectRPC over TCP with mTLS** on a private management network. Authenticate and authorize both the reconciler and the intended member broker. Keep policy, status and startup/refresh intents metadata-only. Use the same endpoint for a dedicated material push method as specified in [ADR-032](032-central-material-delivery.md). Preserve the existing narrow local Unix workload socket; the remote broker control endpoint is not a workload-facing credential service.
- **Partition broker policy and durable history by member and epoch.** A write on one member never authorizes a workload on another. An unavailable broker blocks bound starts, refresh and move completion on that member, but does not stop independent healthy members from reconciling. No implicit lease or retroactive revocation of material already delivered.
- **Stage reproducible artifacts where they are used.** Render non-secret configuration on demand on each member and select the verified init/image for that member's architecture. A local artifact can be rebuilt; a retained application volume cannot be treated the same way. Keep issuance and ACME account state centralized. The same material push delivers authorized workload secrets and certificate projections to all brokers.

[The cluster contract](../architecture/CLUSTER-DEPLOYMENT.md) defines placement, trust, migration and the limits of failure recovery. This extends ADR-003–006, ADR-008–012 and ADR-025. It extends ADR-030 cardinality for cluster mode. [ADR-032](032-central-material-delivery.md) supersedes the Unix management transport for all target topologies. Standalone and single-member recovery retain their existing placement limits.

## Alternatives

| Alternative | Why not |
| --- | --- |
| Use the API member or database leader for placement | Neither represents workload intent or local volume location; the leader can change without any workload moving. |
| Native automatic placement plus post-create discovery | Can separate an instance from its local data and makes recovery after an ambiguous create harder. Revisit for stateless workloads only after placement evidence is available. |
| One central broker with a network endpoint exposed to workloads | Replaces the mount capability with network identity and expands the secret-delivery surface. |
| Shared filesystem or socket forwarding | Shared files do not share AF_UNIX listeners. Forwarding would need a new authenticated delivery path and recreate a node-local service anyway. |
| One full reconciler per member | Competes for project-wide names, DNS, policy and verified Git activation unless a separate distributed coordination model is introduced. Not needed here. |

## Consequences

Members gain independent failure visibility and local secret delivery at the cost of more broker instances, explicit enrollment, certificates and per-member retained state. Supporting multiple members does not make the reconciler, Incus quorum or local storage highly available. The first release is intentionally conservative about unsupported operations. Upgrade and rollback evidence must include the same effective journal, broker histories, placement and readback, not just running containers.
