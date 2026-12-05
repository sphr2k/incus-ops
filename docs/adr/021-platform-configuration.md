# ADR-021 — Deployment-Konfiguration aus dem Git-Snapshot rendern

**Status:** Accepted. [GitHub Issue #137](https://github.com/sphr2k/incus-ops/issues/137)

Gemeinsame Deployment-Werte müssen in nativen Ressourcenspezifikationen und im Inhalt unterschiedlicher Anwendungskonfigurationen nutzbar sein. Die Render-Stufe verwendet eine optionale `platform.yaml` und explizite Go-Templates aus derselben Quelle. Sie läuft vor strikter Ressourcenvalidierung und vor einer Aktivierung. Bootstrap, Betreiber-Vorschau und Reconciler nutzen denselben Verarbeitungspfad.

Die Wahl hält das Git-Quellverzeichnis direkt nutzbar, auch wenn bereits bestehende Manifeste schrittweise umgestellt werden. Helmfile würde ein Chart- und Release-Modell ergänzen. Ein separater CI-Renderer würde ein zusätzlich publiziertes Artefakt und dessen Herkunft in den Pull-Pfad einführen. Die integrierte Render-Stufe hält Vorlage, Werte und Ergebnis an einen Git-Snapshot gebunden.

Die Render-Auswertung erhält ausschließlich Quelldaten aus diesem Snapshot. Begrenzte Textinterpolation und Einbindungen liefern normale Incus-Manifeste für die bestehende Validierung, Ownership und Reconciliation. Broker, Secret-Auslieferung und Incus-API-Aufrufe bleiben hinter ihren bestehenden Grenzen. Das Journal speichert den gerenderten Desired State für Recovery. [Konfigurationsvertrag und Migration](../architecture/PLATFORM-CONFIGURATION.md)
