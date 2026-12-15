# ADR-024 — Kairos-Host-Updates per freigegebenem OCI-Image

**Status:** Zielarchitektur beschlossen. Betriebsabnahme offen.

## Kontext

Der Standalone-Host aus [ADR-001](001-incusos.md) betreibt Incus direkt auf Debian mit Kairos. Kairos bootet ein unveränderliches Systemimage. Kernel, Betriebssystempakete und das auf dem Host installierte Incus werden gemeinsam im Image aktualisiert. Der persistente Mount für `/var/lib/incus` trägt den Incus-Zustand über Systemwechsel hinweg. [Kairos-Architektur](https://kairos.io/docs/v4.7.0/architecture/immutable/)

## Entscheidung

GitHub Actions baut und testet in einem Lauf beide Host-Images aus dem gemeinsamen Dockerfile: das XPS-Image (`kairos`, amd64 und arm64) und das Ingress-Image (`kairos-ingress`, amd64). Beide Targets erhalten dieselbe Run-ID als `candidate-<run>-<attempt>` und werden in GHCR veröffentlicht. Der OCI-Digest identifiziert jedes Image. Die SLSA-Build-Provenance belegt die Herkunft. Ein separater, bewusst ausgelöster Workflow verifiziert den Build-Nachweis beider Digests desselben Laufs und signiert je eine in-toto-Attestation als Deployment-Freigabe für den Standalone-Kanal. Eine Freigabe deckt damit beide Digests desselben Laufs ab. Der Verbraucher prüft beide Nachweise gegen den erwarteten Digest, die zugelassenen Workflow-Identitäten und die Freigabepolicy. Fehlende oder ungültige Nachweise sperren die Verwendung. [SLSA-Build-Provenance](https://slsa.dev/spec/v1.2/build-provenance) · [CI-Workflow und Nachweise](https://github.com/sphr2k/ci/pull/27)

Die Freigabe verwendet den bestehenden ci-Vertrag `kairos-deployment-approval-v1` unverändert. Ein Freigabelauf ruft ihn je Digest auf. Beide Freigaben teilen dadurch `approvalRun` und `sequence`. Der Freigabelauf prüft vorab, dass beide Provenance-Nachweise dieselbe Release-Run-Attempt nennen. Signer-Pins ändern sich nicht. `kairos-ingress-release.yml` bleibt als Übergang bestehen: es spiegelt nach jedem erfolgreichen Release-Lauf das Ingress-Candidate-Tag auf seine eigene Run-ID, weil der installierte Edge-Updater diese Läufe liest. Die Spiegelung baut nichts und wird entfernt, sobald der Edge den Updater mit `kairos-release.yml` führt.

Der öffentliche ISO-Workflow erzeugt aus demselben freigegebenen Image ein generisches Installationsmedium. Die Hostkonfiguration liegt für die Installation in einem ungelisteten GitHub Gist. Der lokale Bootstrap-Task im Deployment-Repo veröffentlicht die YAML, kürzt die revisionsgebundene Raw-URL mit da.gd und prüft, dass der Kurzlink exakt diese YAML ausliefert. Beim USB-Start lädt Kairos sie über `kairos.config_url`. Die Datenträgerauswahl bleibt manuell. Danach liegt die geprüfte Hostkonfiguration lokal unter `/oem`. [Kairos-Installation per URL](https://kairos.io/docs/v4.7.0/installation/automated/#via-config-url) · [GitHub Gists](https://docs.github.com/en/get-started/writing-on-github/editing-and-sharing-content-with-gists/creating-gists) · [da.gd-API](https://da.gd/help)

Auf einem installierten Host bereitet der Betreiber das Update im Wartungsfenster mit `kairos-agent upgrade` aus der geprüften GHCR-Referenz vor und löst den Neustart separat aus. Beim Neustart wird der vorbereitete Slot aktiv. Gist und Kurzlink gehören zum USB-Bootstrap. Standalone-Hosts können die Verifikation, Aktivierung und Boot-Prüfung mit einem explizit eingerichteten [systemd-Timer](../../projects/kairos/README.md#nightly-host-upgrades) automatisieren. Der Timer speichert einen begonnenen Versuch dauerhaft und sperrt weitere Versuche nach einem Fallback oder fehlgeschlagener Prüfung, bis der Betreiber den Zustand geprüft hat. [Kairos-Upgrade-Dokumentation](https://kairos.io/docs/v4.7.0/upgrade/manual/)

## Alternativen

- `unattended-upgrades` setzt ein beschreibbares laufendes Debian-System voraus. Kairos bezieht Paketänderungen aus dem gebauten Systemimage.
- Eine Neuinstallation vom ISO erfordert eine Datenträgerauswahl. Das ISO dient der Erstinstallation und Wiederherstellung.

## Folgen

Ein Release-Lauf und eine Freigabe für beide Digests verkleinern die Vertrauensfläche: Der Updater muss keine Image-Auswahl mehr treffen, und beide Hosts verwenden dieselbe geprüfte Herkunft. Ein Teilfehler beim Freigeben (XPS freigegeben, Ingress nicht) lässt eine Freigabe nur für ein Image zurück. Die Freigabe wird dann für denselben Lauf erneut ausgeführt.

Host-Updates haben einen eigenen Betriebsablauf. Der Incus-Reconciler verwaltet weiterhin Instanzen und deklarierte Incus-Ressourcen. Die Abnahme prüft den aktiven Systemstand, den persistenten Mount, den authentifizierten Incus-Zugriff und repräsentative Workload-Daten nach dem Neustart. Kairos kann den vorherigen System-Slot booten. Eine Rückkehr zum alten Incus-Stand braucht zusätzlich einen geprüften Umgang mit möglichen Änderungen am persistenten Zustand. Backups folgen [ADR-013](013-backup.md). [Kairos Boot Assessment](https://kairos.io/docs/v4.7.0/upgrade/boot_assessment/)

Der erste Betriebsnachweis erfolgt auf einem Testsystem. Ein automatischer Auslöser und automatische Neustarts sind eine eigene Betriebsentscheidung. Die Betriebsabnahme wird im privaten Deployment-Repository verfolgt. [Öffentliche Release-Integration](https://github.com/sphr2k/incus-ops/pull/168)
