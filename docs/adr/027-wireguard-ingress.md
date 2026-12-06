# ADR-027 — WireGuard ingress

Status: Accepted

## Context

HTTP/3 requires an end-to-end UDP path from the public listener to the ingress
proxy. The tunnel must carry both TCP and UDP and run on Incus without a TUN
device or elevated network permissions.

## Decision

Use kernel WireGuard at the public edge and the userspace WireGuard and network
stack in wireproxy at the Incus connector. The edge uses destination and source
NAT to forward TCP and UDP to the connector. The connector keeps its WireGuard
session reachable from behind NAT using keepalives. It forwards both protocols
to the existing ingress proxy, where TLS and HTTP/3 terminate.

Use wireproxy's TCP server tunnel and carry a patch for the matching UDP server
tunnel. Reverse UDP keeps a separate local socket for each incoming flow and
expires inactive flows. The published connector tests the patch against a
pinned upstream revision with two WireGuard peers.

At the public edge, systemd-networkd configures the kernel interface and a
systemd service applies dedicated nftables rules in the host network
namespace. The initial deployment used a container network namespace. The
native configuration removes that runtime dependency and keeps forwarding
rules scoped to the ingress ports and peer interface. Persistent network and
service configuration survives immutable OS slot changes.

## Consequences

The tunnel carries UDP datagrams without retransmitting them over a reliable
stream. The ingress proxy sees the connector's source address. External client
addresses would require a separate design. Measure the effective MTU on the
target network before enabling public forwarding.

Deploy with immutable image digests. Site-specific routing, credentials,
listener addresses and rollback procedures belong in the deployment repository.
Verify both public HTTPS protocols after changing the forwarding path.
