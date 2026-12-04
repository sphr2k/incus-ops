# ADR-019 — Incus MCP behind a private management portal

Status: accepted direction; deferred, tunnel topology TBD.

## Decision
Evaluate https://github.com/nikitatsym/incus-mcp as a separate OCI workload, not a fourth incus-ops role. Use the existing Homelab MCP Portal as the authenticated consumer entry point; connect the backend through a dedicated or shared private tunnel after evaluating the existing portal architecture. No publicly reachable raw MCP or Incus management endpoint. Do not couple portal lifecycle to the old Kubernetes cluster.

## Evidence and boundaries
Upstream README documents `incus-mcp --http` with Streamable HTTP and explicitly no HTTP authentication, TLS client certificate auth to Incus, and grouped read/write/execute/delete/admin operations. Use a scoped dedicated TLS principal, not the documented Authentik password-grant path. Start with read-only operations enforced by the actual server-side authorization boundary, not just tool names or portal UI filtering; test that writes, exec and admin are denied. Incus restricted certificates may still allow writes within their projects; confirm a genuine read-only mechanism or block deployment until one exists. Portal user authentication and backend authorization are separate. Pin upstream release/digest, audit source and tool exposure; no vendoring/repackaging before upstream license is clarified (GitHub did not report one).

## Acceptance
Verify end-to-end Streamable HTTP through the portal, authorized user access, denied unauthenticated/direct access, private routing limited to declared upstream, negative mutation/exec tests, reconnect/reboot, credential rotation and sanitized status/metrics. Confirm old portal tunnel dependencies before cluster retirement. Tunnel implementation (Cloudflare Tunnel/private Gateway routing vs another existing private connector), ownership, DNS and deployment host remain TBD. No cloud resources or tunnels created by this ADR.

References: https://github.com/nikitatsym/incus-mcp ; https://linuxcontainers.org/incus/docs/main/authentication/
