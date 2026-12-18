# sesame-desktop

Eine native Oberfläche für [sesame](https://github.com/delahn/sesame) — C# und Avalonia,
kein Browser, kein WebView.

Die App startet den Kern (`sesame ui`) als Kindprozess, liest dessen Adresse und Token und
spricht die JSON-API. Die Tunnel-Logik bleibt in Go; hier ist nur die Bedienung.

## Was sie kann

- Status in Klartext (verbunden / nicht verbunden, Adresse, seit wann, SSH-Zustand)
- Vier Schritte, der aktuelle ist markiert
- Bundle auswählen (Dateidialog, Übergabe an den Kern)
- Passphrase, merkbar im Geheimspeicher des Nutzers, Verbinden, Trennen
- Beim Anmelden starten: legt die geplante Aufgabe `sesame-app` an (Anmeldung,
  höchste Rechte — dort entfällt die Erhöhungsrückfrage)
- Aufträge annehmen: `sesame work` als Kindprozess mit gewähltem Arbeitsordner,
  seine Zeilen laufen mit ins Protokoll
- Protokoll des Dienstes live
- Werkzeuge: Scan und Installation laufen über dieselben Kern-Befehle wie im Terminal
- Zwei Versionsangaben, beide gelesen: die eigene aus der Assembly, die des Kerns
  aus `/api/state`

## Bauen

Zuerst den Kern platzieren — er wird eingebettet (`core/` liegt in `.gitignore`):

```bash
GOOS=windows GOARCH=amd64 go build -o core/sesame.exe ../sesame
```

Dann das Fenster:

```bash
dotnet publish -c Release -r win-x64 --self-contained true \
  -p:PublishSingleFile=true -p:IncludeNativeLibrariesForSelfExtract=true \
  -p:EnableCompressionInSingleFile=true -o out
```

Ergebnis: eine einzelne `sesame-desktop.exe` (rund 50 MB, .NET ist eingebettet).
Im Ausgabeordner gehören nur `.exe` und `.pdb` hin — eine daneben liegende DLL
heißt, die nativen Teile sind nicht eingepackt.

Eine `sesame.exe` neben der App wird nicht genutzt: der eingebettete Kern gewinnt.
Er wird beim ersten Start nach `%LOCALAPPDATA%\sesame\core\sesame-<version>.exe`
entpackt und danach weiterverwendet. Wer den Kern tauscht, ersetzt diese Datei
oder baut mit passendem `core/sesame.exe` neu. `CoreVersion` in `SesameHost.cs`
muss zur Version von `core/sesame.exe` passen — sie bestimmt den Dateinamen, und
ein schon entpackter Kern bleibt sonst unter seinem alten Namen liegen.

## Warum Administrator

Ein WireGuard-Adapter ist ein Netzwerkgerät; ohne erhöhte Rechte legt Windows ihn nicht an.
Das Manifest fordert `requireAdministrator`, damit der Kindprozess die Rechte erbt.
Der Doppelklick zeigt deshalb die Erhöhungsrückfrage; die Aufgabe „Beim Anmelden
starten“ erhöht still.

## Herkunft

Entstanden auf Wunsch: „das Programm soll eine reguläre GUI bekommen, so dass kein
Browser benötigt wird". Die Web-UI bleibt für Server ohne Desktop.
