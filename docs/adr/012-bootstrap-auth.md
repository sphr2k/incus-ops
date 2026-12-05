# ADR-012 — Lokaler Bootstrap und deklarative Management-Updates

**Status:** Als Zielarchitektur beschlossen. Umsetzung und Abnahme stehen in [Issue #75](https://github.com/sphr2k/incus-ops/issues/75).

Eine GitOps-Quelle beschreibt genau ein Incus-Projekt, dessen benötigte serverweite StoragePools, das Management-Deployment und die Workloads. `incus-ops bootstrap` läuft lokal gegen eine bereits vertrauenswürdig erreichbare Incus-API und konvergiert aus dem verifizierten Snapshot die Basis und das Management-Deployment. Nach bestätigter Bereitschaft übernimmt der laufende Reconciler als alleiniger Writer auch sein Management-Deployment. Unterbrechungen bei Bootstrap, Übergabe und Reconciler-Ersatz müssen über einen dauerhaften Checkpoint wiederaufnehmbar sein.

Der Reconciler erhält eine dedizierte native Identität mit den nötigen Projekt- und Serverrechten. Broker und Workloads erhalten keine Incus- oder Git-Zugangsdaten. Die Bootstrap-Konfiguration legt die privaten Credential-Quellen fest, etwa Doppler-Projekt, Config und Key pro benötigtem Zugang. Die Ressource `IncusOps` referenziert Reconciler und Broker als reguläre Instanzen sowie die Ziele für deren dauerhaft benötigte Credentials. Aus den Instanzreferenzen folgen Image und Storage für den Bootstrap.

Die bisherige manuelle Provisionierung bleibt als dokumentierter Betriebs- und Recovery-Pfad für die veröffentlichte Version erhalten. [Betriebsabnahme #16](https://github.com/sphr2k/incus-ops/issues/16) · [Bootstrap-Vertrag](../architecture/OPERATIONS.md#zielvertrag-für-lokalen-bootstrap-und-übergabe)
