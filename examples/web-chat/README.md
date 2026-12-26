# Beispiel: Web-Chat mit Agenten-Anbindung

Ein kleiner Web-Chat, der einen Agenten vor eine Studio-Werkzeugkette stellt:
Bilder über eine Bild-API (ComfyUI-kompatibel), 3D-Aufbereitung, Dateiausgabe als
Download-Karten und eine Vorlagenverwaltung auf dem Verteiler (`sesame-hub`).

Als Beispiel gedacht: Es zeigt, wie Chat, Auftragsliste und Rechner-Park
zusammenspielen. Wo eine echte Installation Werte vorgibt, stehen Platzhalter
(`<ARBEITSORDNER>`, `<HUB>`, `<COMFY>`, `<FERNSTEUERUNG-LINK>`) oder Umgebungsvariablen.

## Aufbau

| Datei | Inhalt |
|---|---|
| `server.py` | Chat-Oberfläche, Sitzungen, Dateien, Brücke zum Agenten (`hermes chat`), Auftragswerkzeug, Vorlagen-Pflege |
| `static/` | Das Frontend (eine Seite, ohne Rahmenwerk) |
| `tools/` | Werkzeuge für den Agenten: Bild-Aufträge, Blender-Szenen, Mesh-Optimierung, Vorschauen, Auftragsreihenfolge |

## Umgebungsvariablen

| Variable | Bedeutung | Beispiel |
|---|---|---|
| `STUDIO_ROOT` | Arbeitsordner des Agenten | `/opt/studio` |
| `STUDIO_HERMES` | Pfad zum `hermes`-Kommandozeilenwerkzeug | `hermes` |
| `STUDIO_HERMES_URL` | Chat-Dienst für Bundle-Ausgabe (optional) | `http://127.0.0.1:8899` |
| `STUDIO_HUB_URL` / `STUDIO_HUB_PUBLIC` | Verteiler (intern / so, wie ihn Clients erreichen) | `http://<HUB>:7331` |
| `STUDIO_COMFY_URL` | Bild-API | `http://<COMFY>:8189` |
| `STUDIO_GPU_HOST` | Rechner mit der Bild-API (für den Betriebsbrief) | `GPU-RECHNER` |

## Starten

```bash
pip install fastapi uvicorn python-multipart
STUDIO_ROOT=./data python server.py
```

Der Chat lauscht dann auf Port 8899. Sitzungen, Uploads und Ergebnisse liegen unter
`STUDIO_ROOT`; Ergebnisse, die der Agent in `<STUDIO_ROOT>/generated/<sitzung>/` ablegt,
erscheinen automatisch als Download-Karte.

## Zwei Betriebsbriefe

`server.py` schreibt jedem Auftrag einen kurzen Brief voran — einmal für den Rechner mit
den Werkzeugen, einmal für den Container, in dem nur geplant wird. Die Abschnitte
„KEIN RECHNER VERFUEGBAR" und „VOR DEM START FRAGEN" sind der Kern des Beispiels: Der
Agent soll Rückfragen mit Optionen stellen und bei fehlender Hardware eine Anleitung
ausgeben, statt zu raten. Diese Texte sind bewusst ausformuliert — an sie gehört die
Passform jeder Installation.

## Hinweise

- Die Liste der erkannten Programme kommt vom Verteiler (`GET /tools`) und wird im
  Dashboard gepflegt; der Client meldet, was er findet.
- Aufträge laufen ausschließlich über die Auftragsliste des Verteilers (`tools/studio_job.py`
  als Komfortwerkzeug) — nie über eine direkte Verbindung zum GPU-Rechner.
- Die Rückfragen des Agenten werden im Frontend zu anklickbaren Optionen mit
  „Los gehts"-Knopf; der Senden-Knopf ist damit gekoppelt.
