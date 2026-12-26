# sesame-suite

Fernwartung für Rechner-Parks: ein versiegeltes Konfigurationspaket pro Maschine,
ein eingeschnittener Tunnel dorthin, und ein kleiner Dienst, der Aufträge verteilt.
Gebaut für Agenten, die auf fremden Rechnern arbeiten — Bild, 3D, Skripte — ohne dass
jemand Ports öffnet oder Passwörter verteilt.

## Aufbau

![Aufbau: Hub, Studio-Oberfläche und Worker](docs/aufbau.png)

Ein Hub verteilt die Arbeit, beliebig viele Worker holen sie ab. Pfade gehören dem
Gerät: ein Auftrag nennt Dateien beim Namen und Programme als Platzhalter — der
Worker setzt seinen eigenen Ort ein. Aktualisierungen laufen nur über den Hub, mit
Prüfsumme und Prozessor-Architektur vor dem Tausch. Die Grafik enthält bewusst keine
Adressen und keine Rechnernamen; die Quelle liegt als [SVG/HTML](docs/aufbau.html) daneben.

## Bausteine

| Ordner | Was es ist |
|---|---|
| [`sesame/`](sesame/) | Der Client: öffnet ein verschlüsseltes Bundle, baut den WireGuard-Tunnel (eigener Stack, kein Treiber nötig), meldet sich regelmäßig, arbeitet Aufträge ab. Ein Binary für Windows, macOS und Linux. |
| [`sesame-hub/`](sesame-hub/) | Der Verteiler: Adressplan, verschlüsselte Bundles pro Rechner, Auftragsliste, Tauschordner, Protokoll mit Zeitstempeln und ein Dashboard zum Klicken. |
| [`sesame-desktop/`](sesame-desktop/) | Fenster für Windows (Avalonia): Bundle wählen, verbinden, Werkzeuge verwalten, Protokoll lesen. Der Kern ist eingebettet — eine Datei genügt. |
| [`examples/web-chat/`](examples/web-chat/) | Beispielcode: ein Web-Chat mit Agenten-Anbindung, Auftragswerkzeug und Vorlagenverwaltung. Platzhalter überall, wo eine echte Installation Werte vorgibt. |

## Wie es zusammenarbeitet

1. Im Verteiler ein Rechner-Bundle erzeugen (versiegelt mit einer Passphrase, dazu ein
   Anmeldeschlüssel — das private Ende bleibt beim Betreiber).
2. Die Datei zum Rechner bringen, dort den Client starten: Tunnel auf, Herzschlag alle
   Minute, fertig. Was der Rechner kann (GPU, Werkzeuge, Pfade), meldet er selbst.
3. Aufträge gehen an den Verteiler und werden vom passenden Rechner abgeholt — nie direkt
   angesteuert. Ergebnisse landen im Tauschordner.

## Sicherheit in Kurzform

- Ein Bundle gehört genau einem Rechner. Die Passphrase entsiegelt es, der private
  Anmeldeschlüssel bleibt beim Betreiber.
- Der Tunnel leitet nur weiter, was im Bundle freigegeben ist (einzelne Adressen, kein
  ganzes Netz) — sonst greift der Tunnel unterwegs ins lokale Netz des Rechners.
- SSH auf einem Rechner ist Opt-in und wird dort erst nach ausdrücklicher Zustimmung
  eingerichtet.
- Kein Rechner bekommt einen Port nach außen; alles läuft über die Verbindung nach innen.

## Erste Schritte

```bash
# Verteiler
sesame-hub api --listen 0.0.0.0:8080 --config hub.json

# Bundle aus einer Router-Konfiguration erzeugen (ohne SSH: --no-ssh)
sesame-hub import --wg router.conf --name pc1 --config hub.json --out pc1.sesame

# Rechner
sesame up --config pc1.sesame --remember
sesame install --apply autostart --config pc1.sesame
sesame work --hub http://<HUB>:8080 --dir ./work --config pc1.sesame   # Aufträge annehmen
```

Die README in den einzelnen Ordnern beschreiben die Details. Lizenzen der Bausteine
stehen jeweils dort.
