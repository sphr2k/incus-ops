# Quellen und Evidenzgrenzen


Primärquellen, am 2026-12-04 geprüft (Online-Dokumentation bzw. main, nicht der auf dem reference host installierte Build):

- IncusOS [Grundlagen](https://linuxcontainers.org/incus-os/docs/main/), [Anforderungen](https://linuxcontainers.org/incus-os/docs/main/getting-started/requirements/), [Incus-Anwendung und Release Tracks](https://linuxcontainers.org/incus-os/docs/main/reference/applications/incus/), [Backup/Restore](https://linuxcontainers.org/incus-os/docs/main/reference/system/backup/).
- Incus [Instances](https://linuxcontainers.org/incus/docs/main/explanation/instances/), [Instance-Optionen](https://linuxcontainers.org/incus/docs/main/reference/instance_options/), [Disk Devices](https://linuxcontainers.org/incus/docs/main/reference/devices_disk/), [API Extensions](https://linuxcontainers.org/incus/docs/main/api-extensions/), [REST API](https://linuxcontainers.org/incus/docs/main/rest-api/), [Rebuild](https://linuxcontainers.org/incus/docs/main/howto/instances_manage/).
- Incus Source [shared/api/instance.go](https://github.com/lxc/incus/blob/main/shared/api/instance.go), [internal/server/device/disk.go](https://github.com/lxc/incus/blob/main/internal/server/device/disk.go).
- Incus [TLS-Authentifizierung](https://linuxcontainers.org/incus/docs/main/authentication/), [Autorisierung](https://linuxcontainers.org/incus/docs/main/authorization/), [Projektbeschränkungen](https://linuxcontainers.org/incus/docs/main/reference/projects/).
- COSI [Controller API](https://pkg.go.dev/github.com/cosi-project/runtime/pkg/controller).
- Doppler [Service Tokens](https://docs.doppler.com/docs/service-tokens), [Download API](https://docs.doppler.com/reference/secrets-download).
- Sicherheitsrelevant: [CVE-2026-130786](https://github.com/advisories/GHSA-62mw-4pw9-3hfc) — OCI/LXC Konfigurationsinjektion vor Incus 7.6.0 laut Advisory; Patchstatus des installierten Builds verifizieren (bei LTS ggf. Backport), nicht allein auf Versionsvergleich vertrauen.

Bestätigt: native OCI-Instanzen, `oci.entrypoint` als String-Override, Create/Put-Strukturen inklusive imperativem Restore-Feld, Custom-Volume-Subpaths und `security.shifted`, COSI QController/Backoff/Ownership der internen Outputs, Doppler config-scoped Token und selektiver Download. Nicht bestätigt: konkreter IncusOS-Build, exaktes OCI argv-Roundtrip-Verhalten, Socket-Isolation auf dem tatsächlichen ZFS/Kernel, API-Extensions für alle Ressourcen, Netzwerk/TPM/reference host-Konfiguration. Der Code und YAML in diesem Paket sind Spezifikationsbeispiele, keine ausgeführten oder gegen Incus validierten Programme.
