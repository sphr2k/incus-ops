# Zentralisierte Deployment-Konfiguration

`platform.yaml` enthält nicht geheime Werte, die mehrere Ressourcen oder Konfigurationsdateien gemeinsam verwenden. Die Datei liegt direkt im konfigurierten Git-Quellverzeichnis des privaten Deployment-Repos. [Vollständiges Beispiel](../../projects/incus-ops/examples/platform-config/platform.yaml)

## Eigentümer der Werte

| Information | Ort |
| --- | --- |
| Gemeinsame Basisdomain oder gemeinsam verwendeter Poolname | `platform.yaml` |
| Abgeleitete Adresse | Template des Verbrauchers, z. B. `https://grafana.{{ .Platform.network.baseDomain }}` |
| Workload-spezifische Routen, Mounts, Limits und Image-Pins | Manifest oder Konfigurationsdatei des Workloads |
| Tokens, Passwörter und Schlüssel | Secret-Provider und die vorhandenen Secret-Referenzen |

Für einen neuen gemeinsamen Wert nach bestehenden Verbrauchern suchen und ihn unter einer fachlichen Gruppe wie `network` oder `storage` eintragen. Im Manifest bleibt sichtbar, welches Feld der Wert steuert. Lifecycles, Ownership und Abhängigkeiten ergeben sich weiterhin aus den Ressourcen.

## Vorlagen und Vorschau

Das Quellverzeichnis kann unveränderte Manifeste und Vorlagen mischen. Die Endungen `.yaml.gotmpl`, `.yml.gotmpl`, `.kyaml.gotmpl` und `.json.gotmpl` aktivieren Go-Templating für ganze Ressourcenmanifeste. `platform.yaml` ist eine optionale, einzelne YAML-Map und steht in Vorlagen als `.Platform` zur Verfügung. Zeichenketten als eigenständige YAML-Werte mit `quote` ausgeben. `json` kodiert auch Listen, Maps, Zahlen und Booleans als YAML-kompatible Werte. `get` liest Schlüssel mit Sonderzeichen, etwa `{{ get .Platform "app-name" | quote }}`.

`include` rendert eine Textdatei mit Endung `.gotmpl` aus derselben Quelle. Pfade sind relativ zum Quellverzeichnis. Eine Vorlage für Anwendungskonfiguration, deren Name auf `.yaml.gotmpl` oder eine andere Manifest-Endung endet, gehört unter `includes/`, damit sie nur als Einbindung gelesen wird. Für mehrzeilige Inhalte in YAML setzt `indent` den Einzug. Das [Caddy-Beispiel](../../projects/incus-ops/examples/platform-config/caddy.yaml.gotmpl) zeigt die Verwendung mit einer [eigenständigen Textvorlage](../../projects/incus-ops/examples/platform-config/includes/Caddyfile.gotmpl).

Die Vorlagen unterstützen Werteausdrücke und die dokumentierten Funktionen. `range` wiederholt einen Block je Eintrag einer Liste oder Map, auch mit Schleifenvariablen wie `{{ range $name, $item := .Platform.items }}`. `if`, `else if` und `else` wählen Blöcke aus. Blöcke lassen sich höchstens vier Ebenen tief schachteln. Jeder `range`-Block muss direkt Text oder einen Wert ausgeben, und jede Ausgabe zählt gegen das Render-Budget. `with`, `define`, `template`, `break`, `continue`, eigene Variablen und weitere Funktionen wie `printf` bleiben ausgeschlossen. Verschachtelte Einbindungen, Quelldaten, Expansion und die resultierenden Manifeste unterliegen Größen- und Tiefengrenzen. Umgebung, Uhrzeit, Credentials, Netzwerk und freie Dateizugriffe stehen bei der Auswertung außerhalb des Render-Kontexts. Für einen Platzhalter mit doppelten geschweiften Klammern, den erst die Anwendung auswertet, kann die Vorlage ihn als String ausgeben, z. B. `{{ "{{ .Runtime.value }}" }}`. Caddys `{env.CLOUDFLARE_DNS_TOKEN}` wird unverändert ausgegeben.

```sh
incus-ops reconcile validate -project demo projects/incus-ops/examples/platform-config
incus-ops reconcile render -project demo projects/incus-ops/examples/platform-config
```

Die Vorschau enthält die validierten Ressourcen als YAML-Stream. Sie ist für den lokalen Vergleich vor und nach einer Werteänderung gedacht und zeigt auch die konkreten Inhalte von `File`. Der Reconciler und Bootstrap prüfen dasselbe Ergebnis aus dem verifizierten Git-Snapshot. Eine fehlende Variable, ein Renderfehler oder ein ungültiges Ergebnis hält den Kandidaten inaktiv. Im Journal steht der validierte Desired State mit den fertigen Dateiinhalten. [Snapshot- und Ownership-Vertrag](RECONCILIATION.md)

## Schrittweise übernehmen

1. Zuerst eine Version von `incus-ops` einsetzen, die das Format versteht. Den vorhandenen Git-Snapshot für das Management-Upgrade im bisherigen Format belassen.
2. `platform.yaml` mit einem gemeinsamen Wert anlegen. Die Verbraucher einzeln auf `.gotmpl` umstellen und die alten Manifestdateien beim Umbenennen entfernen, damit jede Ressource eine Deklaration hat.
3. Den gerenderten Stand vor und nach der Umstellung vergleichen. Identisch gerenderte Spec-Felder benötigen keine Änderung an der Ressource. Eine geänderte Datei folgt den bestehenden Regeln für neue `File`-Revisionen. Poolnamen bleiben native Identitäten und unterliegen den vorhandenen Migrationsregeln. [Dateien und Storage](MANIFESTS.md#zielvertrag-für-mounts-und-dateien)
