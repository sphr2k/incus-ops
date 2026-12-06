# ADR-024 — Kairos-Host-Updates per freigegebenem OCI-Image

**Status:** Zielarchitektur beschlossen. Betriebsabnahme offen.

## Kontext

Der Standalone-Host aus [ADR-001](001-incusos.md) betreibt Incus direkt auf Debian mit Kairos. Kairos bootet ein unveränderliches Systemimage. Kernel, Betriebssystempakete und das auf dem Host installierte Incus werden gemeinsam im Image aktualisiert. Der persistente Mount für `/var/lib/incus` trägt den Incus-Zustand über Systemwechsel hinweg. [Kairos-Architektur](https://kairos.io/docs/v4.7.0/architecture/immutable/)

## Entscheidung

GitHub Actions baut und testet das amd64-Host-Image über den gemeinsamen Docker-Bake-Workflow und veröffentlicht das getestete Image in GHCR. Der OCI-Digest identifiziert das Release. Die SLSA-Build-Provenance belegt seine Herkunft. Ein separater, bewusst ausgelöster Workflow verifiziert den Build-Nachweis und signiert eine in-toto-Attestation als Deployment-Freigabe für denselben Digest und den Standalone-Kanal. Der Verbraucher prüft beide Nachweise gegen den erwarteten Digest, die zugelassenen Workflow-Identitäten und die Freigabepolicy. Fehlende oder ungültige Nachweise sperren die Verwendung. [SLSA-Build-Provenance](https://slsa.dev/spec/v1.2/build-provenance) · [CI-Workflow und Nachweise](https://github.com/sphr2k/ci/pull/27)

Das private Deployment-Repository kann aus diesem freigegebenen Image ein Installations-ISO mit seiner Cloud-Config erzeugen. Das fertige ISO liegt im privaten Workflow. Die Installationskonfiguration sieht eine manuelle Datenträgerauswahl vor. Auf einem installierten Host bereitet der Betreiber das Update im Wartungsfenster mit `kairos-agent upgrade` aus der geprüften OCI-Referenz vor und löst den Neustart separat aus. Beim Neustart wird der vorbereitete Slot aktiv. [Kairos-Upgrade-Dokumentation](https://kairos.io/docs/v4.7.0/upgrade/manual/)

## Alternativen

- `unattended-upgrades` setzt ein beschreibbares laufendes Debian-System voraus. Kairos bezieht Paketänderungen aus dem gebauten Systemimage.
- Eine Neuinstallation vom ISO erfordert eine Datenträgerauswahl. Das ISO dient der Erstinstallation und Wiederherstellung.

## Folgen

Host-Updates haben einen eigenen Betriebsablauf. Der Incus-Reconciler verwaltet weiterhin Instanzen und deklarierte Incus-Ressourcen. Die Abnahme prüft den aktiven Systemstand, den persistenten Mount, den authentifizierten Incus-Zugriff und repräsentative Workload-Daten nach dem Neustart. Kairos kann den vorherigen System-Slot booten. Eine Rückkehr zum alten Incus-Stand braucht zusätzlich einen geprüften Umgang mit möglichen Änderungen am persistenten Zustand. Backups folgen [ADR-013](013-backup.md). [Kairos Boot Assessment](https://kairos.io/docs/v4.7.0/upgrade/boot_assessment/)

Der erste Betriebsnachweis erfolgt auf einem Testsystem. Ein automatischer Auslöser und automatische Neustarts sind eine eigene Betriebsentscheidung. Die Betriebsabnahme wird im privaten Deployment-Repository verfolgt. [Öffentliche Release-Integration](https://github.com/sphr2k/incus-ops/pull/168)
