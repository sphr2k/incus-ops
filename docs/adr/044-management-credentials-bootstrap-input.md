# ADR-044 — Management-Zugangsdaten sind Bootstrap-Eingabe

**Status** Akzeptiert am 15. Dezember 2026 zu [#384](https://github.com/sphr2k/incus-ops/issues/384). Das Vorbereitungs-Release ist in dem Pull Request umgesetzt, der diese Zeile trägt. Löst [ADR-040](040-management-configuration.md) ab. Grundlage ist das fachliche Zielmodell aus [ADR-043](043-resource-lifecycle.md) und dem [Glossar](../../GLOSSARY.md).

## Kontext

Der Reconciler braucht eigene Zugangsdaten: Zertifikat und Schlüssel für Incus, optional ein Git-Token und je externem Secret-Provider (Doppler) dessen Token. Heute nennt `IncusOps.spec.credentials` die ersten drei, `SecretProvider.spec.doppler.tokenRef` den Provider-Token. Jede Angabe zeigt auf einen `localFile`-Provider, den nur das Management nutzen darf (`reconcile-files`, `broker-files`). Admission leitet aus diesen Verweisen ab, welche Volumes geschützt sind. Der OpenTofu-Bootstrap (`incusops_bootstrap`) liest dasselbe Manifest, um zu wissen, wohin er die Dateien schreibt.

ADR-040 wollte die Verweise in eine eigene Kind `ManagementConfiguration` verlegen. Die Umsetzung in [#478](https://github.com/sphr2k/incus-ops/pull/478) brauchte Journal-Kompatibilität, ein zweites Identitätsschema und einen eigenen Übergang im Handoff. Das ist Zustand, den ADR-043 aus dem Reconciler entfernt.

Gemessen am Zielmodell sind diese Zugangsdaten keine **verwaltete Ressource**. Sie haben kein Incus-Objekt, keine **Ressourcenidentität**, keine Drift und kein Pruning. Ihre Werte können nicht aus Git oder dem Provider kommen, den sie erst aufschließen. Ihre Ablageorte könnten in Git stehen, doch der Reconciler kann sie nicht herstellen: Nur der Bootstrap legt die Dateien dort ab. Git würde damit etwas deklarieren, das sich nicht abgleichen lässt.

## Entscheidung

**Management-Zugangsdaten sind Bootstrap-Eingabe außerhalb des Sollzustands.** Kein Manifest nennt sie, weder eine eigene Kind noch `IncusOps`. `IncusOps.spec.credentials` und `SecretProvider.spec.doppler.tokenRef` entfallen. Die Kind `ManagementConfiguration` wird nicht eingeführt.

**OpenTofu ist ihr Eigentümer.** Eine neue Ressource `incusops_credentials` im OpenTofu-Provider deklariert sie im privaten Deployment-Repository:

```hcl
resource "incusops_credentials" "target" {
  endpoint = var.target.endpoint
  project  = var.target.project

  incus_client_certificate_file = var.files.client_cert
  incus_client_key_file         = var.files.client_key
  git_token_file                = var.files.git_token   # optional

  provider_token_files = {
    doppler       = var.files.doppler_monitoring
    doppler-infra = var.files.doppler_infra
  }

  depends_on = [incusops_bootstrap.target]
}
```

- Die Ressource liest Dateien auf dem Runner. Ihre Werte stehen nie in HCL, Plan oder State. Der State hält je Datei nur einen SHA-256.
- Der Plan zeigt eine Änderung, wenn ein Digest abweicht. Apply ersetzt die Datei im Volume über die Datei-API für Custom Volumes, die der Bootstrap schon heute nutzt, mit atomarem Rename.
- Ändern sich Zertifikat, Schlüssel oder Git-Token, startet Apply den Reconciler neu. Provider-Tokens liest der Reconciler bei jedem Abruf, sie brauchen keinen Neustart.
- Einen Handoff löst die Ressource nicht aus. Die Management-Identität aus [ADR-039](039-authored-management-identity.md) bleibt unberührt.

`incusops_bootstrap` bleibt eine einmalige Anlage. Er nimmt die Zugangsdaten nicht mehr selbst entgegen. Die erste Anlage legt das Volume an, `incusops_credentials` füllt es, danach startet der Reconciler.

**Der Ablageort ist fest.** Ein Volume `ops-credentials` enthält alle Management-Zugangsdaten. Nur der Reconciler bindet es ein, schreibgeschützt unter `/ops-credentials`:

```
ops-credentials
  incus-client.crt
  incus-client.key
  git-token              optional
  providers/<provider>   ein Token je Doppler-Provider, Dateiname = Provider-Name
```

Die Startargumente des Reconcilers zeigen fest auf diese Pfade. Seit dem Credential-Cutover bindet der Broker keine Zugangsdaten mehr ein, ein zweites Volume entfällt.

**Git deklariert den Provider, nicht seinen Token.**

```yaml
apiVersion: "incus-ops.io/v1alpha1"
kind: "SecretProvider"
metadata:
  name: "doppler"
spec:
  type: "doppler"
  doppler:
    project: "monitoring"
    config: "example"
```

Fehlt `providers/<provider>`, meldet der Provider den Fehler im Status. Ressourcen, die Material von ihm brauchen, warten. Unabhängige Ressourcen konvergieren weiter ([Unabhängige Konvergenz](043-resource-lifecycle.md#unabhängige-konvergenz)). Die Revision bleibt gültig. Die Reihenfolge von Git-Commit und OpenTofu-Apply ist damit beliebig.

**Die Vertrauensgrenze ist ein Namensraum.** Volumes mit dem Präfix `ops-` gehören incus-ops. Kein `Configuration`, `localFile`-Provider, DNS-Provider und keine Registry-Anmeldung darf ein `ops-`-Volume nennen. Admission prüft das ohne Zugriff auf Incus. Die Ableitung geschützter Volumes aus Verweisen entfällt. Provider-Tokens, Registry-Anmeldungen und DNS-Tokens bleiben zweckgebunden wie bisher. Ein `localFile`-Provider beschreibt nur noch Workload-Material.

ACME-CA und Konto-E-Mail bleiben Bootstrap-Argumente.

## Migration

Ein Release entfernt die alte Form. Danach lehnen Git-Admission, `incus-ops validate` und `render` eine Revision mit `IncusOps.spec.credentials`, `tokenRef` oder einem `localFile`-Provider auf ein `ops-`-Volume ab. Ein Lesepfad für die alte Form im Journal oder im Handoff-Plan entsteht nicht. [#486](https://github.com/sphr2k/incus-ops/issues/486) entfällt damit.

Der laufende Reconciler stagt einen Handoff nur für eine Revision, die er dekodiert (ADR-039). Er kann die Revision ohne alte Felder daher nicht selbst übergeben. **Bestehende Deployments wechseln über ein Vorbereitungs-Release** (Entscheidung vom 15. Dezember 2026, ersetzt den harten Schnitt vom 11. Dezember 2026):

1. Das Vorbereitungs-Release macht die alten Felder optional. Sein Handoff legt `ops-credentials` an, kopiert die Dateien von den bisher deklarierten Orten dorthin und stellt Mounts und Startargumente des Reconcilers auf die festen Pfade um.
2. Ein einziger Git-Commit hebt das Image auf das brechende Release und entfernt die alten Felder und die Provider `reconcile-files` und `broker-files`. Das Vorbereitungs-Release dekodiert diese Revision und übergibt sie mit dem normalen Handoff.
3. Das private Repository ersetzt die Umgebungsvariablen von `incusops_bootstrap` durch `incusops_credentials`. Der erste Apply findet die kopierten Dateien mit gleichem Digest vor und ändert nichts.

Ein Release lang sind beide Formen gültig. Es gibt keinen manuellen Schritt und keine Reihenfolge zweier Commits. Die alten Volumes `ops-reconcile-keys` und `ops-broker-keys` bleiben nach dem Wechsel ungenutzt liegen. Das brechende Release löscht sie.

**Bricht:** jede Git-Revision mit der alten Form, jede private Konfiguration mit Management-Providern vom Typ `localFile` und die Umgebungsvariablen `INCUS_OPS_*_FILE` des OpenTofu-Providers. Die Management-Identität ändert sich einmalig, weil die alten Felder aus der Eingabe entfallen.

## Folgen

- Manifeste enthalten keine Angaben zur eigenen Anbindung von incus-ops mehr.
- Rotation und neue Provider laufen über OpenTofu, ohne Handoff und ohne Git-Commit für den Token.
- Mehrere Doppler-Provider sind möglich. Heute kennt der OpenTofu-Provider nur einen Provider namens `doppler`.
- Ob eine Zugangsdatei fehlt, zeigt erst der laufende Reconciler, nicht `validate`. Der Status meldet es pro Provider.
- ADR-040 und der Branch `feat/384-management-configuration` sind Historie.

## Alternativen

- **Eigene Kind `ManagementConfiguration` (ADR-040).** Sie macht den Ablageort explizit, deklariert aber Bootstrap-Eingabe in Git. Jede Änderung daran bräuchte einen eigenen Handoff-Übergang, obwohl sich kein Incus-Objekt ändert.
- **Teil von `IncusOps`.** Das ist der heutige Stand mit kürzerer Syntax. Die Kopplung an die Management-Identität bleibt.
- **Ablageorte als Startargumente (`-provider-token <name>=<pfad>`).** Ein neuer Provider bräuchte dann neue Argumente und damit einen Handoff. Feste Pfade kommen ohne aus.
- **Zugangsdaten als Update von `incusops_bootstrap`.** Der Bootstrap ist bewusst eine einmalige Anlage mit `ForceNew`-Feldern. Eine eigene Ressource trennt Anlage und Rotation.
