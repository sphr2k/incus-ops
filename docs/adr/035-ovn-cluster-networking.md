# ADR-035 — Declarative OVN workload networks on Incus clusters

> **Amendment 2026-12-12 ([#529](https://github.com/sphr2k/incus-ops/issues/529)):** OpenTofu provisions OVN networks too, including the logical workload networks. incus-ops has no `Network` kind; it attaches workloads to a native network named in `networkRef` after verifying it read-only. Where this ADR says incus-ops reconciles the logical network, read: OpenTofu provisions it ([ADR-006](006-ownership.md#amendment-2026-12-12-infrastructure-ownership-boundary)).

**Status:** Proposed. [#404](https://github.com/sphr2k/incus-ops/issues/404) tracks implementation and native cluster acceptance. The manifest API already describes OVN networks; that does not establish operational support across members.

## Context

An Incus cluster provides a common API, but a member-local bridge does not by itself provide a shared workload subnet across hosts. A native OVN network can give workloads on different members a common logical subnet and consistent address reservations, without requiring the operator to route each workload subnet between sites. Earlier work added `Network.spec.type: ovn`, `uplinkRef`, and `Instance.spec.networkRef`; the separate native OVN verification in [#101](https://github.com/sphr2k/incus-ops/issues/101) was not completed.

## Decision

- **Use native Incus networks and NICs.** A verified revision can declare a managed logical OVN `Network` with an explicit `uplinkRef`, and workloads attach via `networkRef`. An existing bridge or physical uplink in the default project can be referenced without taking ownership of it. Validate the reference and the intended project visibility at admission; verify the effective project, uplink and native attachment before treating dependent operations as ready. For a project-local network, require the applicable Incus project feature and uplink permissions. An unavailable or forbidden dependency must not trigger fallback to a different network.
- **Separate workload intent from site provisioning.** OpenTofu provisions the logical network; Incus-Ops reconciles the declared attachments. The operator owns the OVN databases and controllers, the usable Incus uplink, address pools, underlay, firewall policy and effective MTU. A private routed transport such as WireGuard can carry Geneve, but it does not supply a shared layer-2 uplink or guarantee an external gateway can move between sites. Do not infer egress failover from working inter-member traffic.
- **Introduce OVN additively.** Do not redesign management networking, change a project's network scope implicitly, replace an attached bridge or migrate existing workloads as part of creating a network. Keep explicit placement, observation and member-local storage boundaries from [ADR-031](031-incus-cluster-placement.md). Preserve project-wide network identity across reapply; do not make a WAN partition or an unreachable member evidence that a network or attachment needs replacement.
- **Prove the data plane separately.** Native readback establishes the intended network and NIC configuration, not workload connectivity. Use a disposable two-member Incus fixture to observe leases or reserved addresses, traffic in both directions, idempotent reapply, and behavior after link recovery. Keep native ACL authoring, live network migrations and uplink failover outside the initial support contract.

## Alternatives

- **Member-local bridges with routed subnets:** less infrastructure and a good fit when sites only need a few routed services. It does not provide a common virtual subnet and leaves per-site routing and addressing to the operator.
- **Provision OVN infrastructure from Incus-Ops:** reduces manual setup but couples the workload reconciler to host networking, firewalling and database lifecycle. Those resources have different owners and failure modes.
- **Convert all existing bridges at once:** unnecessary for proving cluster networking and puts existing management and applications on the critical path. Keep bridges and OVN networks side by side.

## Consequences

Workload networking can span members without making compute, storage, management or egress highly available. WAN latency, encapsulation overhead and partitions still matter. Reserved addresses do not provide migration or placement by themselves; persistent volume transfer and image availability for the target architecture remain separate concerns. Production enrollment, maintenance windows and cutover decisions belong to the deployment repository.
