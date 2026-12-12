# Kairos installation media

**Kairos OCI release** currently builds and smoke-tests amd64 via the pinned shared workflow. The local Incus Bake target declares both `linux/amd64` and `linux/arm64`; protected ARM64 CI and publication remain blocked on updating the shared workflow. This is not ARM64 build or boot evidence. The image is built with Debian, Kairos Core and the pinned Incus packages. It smoke-tests the archive and publishes the same tested digest to `ghcr.io/sphr2k/incus-ops/kairos` with build provenance. Update `KAIROS_VERSION` in the Dockerfile when changing the OS release. The separate in-toto approval is bound to the same image. [Release evidence contract](https://github.com/sphr2k/ci/blob/main/docs/evidence.md#kairos-deployment-approval-v1)

From the repository root, use `mise`, `uv`, and the repository owner's `gh` login on GitHub.com to approve a candidate.

```sh
mise run kairos:approve                       # Select a GHCR candidate, newest first
mise run kairos:approve -- "$digest"           # Use the exact sha256 digest from a release run
```

Selecting a candidate dispatches **Approve Kairos release** on `main`. Escape cancels the selection. The task waits for the run returned by GitHub and verifies that the approval attestation for the selected digest is readable in GHCR and references that run.

Run **Kairos install media** on `main` with the approved digest. For an image approved under the previous signer (`24d8a7b`), select `historical` explicitly. A failed verification never retries with a different media workflow. The public workflow verifies both attestations, builds the generic USB ISO from that OCI image, and uploads `kairos-debian13-incus-amd64` with `OCI_IMAGE` and `SHA256SUMS`. The `OCI_IMAGE` reference is also the digest-pinned `oci:` source for `kairos-agent upgrade`. [ADR-024](../../docs/adr/024-kairos-host-updates.md)

Copy [the cloud-config example](cloud-config.example.yaml) to a host configuration file that starts with `#cloud-config`. Set the hostname and SSH public key, and keep the persistent bind mount for `/var/lib/incus`. From the live USB boot menu, append `kairos.config_url=https://…/host.yaml` to fetch the YAML. The live installer needs network access before the fetch. The example uses explicit, manual disk selection. [Kairos boot configuration](https://kairos.io/docs/v4.7.0/installation/automated/#via-config-url) · [Manual installation](https://kairos.io/docs/v4.7.0/installation/manual/)

An HTTPS redirect can point to the raw YAML. Use a URL with a direct file response after the redirect and check that the final response starts with `#cloud-config`. If the installer persists `config_url` in `/oem`, keep the verified configuration locally for offline boots. With `poweroff: true`, remove the USB media after shutdown before booting from the installed disk. [Kairos configuration loader](https://github.com/kairos-io/kairos/blob/v4.7.0/sdk/collector/collector.go#L704-L752)

## Ingress host image

The `image` and `ingress` targets in [Docker Bake](docker-bake.hcl) share the Debian and Kairos Core base. The common base supplies nftables, jq, GitHub CLI, ORAS, and the complete OCI updater. The Ingress target uses that base directly. The Incus target adds Incus, WireGuard tools, Open vSwitch, OVN Host and OVN Central packages. `ovn-central` and `ovn-northd` are disabled in the image; activating Central is explicit host configuration, not a default on every member. APT architecture, the QEMU executable check and checksum-pinned verification tools follow the target architecture. The Ingress target remains AMD64-only. It checks the networkd executables and verifies that Podman and its Quadlet generator are absent. CI runs `nft --version` from the exact amd64 OCI archive before publishing it.

**Kairos Ingress OCI release** publishes to `ghcr.io/sphr2k/incus-ops/kairos-ingress` with build provenance. Use the same approval task and select the Ingress image explicitly.

```sh
mise run kairos:approve -- --image ingress
mise run kairos:approve -- --image ingress "$digest"
```

Use the approved Ingress reference by digest for Kairos upgrades on the Oracle host. Provision the networkd and nftables configuration through the deployment repository.

## Nightly host upgrades

The [systemd units and installer](upgrade/) use the same release policy for the XPS and Ingress. On an already running AMD64 or ARM64 Kairos Incus host (Ingress remains AMD64-only), run the installer as root with the approved digest that is currently booted in `COS_ACTIVE`.

```sh
sudo ./projects/kairos/upgrade/install.sh xps "$(hostname)" "$installed_digest"
sudo ./projects/kairos/upgrade/install.sh ingress "$(hostname)" "$installed_digest"
```

The installer pins the GitHub CLI and ORAS archives by SHA-256 and runs a read-only upgrade plan before enabling the timer. The candidate list comes from the 30 latest successful release runs on `main`. The timer resolves each candidate tag to an immutable digest and selects the highest verified approval sequence above the recorded one. Verification uses the profile's pinned build and approval identities over the same OCI digest. The public image and its OCI attestations are fetched without GitHub credentials. ORAS retrieves the exact manifest and referrer bytes. GitHub CLI checks each role against its pinned workflow and the hosted runner policy using local bundles. The approval run must match the signing invocation. Existing image-owned updaters keep their original policy until an approved image replaces them.

The timer starts at 03:00 Europe/Berlin without catching up missed runs. It stages the update and requests reboot only during 03:00–04:00. The persistent state under `/var/lib/kairos/upgrade` tracks the approved image, pending attempt and staged slot hash. After reboot, the boot check verifies the slot and image hash. On XPS it also waits for the previously running Incus instance identities on the persistent mount. On Ingress this check covers the host image and slot. The deployment verifies the native WireGuard service and public HTTP/2 and HTTP/3.

Kairos GRUB boot assessment selects the fallback on a failed boot that restarts before Kairos records boot success. A pending attempt blocks future automatic upgrades if the host falls back, the staged image does not match, or the post-boot check fails. For operator review, inspect `journalctl -u kairos-upgrade.service -u kairos-upgrade-boot-check.service` and the persistent state before retrying. Stopping `kairos-upgrade.timer` pauses scheduled checks. An interrupted or late staging operation can leave a prepared active image for the next reboot. [Kairos boot assessment](https://kairos.io/docs/v4.7.0/upgrade/boot_assessment/)

Both images ship the same updater, timer and boot check in the immutable
root. The installer configures the persistent host profile and initializes the
approved digest on a fresh machine. It enables the image-provided units after
a verified boot. For a host upgrading from the persistent installation, run
the same installer once after the first successful boot check to archive the
old copies and enable the units from the image. Existing approval and boot
state are preserved. XPS keeps its own release channel and signer pin.

An operator may request a single approved digest outside the normal window
using `kairos-upgrade --apply-until UNIX_DEADLINE DIGEST`. The deadline must
fall within the next hour. Both attestations, the installed slot and the
post-boot checks still apply. The nightly timer retains its usual schedule.

### Cluster update boundary

The `xps` profile names the existing Incus release/approval channel, not an
architecture: it accepts AMD64 and ARM64 without changing signer identities.
The updater checks that an approved digest contains the host's Linux platform
before recording initial state or staging a newer image. Until the shared
release workflow supports ARM64, existing AMD64-only candidates fail this gate
on ARM64; enabling the timer does not confer ARM64 release qualification.

This updater implements only the signed `standalone` approval channel. Before
staging and again before write/reboot it queries the local Incus API and
requires `environment.server_clustered` to be explicitly `false`. Clustered,
unreachable, or malformed responses fail closed. `--plan` remains read-only;
`--apply-until` is **not** a cluster bypass. Manual standalone updates retain
the exact digest, bounded deadline, attestations, slot hash and pending/boot
health evidence. Cluster updates require a separately reviewed coordinated
maintenance policy (quorum, member serialization, workload evacuation and
post-update readback); this change does not implement one. Existing pending
boot checks remain available for evidence and recovery, not further staging.

### Multiarch release trust transition

The Incus release, approval and AMD64 USB-media callers use the same reviewed
reusable CI revision. The image updater accepts that revision and the previous
Incus signer during migration. An already installed older updater does not
thereby acquire the new signer: operators must explicitly verify the new build
and approval against the reviewed workflow revision before the first upgrade.
Do not disable verification or claim that publishing a new image updates trust
on existing hosts. The previous signer remains accepted only for the existing
standalone release history; cluster maintenance remains blocked by this updater.

The shared Incus version is 7.7. Debian package build revisions are pinned
separately for AMD64 and ARM64 because the repository publishes architecture
builds at different timestamps. Both platform builds must pass before publishing
the common release index.
