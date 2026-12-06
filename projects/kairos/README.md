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

The `image` and `ingress` targets in [Docker Bake](docker-bake.hcl) share the Debian and Kairos Core base. The Ingress target supplies nftables for native WireGuard forwarding and jq for the shared updater. It checks the networkd executables and verifies that Podman and its Quadlet generator are absent. CI runs `nft --version` from the exact amd64 OCI archive before publishing it.

**Kairos Ingress OCI release** publishes to `ghcr.io/sphr2k/incus-ops/kairos-ingress` with build provenance. Use the same approval task and select the Ingress image explicitly.

```sh
mise run kairos:approve -- --image ingress
mise run kairos:approve -- --image ingress "$digest"
```

Use the approved Ingress reference by digest for Kairos upgrades on the Oracle host. Provision the networkd and nftables configuration through the deployment repository.

## Nightly host upgrades

The [systemd units and installer](upgrade/) use the same release policy for the XPS and Ingress. On an already running AMD64 Kairos host, run the installer as root with the approved digest that is currently booted in `COS_ACTIVE`.

```sh
sudo ./projects/kairos/upgrade/install.sh xps "$(hostname)" "$installed_digest"
sudo ./projects/kairos/upgrade/install.sh ingress "$(hostname)" "$installed_digest"
```

The installer pins the Cosign binary by SHA-256 and runs a read-only upgrade plan before enabling the timer. The candidate list comes from the 30 latest successful release runs on `main`. The timer resolves each candidate tag to an immutable digest and selects the highest verified approval sequence above the recorded one. Verification uses the profile's pinned build and approval identities over the same OCI digest. The public image and its OCI attestations are fetched without GitHub credentials.

The timer starts at 03:00 Europe/Berlin without catching up missed runs. It stages the update and requests reboot only during 03:00–04:00. The persistent state under `/var/lib/kairos/upgrade` tracks the approved image, pending attempt and staged slot hash. After reboot, the boot check verifies the slot and image hash. On XPS it also waits for the previously running Incus instance identities on the persistent mount. On Ingress this check covers the host image and slot. The deployment verifies the native WireGuard service and public HTTP/2 and HTTP/3.

Kairos GRUB boot assessment selects the fallback on a failed boot that restarts before Kairos records boot success. A pending attempt blocks future automatic upgrades if the host falls back, the staged image does not match, or the post-boot check fails. For operator review, inspect `journalctl -u kairos-upgrade.service -u kairos-upgrade-boot-check.service` and the persistent state before retrying. Stopping `kairos-upgrade.timer` pauses scheduled checks. An interrupted or late staging operation can leave a prepared active image for the next reboot. [Kairos boot assessment](https://kairos.io/docs/v4.7.0/upgrade/boot_assessment/)

Both profiles install the same units and script. Keep the host profile,
approved digest, and upgrade state on the persistent mounts. A fresh host
must initialize its own approved digest before enabling the timer. A change
to the ingress workflow pin does not require updating the XPS host profile.
