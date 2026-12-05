# Native OCI compatibility for sing-box

[ADR-016](../adr/016-sing-box.md) preserves the existing remote-egress client contract. A native OCI instance is a candidate for deployments whose network and credentials can be reproduced within the supported Incus interfaces. Validate each existing deployment in its private configuration repository before changing traffic.

## Verified capabilities

The disposable test used IncusOS Stable `202612010438`, Incus `7.7`, Linux `7.3.7-zabbly+`, amd64 and native ZFS. It imported the official sing-box v1.14.6 OCI index `sha256:c1e01e2d32bfae60218f9678e7367ed7f54a43f581d2414d0c5a2e9eb51fa838`. A separate OCI peer served a synthetic HTTP response. Both instances used an isolated private bridge with IPv4 routing and NAT disabled. The sing-box process ran in an unprivileged container with an isolated user namespace.

| Capability | Observed result |
| --- | --- |
| Native OCI and private networking | The pinned image started through the Incus API. Both instances received private IPv4 addresses through the native bridge. |
| Application-level forwarding | Authenticated HTTP and SOCKS5 requests to the proxy reached the private test peer. The anonymous HTTP request received a proxy authentication challenge. |
| File-based setup | The process read its configuration and synthetic credentials from a private file mounted read-only. The Incus volume file API populated it with mode `0600`. |
| TUN | The standard Incus `/dev/net/tun` device was sufficient for sing-box to create an interface with the requested address in its own network namespace. The default device and unprivileged container mode sufficed. |
| Namespace-local routing | An HTTP request to a synthetic destination on a route installed inside the application's own network namespace reached the separate private peer through TUN. IPv4 forwarding and NAT on the bridge stayed disabled. |

The tests cover the exercised transports and the stated storage and network setup. Public ingress, WAN forwarding, UDP/QUIC, production DNS and route behavior, external client interoperability, firewall redirection and real credential rotation require their own tests. The proxy config and credentials were disposable and remain outside public Git.

## Check the private deployment

1. Record each existing client protocol, auth method, DNS behavior, TCP/UDP needs, egress address, VM or hardware dependency, and endpoint consumers. Preserve those values in the private candidate configuration.
2. Use a digest-pinned native OCI instance on an administrator-managed network profile. Keep the candidate isolated while verifying outbound reachability and policies. Limit TUN access to deployments that actually use it. If the required platform behavior needs a host hook or privileged container, keep that deployment on its current supported platform.
3. Populate file-based configuration, keys and certificates through Incus's volume file API in a private custom volume. Keep the volume read-only in the application and verify ownership, permissions and rotation from a fresh start. The incus-ops `SecretBinding` contract injects environment values at launch. Applications that require files need separate private provisioning.
4. Verify the pinned image with disposable credentials and exercise equivalent clients and representative networks. Check protocol negotiation, login success and failure, public or private egress address as applicable, DNS leaks, IPv4/IPv6 behavior, required TCP and UDP flows, and application restart. Record the evidence before requesting cutover approval.

## Rollback criteria

Keep the existing deployment and its credentials available until cutover and verification are complete. Before any route or DNS change, record the old endpoint, routes, firewall rules and DNS TTL. If authentication, reachability, DNS or the expected egress address regresses, restore the previous routing and DNS and verify with the same client tests. Decommission only after the agreed observation window and separate approval.

- [Official sing-box OCI image](https://sing-box.sagernet.org/installation/docker/)
- [sing-box HTTP and SOCKS inbound](https://sing-box.sagernet.org/configuration/inbound/mixed/)
- [sing-box TUN settings](https://sing-box.sagernet.org/configuration/inbound/tun/)
- [Incus standard devices](https://linuxcontainers.org/incus/docs/main/reference/standard_devices/)
