# ADR-044 — Management-Zugangsdaten sind Bootstrap-Eingabe

**Status** Vorschlag vom 15. Dezember 2026 zu [#384](https://github.com/sphr2k/incus-ops/issues/384). Löst [ADR-040](040-management-configuration.md) ab. Grundlage ist das fachliche Zielmodell aus [ADR-043](043-resource-lifecycle.md) und dem [Glossar](../../GLOSSARY.md).

## Kontext

Der Reconciler braucht eigene Zugangsdaten: Zertifikat und Schlüssel für Incus, optional ein Git-Token und je externem Secret-Provider (Doppler) dessen Token. Heute nennt `IncusOps.spec.credentials` die ersten drei, `SecretProvider.spec.doppler.tokenRef` den Provider-Token. Jede Angabe zeigt auf einen `localFile`-Provider, den nur das Management nutzen darf. Admission leitet aus diesen Verweisen ab, welche Volumes geschützt sind.

ADR-040 wollte die Verweise in eine eigene Kind `ManagementConfiguration` verlegen. Die Umsetzung in [#478](https://github.com/sphr2k/incus-ops/pull/478) brauchte Journal-Kompatibilität, ein zweites Identitätsschema und einen eigenen Übergang im Handoff. Das ist Zustand, den ADR-043 aus dem Reconciler entfernt.

Gemessen am Zielmodell sind diese Zugangsdaten keine **verwaltete Ressource**. Sie haben kein Incus-Objekt, keine **Ressourcenidentität**, keine Drift und kein Pruning. Git kann sie nicht liefern, denn der Reconciler braucht sie, um Git und Incus überhaupt zu erreichen. Git deklariert heute nur den Ablageort einer Datei, die Bootstrap dorthin schreibt. Die Ablageorte für Incus und Git stehen zudem bereits in den Startargumenten des Reconcilers (`-client-cert`, `-client-key`, `-token-file`), und der Handoff übernimmt sie von der laufenden Rolle.

## Entscheidung

**Management-Zugangsdaten sind Bootstrap-Eingabe außerhalb des Sollzustands.** Kein Manifest nennt sie, weder eine eigene Kind noch `IncusOps`. `IncusOps.spec.credentials` und `SecretProvider.spec.doppler.tokenRef` entfallen. Die Kind `ManagementConfiguration` wird nicht eingeführt.

**Der Ablageort gehört zur Reconciler-Instanz.** Er ist eine dauerhafte Information an der Ressource im Sinne von ADR-043, nicht im Journal und nicht in Git. Jede Zugangsdatei liegt in einem Volume, das nur der Reconciler einbindet, schreibgeschützt unter `/ops-credentials/<volume>`. Ein Startargument nennt die Datei:

- `-client-cert`, `-client-key` und `-token-file` wie bisher,
- neu `-provider-token <provider>=<pfad>` je Doppler-Provider.

Bootstrap setzt diese Argumente aus seinen Eingaben (`--client-cert`, `--client-key`, `--token-file`, `--broker-token-file`). Der Handoff übernimmt sie unverändert von der laufenden Rolle. Sie zählen deshalb nicht zur Management-Identität aus [ADR-039](039-authored-management-identity.md).

**Git deklariert den Provider, nicht seinen Token.** Ein Doppler-`SecretProvider` nennt Projekt und Config. Fehlt dem Reconciler der Token eines deklarierten Providers, meldet der Provider den Fehler. Ressourcen, die Material von ihm brauchen, warten. Unabhängige Ressourcen konvergieren weiter ([Unabhängige Konvergenz](043-resource-lifecycle.md#unabhängige-konvergenz)). Die Revision bleibt gültig.

**Die Vertrauensgrenze ist ein Namensraum.** Volumes mit dem Präfix `ops-` gehören incus-ops. Kein `Configuration`, `localFile`-Provider, DNS-Provider und keine Registry-Anmeldung darf ein `ops-`-Volume nennen. Admission prüft das ohne Zugriff auf Incus. Die Ableitung geschützter Volumes aus Verweisen entfällt. Provider-Tokens, Registry-Anmeldungen und DNS-Tokens bleiben zweckgebunden wie bisher.

**Rotation und neue Provider laufen außerhalb von Git.** Eine Zugangsdatei wird im Volume über die Incus-Volume-API ersetzt. Ein neuer Doppler-Provider bekommt seinen Token über den Bootstrap- und Recovery-Pfad. Der Reconciler liest Provider-Tokens bei jedem Abruf neu. Eine Rotation braucht deshalb keinen Handoff. Zertifikat und Schlüssel für Incus und das Git-Token gelten ab dem nächsten Start des Reconcilers.

ACME-CA und Konto-E-Mail bleiben Bootstrap-Argumente.

## Migration

Ein Release entfernt die alte Form. Danach lehnen Git-Admission, `incus-ops validate` und `render` eine Revision mit `IncusOps.spec.credentials`, `tokenRef` oder einem `localFile`-Provider auf ein `ops-`-Volume ab. Ein Lesepfad für die alte Form im Journal oder im Handoff-Plan entsteht nicht. [#486](https://github.com/sphr2k/incus-ops/issues/486) entfällt damit.

Der laufende Reconciler stagt einen Handoff nur für eine Revision, die er dekodiert (ADR-039). Er kann die Revision ohne alte Felder daher nicht selbst übergeben. **Offen ist, wie bestehende Deployments wechseln:**

- **Vorbereitungs-Release (empfohlen).** Ein Release davor macht die alten Felder optional. Seine Handoffs schreiben `-provider-token` aus dem aktiven Manifest an die Rolle. Danach reicht ein Git-Commit, der das Image auf das brechende Release hebt und die alten Felder entfernt. Es gibt keinen manuellen Schritt und keine Reihenfolge zweier Commits. Das hebt die Entscheidung vom 11. Dezember 2026 für einen echten harten Schnitt auf: Ein Release lang sind beide Formen gültig.
- **Recovery-Pfad.** Das brechende Release kommt ohne Vorbereitung. Bestehende Deployments wechseln mit `incus-ops bootstrap` gegen die vorhandenen Volumes. Das ist ein Betreiberschritt, den die Projektregeln ausschließen.

**Bricht:** jede Git-Revision mit der alten Form und jede private Konfiguration, die Management-Provider vom Typ `localFile` deklariert. Die Management-Identität ändert sich einmalig, weil die alten Felder aus der Eingabe entfallen. Die Dateien in den Volumes behalten Ort und Inhalt.

## Folgen

- Manifeste enthalten keine Angaben zur eigenen Anbindung von incus-ops mehr. Die Management-Provider `reconcile-files` und `broker-files` verschwinden.
- `SecretProvider` beschreibt nur noch Quellen für Workload-Material.
- Ob eine Zugangsdatei fehlt, zeigt erst der laufende Reconciler, nicht `validate`. Der Status meldet es pro Provider.
- ADR-040 und der Branch `feat/384-management-configuration` sind Historie.

## Alternativen

- **Eigene Kind `ManagementConfiguration` (ADR-040).** Sie macht den Ablageort explizit, deklariert aber weiterhin Bootstrap-Eingabe in Git. Jede Änderung daran bräuchte einen eigenen Handoff-Übergang, obwohl sich kein Incus-Objekt ändert.
- **Teil von `IncusOps`.** Das ist der heutige Stand mit kürzerer Syntax. Die Zirkelfrage und die Kopplung an die Management-Identität bleiben.
