# incus-ops

incus-ops verwaltet deklarierte Ressourcen in Incus.

## Sprache des fachlichen Zielmodells

**Verwaltete Ressource**

Eine Ressource, deren gesamte deklarierbare Konfiguration incus-ops nach der Vorgabe in Git bestimmt. Das schließt die Korrektur manueller Abweichungen ein.

**Adoption**

Die automatische Übernahme einer bestehenden Ressource in die Verwaltung durch incus-ops ohne gesonderte manuelle Freigabe.

**Ressourcenidentität**

Die Kombination aus Verwaltungsbereich, Ressourcentyp und deklariertem Namen. Eine Neuerstellung unter demselben Namen im selben Bereich erhält die Identität, ein anderer Name in Git begründet eine neue Identität.

**Tracking-ID**

Das Kennzeichen, das auf die **Ressourcenidentität** einer Deklaration verweist. Eine mitkopierte Tracking-ID allein belegt keine Verwaltungszugehörigkeit.

**Inkarnation**

Das konkrete Incus-Objekt, das eine **Ressourcenidentität** verkörpert. Bei einer lokalen Umbenennung bleibt die Inkarnation erhalten. Kopieren und Neuerstellen erzeugen jeweils eine neue Inkarnation.

**Namenskonflikt**

Eine andere Ressource belegt den deklarierten Namen einer bereits eindeutig zugeordneten Ressource.

**Instanzname**

Der in Git deklarierte Name einer Instanz. Er ist innerhalb des Incus-Projekts eindeutig und Teil ihrer **Ressourcenidentität**.

**Git-Cache**

Die dauerhaft verfügbare lokale Kopie des zuletzt aus Git ermittelten Sollzustands. Sie wird auch bei unerreichbarem Incus aktualisiert.

**Zuletzt bekannter Sollzustand**

Die zuletzt erfolgreich aus Git ermittelten Vorgaben, auch wenn sie noch nie angewendet wurden. Bei Git-Ausfall bleiben sie für die **Reconciliation** maßgeblich. **Pruning** ruht.

**Betriebszustand**

Die Vorgabe für den Lauf einer Instanz. Running verlangt dauerhaft eine laufende Instanz, auch nach Absturz und Host-Neustart. Stopped verlangt eine gestoppte Instanz. Unmanaged lässt den laufenden Zustand offen und erlaubt einzeln gewählte Startanlässe.

**Autostart**

Automatischer Start einer Instanz beim Hochfahren des Hosts oder beim Start des Incus-Daemons.

**Automatischer Wiederanlauf**

Erneuter Start einer Instanz nach einem unerwarteten Prozessende.

**Selbstheilung**

Die automatische Wiederherstellung des in Git vorgegebenen Zustands nach einer Abweichung in Incus. Bei einem Git-Ausfall bleibt der zuletzt bekannte Sollzustand maßgeblich. Bei Verlust eines weiterhin deklarierten StorageVolumes umfasst sie die leere Neuerstellung und den erneuten Start einer Anwendung, die laufen soll.

**Pruning**

Das automatische Löschen einer dem eigenen Verwaltungsbereich eindeutig zugeordneten Ressource, deren **Ressourcenidentität** im aktuellen Sollzustand fehlt. Es setzt einen aktuell abrufbaren Git-Stand, eine aktive **globale Löschfreigabe**, die zuletzt erfolgreich angewendete **Löschrichtlinie** Delete und die vollständige Kenntnis der deklarierten Ressourcenidentitäten voraus.

**Globale Löschfreigabe**

Die für den gesamten Verwaltungsbereich geltende Erlaubnis zum **Pruning** (prune). Sie ist standardmäßig aktiv.

**Löschrichtlinie**

Die pro Ressource geltende Entscheidung über ihren Verbleib nach dem Entfernen aus dem Sollzustand (deletionPolicy). Eine Änderung wird erst mit erfolgreicher Anwendung auf die Ressource wirksam. Delete erlaubt **Pruning**, **Retain** erhält die Ressource. Für alle Ressourcentypen einschließlich persistenter Volumes gilt standardmäßig Delete.

**Retain**

Eine **Löschrichtlinie**, bei der die Ressource samt **Tracking-ID** erhalten bleibt. Die Verwaltung ruht, bis dieselbe **Ressourcenidentität** wieder deklariert wird.

**Reconciliation**

Der fortlaufende Abgleich des beobachteten Istzustands in Incus mit dem maßgeblichen Sollzustand und die Korrektur von Abweichungen. Nach einer Unterbrechung zählen die dann bestehenden Abweichungen. Überholte Änderungen werden nicht nachgeholt.

**Konvergenz**

Eine Ressource ist konvergiert, wenn ihre Identität feststeht und ihr beobachteter Zustand alle für sie geltenden Sollvorgaben erfüllt. Der Abschluss eines früheren Auftrags muss dafür nicht gesondert nachgewiesen werden.

**Gesundheit**

Die anhand der vorgesehenen Prüfungen beobachtete Betriebsfähigkeit einer Anwendung. Sie kann trotz **Konvergenz** beeinträchtigt sein.

**Wirksame Konfiguration**

Die Fassung der Konfiguration, die der aktuellen **Inkarnation** gemäß der vorgesehenen Art der Bereitstellung zur Verfügung steht. Bei einer erforderlichen Aktivierung durch Neustart zählt die beim Start übernommene Fassung.

**Unabhängige Konvergenz**

Jede **verwaltete Ressource** kann ihren Sollzustand erreichen und spätere Änderungen übernehmen, auch wenn die Anwendung einer Änderung an einer anderen Ressource scheitert. Das gilt auch bei einem eindeutig zuordenbaren Manifestfehler, sofern die betroffene Änderung keine notwendige Voraussetzung für die anderen Ressourcen ist.

**Management-Zugangsdaten**

Die Zugangsdaten, mit denen incus-ops selbst Incus, Git und externe Secret-Provider erreicht. Sie sind Bootstrap-Eingabe und kein Teil des Sollzustands. OpenTofu verwaltet sie an einem festen Ablageort ([ADR-044](docs/adr/044-management-credentials-bootstrap-input.md)).
