# ADR-013 — Backup statt Clustering, HAOS unabhängig von Git und Secrets

**Status:** Accepted-for-design mit Proposed RPO/RTO.

**Entscheidung:** OS-Backup getrennt von Incus-Anwendungsdaten, HAOS native Backup plus VM/Volume-Export, Management-Journal und Credential-Recovery offsite. Local-only HAOS bootet ohne Doppler. Restore-Test vor K8s-Decommission.

**Alternativen:** Cluster/Ceph/NAS für HA (mehr Betrieb als Nutzen), nur lokale Snapshots (kein Schutz bei SSD-Ausfall), kein HAOS-VM-Backup (erhöht Wiederaufbauzeit).

**Folgen:** bewusst keine HA. RPO 24h/RTO einige Stunden sind Vorschläge, keine Messwerte. Offsite-Ziel und Backup-Tool noch festlegen; Verschlüsselung/Key-Recovery Pflicht.

---
