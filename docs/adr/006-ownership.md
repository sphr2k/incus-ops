# ADR-006 — Field Ownership, explizite Adoption und Retain-by-default

> Für Feldverantwortung, Adoption und Löschvorgaben gilt im Zielmodell [ADR-043](043-resource-lifecycle.md). Die folgende Entscheidung dokumentiert den bisherigen Stand.

**Status:** Proposed.

**Entscheidung:** Managed Config-Keys einzeln, Device-Name atomar, Profiles-Liste atomar. Merge Desired/LastApplied/Live, Preserve unowned fields, fresh GET/ETag, keine SSA-Emulation. Markierte Ressourcen nur mit passendem Journal/Identity; explizite Adoption. MVP Retain-only, Delete opt-in als separater Milestone. Persistente Daten niemals automatisch löschen. Kein Prune bei invalid/offline Git oder fehlender Inventarabdeckung.

**Alternativen:** Full Object Replacement (einfach, löscht manuelle/default Konfiguration); nur create/update ohne Drift (nicht GitOps); prune jedes im Git fehlende Objekt (inakzeptabel).

**Folgen:** Mehr Implementierung als simples API PUT. Konflikte blockieren, Status erklärt Ursachen. Sichere Teardown-/Revocation-Reihenfolge bei Bindings. Keine unkontrollierte Rootdisk- oder Pool-Löschung.

## Amendment 2026-12-12: infrastructure ownership boundary

Decided in [#529](https://github.com/sphr2k/incus-ops/issues/529). incus-ops owns workloads, not infrastructure. Projects, storage pools, networks (bridge and OVN, uplinks), network ACLs, profiles and cluster or server configuration are provisioned by OpenTofu with the `lxc/incus` provider in the private deployment repository. They change rarely, and a change such as a bridge-to-OVN migration is a one-off cutover with its own plan, not a state worth continuous reconciliation.

- incus-ops never creates, updates, adopts, marks or deletes these resources, and its manifests do not declare them: there are no `Project`, `StoragePool` or `Network` kinds. Instances, volumes and the cluster declaration reference pools and networks by native name, and the deployment's project is the project of its `IncusOps` resource. The reconciler verifies that they exist and are usable from the project, read-only, before a dependent write; there is no fallback to another resource.
- Removing the kinds changes the management identity once, because the role networks no longer belong to the authored management input. The change ships together with a digest change; if the handoff cannot take it, the deployment is bootstrapped again.
- incus-ops owns instances, custom volumes, configuration and file projections, secrets and material, certificates, the DNS records of published hostnames, ingress, the management roles, member brokers and cluster member enrollment markers.
- Ownership is split by resource kind. No native resource has two writers, and neither side adopts the other's resources.
- Owner markers that earlier releases wrote on projects, pools and networks carry no meaning; the OpenTofu import removes them.
