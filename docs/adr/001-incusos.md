# ADR-001 — IncusOS als Single-Host-Appliance

**Status:** Accepted-for-design, hardware-gated.

**Kontext:** Kubernetes wird hauptsächlich für die eigene Plattform betrieben, die eigentlichen Dienste benötigen nur wenig lokale Infrastruktur. HAOS braucht VM, andere Dienste OCI/LXC. IncusOS bietet immutable/API-only Host.

**Entscheidung:** reference host mit IncusOS, lokaler Storage, kein Cluster. HAOS eigene VM; keine HA- oder Ceph-Konstruktion. Keine Host-Hooks oder eigene Pakete. Debian+Incus als bewusstes Fallback bei fehlender Hardware- oder API-Kompatibilität.

**Alternativen:** Raspberry Pi 4 (vorhanden, begrenzter RAM/ARM-Kompatibilität), klassisches Debian/Podman/libvirt (flexibel, mehr Host-Betrieb), erneutes Kubernetes (unnötig), HAOS bare metal (weniger universell).

**Folgen:** Hardware- und Feature-Gates, IncusOS Lifecycle beachten, externe Backups zwingend. Keine Verfügbarkeitsgarantie bei Hostdefekt. Kein Hardware-Neukauf bevor reference host getestet ist.
