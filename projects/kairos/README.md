# Kairos installation media

**Kairos OCI release** builds the amd64 Bake target, runs the Incus CLI from the exported OCI archive, and publishes the tested digest to `ghcr.io/sphr2k/incus-ops/kairos` with build provenance. Update `KAIROS_VERSION` in the Dockerfile when changing the OS release. The repository owner can run **Approve Kairos release** on `main` with the digest shown in the release run. The separate in-toto approval is bound to the same image. An approved image can be used as the digest-pinned `oci:` source for `kairos-agent upgrade`. The private installation-media workflow uses the same approved OCI digest with a cloud-config supplied by its caller. [Release evidence contract](https://github.com/sphr2k/ci/blob/main/docs/evidence.md#kairos-deployment-approval-v1)

This Debian-based Kairos image is the installation medium for the deployment target in [ADR-001](../../docs/adr/001-incusos.md). Run **Kairos install media** in GitHub Actions and download the amd64 ISO and `SHA256SUMS`. The workflow builds Kairos Core with the pinned Zabbly Incus packages and checks for QEMU and the packaged Incus web UI. The UI is served by Incus after an HTTPS listener and a trusted client credential are configured. It uploads the generic ISO as a workflow artifact.

Copy [the cloud-config example](cloud-config.example.yaml) to a private file and set the hostname and SSH public key. Add machine-specific networking or storage configuration there. Keep the example's persistent bind mount for `/var/lib/incus` so Incus configuration, trust and instance data survive a reboot. Embed the file on the ISO locally using the [Kairos remastering format](https://kairos.io/docs/v4.7.0/installation/automated/#iso-remastering):

```sh
xorriso -indev generic.iso -outdev customized.iso \
  -map cloud-config.yaml /config.yaml -boot_image any replay -commit
```

The example keeps automatic installation disabled. The interactive wizard generates its own YAML; use the full private cloud-config with the [manual installer](https://kairos.io/docs/v4.7.0/installation/manual/). To deliberately use [unattended installation](https://kairos.io/docs/v4.7.0/installation/automated/), set `install.auto: true` and the explicit target device in the private file. The target will be erased when the installer boots. With `poweroff: true`, remove the USB media after shutdown before booting from the installed disk.
