# ADR-009 — Filesystem-Capability für Workload Identity

**Status:** Accepted-for-design, PoC-gated.

**Entscheidung:** Pro Workload ein eigener Unix-Socket, Broker mountet ganzes Custom Volume RW, Workload ausschließlich ihren isolierten Subpath RO. Identity aus Listener, nicht User-Claims; zufällige BindingID pro Inkarnation. Strict Permissions, UID/GID-Mapping, kein privileged Container. Fallback separate Volumes pro Workload; keine automatische Downgrade auf IP-Identity.

**Alternativen:** Netzwerk-IP + Anti-Spoofing (zusätzliche Netzwerkannahmen), SPIFFE/SPIRE (überdimensioniert für einen Host), per-workload mTLS/Token (Credential Bootstrap), Host Proxy Device (zusätzliche Host-/Proxy-Verwaltung), gemeinsame Socket-API mit caller ID (keine sichere Autorisierung).

**Folgen:** Mount-Isolation ist Sicherheitsgrenze, RO allein ist nicht hinreichend. Incus Source/Docs bestätigen Einzelmechanismen, nicht E2E. PoC auf tatsächlichem IncusOS/ZFS mit positiven und negativen Fällen ist Release-Gate. Workload kann ihre eigene Capability während Lifetime nutzen. Keine universelle Identity für VM- oder Multi-Host-Workloads.
