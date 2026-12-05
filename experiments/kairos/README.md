# Kairos installation media

This Debian-based Kairos image is the installation medium for the deployment target in [ADR-001](../../docs/adr/001-incusos.md). Run **Kairos install media** in GitHub Actions and download the amd64 ISO and `SHA256SUMS`. The workflow builds Kairos Core with the pinned Zabbly Incus packages and checks for QEMU and the packaged Incus web UI. The UI is served by Incus after an HTTPS listener and a trusted client credential are configured. It uploads the generic ISO as a workflow artifact.

Copy [the cloud-config example](cloud-config.example.yaml) to a private file and set the hostname and SSH public key. Add machine-specific networking or storage configuration there. Keep the example's persistent bind mount for `/var/lib/incus` so Incus configuration, trust and instance data survive a reboot. Embed the file on the ISO locally using the [Kairos remastering format](https://kairos.io/docs/v4.7.0/installation/automated/#iso-remastering):

```sh
xorriso -indev generic.iso -outdev customized.iso \
  -map cloud-config.yaml /config.yaml -boot_image any replay -commit
```

The example keeps automatic installation disabled. The interactive wizard generates its own YAML; use the full private cloud-config with the [manual installer](https://kairos.io/docs/v4.7.0/installation/manual/). To deliberately use [unattended installation](https://kairos.io/docs/v4.7.0/installation/automated/), set `install.auto: true` and the explicit target device in the private file. The target will be erased when the installer boots. With `poweroff: true`, remove the USB media after shutdown before booting from the installed disk.
