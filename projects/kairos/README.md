# Kairos installation media

**Kairos OCI release** builds the amd64 Bake target with Debian, Kairos Core and the pinned Incus packages. It smoke-tests the archive and publishes the same tested digest to `ghcr.io/sphr2k/incus-ops/kairos` with build provenance. Update `KAIROS_VERSION` in the Dockerfile when changing the OS release. The separate in-toto approval is bound to the same image. [Release evidence contract](https://github.com/sphr2k/ci/blob/main/docs/evidence.md#kairos-deployment-approval-v1)

From the repository root, use `mise`, `uv`, and the repository owner's `gh` login on GitHub.com to approve a candidate.

```sh
mise run kairos:approve                       # Select a GHCR candidate, newest first
mise run kairos:approve -- "$digest"           # Use the exact sha256 digest from a release run
```

Selecting a candidate dispatches **Approve Kairos release** on `main`. Escape cancels the selection. The task waits for the run returned by GitHub and verifies that the approval attestation for the selected digest is readable in GHCR and references that run.

Run **Kairos install media** on `main` with the approved digest. The public workflow verifies both attestations, builds the generic USB ISO from that OCI image, and uploads `kairos-debian13-incus-amd64` with `OCI_IMAGE` and `SHA256SUMS`. The `OCI_IMAGE` reference is also the digest-pinned `oci:` source for `kairos-agent upgrade`. [ADR-024](../../docs/adr/024-kairos-host-updates.md)

Copy [the cloud-config example](cloud-config.example.yaml) to a host configuration file that starts with `#cloud-config`. Set the hostname and SSH public key, and keep the persistent bind mount for `/var/lib/incus`. From the live USB boot menu, append `kairos.config_url=https://…/host.yaml` to fetch the YAML. The live installer needs network access before the fetch. The example uses explicit, manual disk selection. [Kairos boot configuration](https://kairos.io/docs/v4.7.0/installation/automated/#via-config-url) · [Manual installation](https://kairos.io/docs/v4.7.0/installation/manual/)

An HTTPS redirect can point to the raw YAML. Use a URL with a direct file response after the redirect and check that the final response starts with `#cloud-config`. If the installer persists `config_url` in `/oem`, keep the verified configuration locally for offline boots. With `poweroff: true`, remove the USB media after shutdown before booting from the installed disk. [Kairos configuration loader](https://github.com/kairos-io/kairos/blob/v4.7.0/sdk/collector/collector.go#L704-L752)

## Ingress host image

The `image` and `ingress` targets in [Docker Bake](docker-bake.hcl) share the Debian and Kairos Core base. The Ingress target adds Podman and its systemd Quadlet generator. CI generates a service from a synthetic Quadlet during the build and runs `podman --version` from the exact amd64 OCI archive before publishing it.

**Kairos Ingress OCI release** publishes to `ghcr.io/sphr2k/incus-ops/kairos-ingress` with build provenance. Use the same approval task and select the Ingress image explicitly.

```sh
mise run kairos:approve -- --image ingress
mise run kairos:approve -- --image ingress "$digest"
```

Use the approved Ingress reference by digest for Kairos upgrades on the Oracle host. Provision the Asport Quadlet and any persistent container storage through the deployment configuration.
