# ADR-003 — Native Incus-Typen und Kubernetes-Konventionen, kein Compose

**Status:** Accepted-for-design; konsolidiert adr-native-manifests.md.

**Entscheidung:** Native Go Create/Put-Typen als Basis für explizit erlaubte Payloads. Envelope `apiVersion/kind/metadata/spec`; native Felder unter `spec.incus` (neuer Proposed Detailentscheid). `status` read-only erzeugt. YAML als Eingabeformat für Ressourcenmanifeste. Die lokale Validierung und der Reconciler rendern die geparsten Ressourcen über denselben Decoder intern nach KYAML und validieren das Ergebnis strikt. Strikte Versions- und Presence-Validierung. Kein Stack-/Pod-/CRD-Modell. `Instance`, `StorageVolume`, `SecretBinding` MVP. Native Profiles/Networks erst nach Bedarf. Direkte API-Adapter statt incus-compose Deployment Engine.

**Alternativen:** incus-compose (großes bestehendes Anwendungsökosystem, aber zusätzliche Übersetzung und Extensions für native VM-/Incus-Semantik); vollständig eigene High-Level DSL (Schema-Wartung und Feature-Lag); rohe Incus Preseed/API JSON (imperative Felder, kein Ownership-/Lifecycle-Modell).

**Folgen:** Eigene kleine versionierte API, Mapping-Tests und Upstream-Modulpinning. Keine blinde Durchreichung von `start`, `restore`, `disk_only`, etc. Compose-Importer später optional. Die Redaktion kann die Ressourcendateien als eingerücktes YAML pflegen. Die interne KYAML-Fassung macht Typen und Struktur vor der gemeinsamen Feldvalidierung explizit.
