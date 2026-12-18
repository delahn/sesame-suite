# Hermes Studio — Werkzeuge

Alles hier ist für den Agenten gedacht, der im Studio-Chat läuft. Pfade sind absolut,
weil der Agent aus `<ARBEITSORDNER>` heraus arbeitet.

## Blender (3D)

```
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\blender.py ^
    --script C:\Pfad\job.py [--blend C:\Pfad\szene.blend] [--arg out=C:/AI/Studio/generated/<sid>/bild.png]
```

* Headless (`-b`), Skript läuft mit `bpy`; Parameter danach mit `--` als JSON, im Skript
  über `sys.argv[sys.argv.index("--")+1]` lesbar (siehe Beispiel).
* `--blend` lädt eine bestehende Datei, sonst startet eine leere Szene.
* Exit-Code 1 bei Python-Fehler (`--python-exit-code 1`) — Fehler also immer prüfen.
* Letzte Zeile ist JSON: `{"ok": true, "duration_s": 12.3}`.
* Beispiel: `tools\examples\lowpoly_scene.py` (baut Insel + Palme, rendert PNG, speichert .blend).

Typische Aufgaben:
| Ziel | API |
|---|---|
| Würfel/Kugel/Zylinder | `bpy.ops.mesh.primitive_*_add` |
| GLB importieren | `bpy.ops.import_scene.gltf(filepath=...)` |
| GLB/FBX/OBJ/STL exportieren | `bpy.ops.export_scene.gltf(filepath=..., export_format='GLB')` / `export_scene.fbx` / `wm.obj_export` / `wm.stl_export` |
| Material | Principled BSDF, `Base Color`, `Roughness`, `Metallic` |
| Render | `scene.render.engine='BLENDER_EEVEE_NEXT'` (schnell) oder `'CYCLES'` (schöner, langsamer), `scene.render.filepath`, `bpy.ops.render.render(write_still=True)` |
| Speichern | `bpy.ops.wm.save_as_mainfile(filepath=...)` |

EEVEE Next läuft hier auch headless. Für saubere Farben: `view_transform='Standard'`
(stilisiert) oder `'AgX'` (fotoreal).

## ComfyUI (Bilder, Bild→3D)

ComfyUI läuft als eigener Dienst auf `http://127.0.0.1:8189` (Easy-Install, alle Modelle aus
`F:\ComfyUI-Models`; nicht neu starten — eine andere Instanz kann zusätzlich auf 8188 laufen).

```
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\comfy.py models
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\comfy.py t2i --prompt "..." --out C:/AI/Studio/generated/<sid>/bild.png
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\comfy.py edit --image <pfad> --prompt "..." --out <pfad>
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\comfy.py run --workflow api.json --out <ordner>
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\comfy.py img23d --image <pfad> --out <pfad.glb>
```

Modelle liegen auf `F:\ComfyUI-Models` (qwen-image 2.1, FLUX.2-klein, TRELLIS2, Hi3D, Pixal3D).
Gespeicherte Workflows (UI-Format) liegen unter
`C:\AI\ComfyUI-Easy\ComfyUI-Easy-Install\ComfyUI\user\default\workflows\`.
Für `run` muss ein Workflow im **API-Format** vorliegen (ComfyUI → „Export (API)").

Jede Ausgabe zusätzlich nach `<ARBEITSORDNER>\generated\<sid>\` kopieren, sonst erscheint sie
nicht als Download im Chat.

### Bild -> 3D (zwei Pipelines, beide texturfaehig)

`img23d --pipeline <name>` schickt einen fertigen Graphen aus `<ARBEITSORDNER>\workflows\` an ComfyUI.
Standard ist `pixal3d`.

| `--pipeline` | Graph | Dauer (8 GB Quadro RTX 4000) | Ergebnis |
|---|---|---|---|
| `pixal3d` | `3d_pixal3d_trellis2_image_to_model.json` — Pixal3D-Grobform, TRELLIS.2-Texturstufe, UV-Unwrap, BaseColor/Metallic/Roughness/AO/Normal-Bakes | **~14 min** | 700k Dreiecke, **mit 4096er-Textur**, 51 MB |
| `direct3d` | `PixelArtistry_Direct3D_01_Default.json` — TRELLIS.2-Form → Direct3D-V3-Verfeinerung auf 1536³-SDF | Form ~35 min, **Textur scheitert hier** | 11,7 Mio. Dreiecke, untexturiert |
| `trellis` | alter handgebauter Graph (nur Form, untexturiert) | ~2 min | 1-2 Mio. Dreiecke |

Grenzen dieser GPU (Turing, SM 7.5) — nicht durch Einstellungen behebbar:

* **UltraTex-Textur laeuft nicht**: der Sparse-Triton-Kernel braucht 96 KB Shared Memory,
  SM 7.5 hat 64 KB (`OutOfResources: shared memory`). Der `direct3d`-Graph bricht deshalb in
  `UTXGenerateTextureViewsV23` ab; die verfeinerte Geometrie liegt aber als
  `output\Direct3D-V3\refined_1536_*.glb` vor. Textur ersatzweise in Blender backen
  (prozedural + Cycles) oder die modulare UltraTex-Kette mit `backend=dense_debug` testen.
* **VecShape** wird im `direct3d`-Graphen nicht mehr benutzt (Zweig entfernt, Modell fehlt).
* **WTiVo** ist ebenfalls entfernt: `insufficient VRAM for reduced graph + solver` bei
  7,6/8,0 GB, weil TRELLIS.2 5,4 GB haelt. Der Graph nutzt stattdessen „Remesh 2/2".

Beide Graphen sind API-Format und lassen sich mit `--set NODE.FELD=WERT` (wiederholbar)
im Detail steuern, z. B. `--set 288.value=2048` fuer eine kleinere Textur.

Aufraeumen/Vorschau wie gehabt: `optimize_glb.py` (Blender, decimieren) und
`preview_mesh.py` (Blender, Render).

## Motion Capture (FAB + RGB MoCap)

Beide Werkzeuge sind installiert und ueber einen Wrapper erreichbar:
`<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\mocap.py <befehl>`.
Jeder Befehl gibt eine JSON-Zeile aus, Fehler stehen in `logs\mocap.log`.

* **FAB** (`<FAB-ORDNER>`, eigenes venv, ~7 GB Gewichte in `~\.cache\fab`)
  schaetzt Koerper (2D/3D-Keypoints, SMPL-Mesh, Kontakte, G1-Roboterwinkel) aus **Bildern
  und Videos**.

      ... mocap.py fab      --input <bild-oder-ordner> --out <ordner> [--model fab-s|fab-l|fab-h]
      ... mocap.py fabvideo --video <clip.mp4> --out <clip.mp4> [--model fab-s]

  Ausgabe: `<name>_fab.pkl` (+ Vorschau-JPG), bei Video ein gerendertes MP4. `fab-s` ist
  das kleinste Modell und auf der 8-GB-GPU die sichere Wahl.

* **RGB MoCap** (`C:\AI\RGBMoCap`, eigenes Python, Modelle: ExMR, FlowHMR, GVHMR)
  macht aus einem Video eine **fertige Animation**: tracken -> 3D rekonstruieren ->
  Foot-Lock-Korrektur -> Export nach FBX/BVH/Blend.

      ... mocap.py capture  --video <clip.mp4> --project C:/AI/Studio/tmp/rgb_<sid> --out <ordner> --start 0 --end 5
      ... mocap.py export   --project <projekt> --out <ordner> --format bvh
      ... mocap.py retarget --project <projekt> --asset <charakter.fbx> --out <name.fbx>
      ... mocap.py preview  --project <projekt> --out <vorschau.mp4>

  `--start/--end` begrenzt den Clip (Sekunden) - bei langen Videos immer erst kurz testen.
  ExMR ist der Standard (schnell, Finger inklusive); FlowHMR ist langsamer und besser;
  GVHMR braucht `--no-htd`, weil `pvanet.pt` fehlt.

  Der FBX-Export ist **Skelett ohne Mesh**; `--mesh` (`--include-mesh`) akzeptiert diese
  Version nur zusammen mit `--fbx-profile ue5_mannequin`. Fuer eine Vorschau ist das nicht
  noetig: `toglb` baut aus den Knochen eine Stabfigur und rendert sie.

* **Nach Blender**: `... mocap.py toglb --fbx <datei.fbx> --out <ordner>` importiert die
  Animation, speichert `.blend`, exportiert `.glb` (mit Animation) und rendert ein Vorschau-PNG.

Lizenz-Hinweis: FAB-Gewichte und die RGB-MoCap-Modelle (ExMR/FlowHMR/GVHMR, SMPL/SMPL-X/MANO)
sind **nur fuer Forschung, Hobby und nicht-kommerziell** freigegeben. GEM-X waere die
lizenzfreundliche Alternative (in RGB MoCap waehlbar, hier nicht installiert).

## Studio-Scout (Recherche + Test, woechentlich)

Drei Teile: Sammler (ohne LLM), Stufe-1-Pruefer, Sandbox-Instanz. Der Hermes-Cronjob
**„Studio-Scout (Recherche + Test, woechentlich“** (Mo 8:00, Europe/Berlin) bewertet das
Digest, prueft Kandidaten und schreibt den Bericht.

```
# Kandidaten sammeln (GitHub, ComfyUI-Registry, Civitai SFW, HuggingFace, arXiv, Core-Releases)
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\scout.py [--days 14] [--max-items 90] [--dry-run]

# Stufe 1: Workflow-JSON gegen /object_info pruefen (Knoten + Modelldateien)
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\scout_check.py --workflow <pfad.json> [--url http://127.0.0.1:8199] [--json out.json]

# Stufe 2: zweite ComfyUI-Instanz fuer Tests (Produktiv-8189 bleibt unberuehrt)
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\scout_sandbox.py start [--cpu] [--port 8199]
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\scout_sandbox.py status|stop
```

* Sandbox = `scout\<datum>\sandbox` mit eigenen `custom_nodes`, `output`, `user`; Modelle werden
  nur ueber eine Kopie der `extra_model_paths.yaml` gelesen. Start ohne Custom Nodes (1087 Core-
  Knoten), Start CPU-only `--cpu` schont die 8 GB VRAM. Log: `sandbox\comfy.log`.
* **Kein `pip install` in die Sandbox** — sie laeuft mit `python_embeded`, das ist die
  Produktivumgebung. Nodes mit neuen Abhaengigkeiten gelten als „nicht getestet“.
* Rauschschwelle: Registry-Nodes nur mit ≥15 Downloads oder ≥3 Sternen, Civitai ab 10 Likes oder
  300 Downloads, HuggingFace ab Trending 15 / 20k Downloads / Tag `comfyui`. Senkt das Digest von
  ~380 auf ~130 Kandidaten pro zwei Wochen.
* Bereits vorgestellte Kandidaten: `scout\state.json` (Datum + Urteil) — der Sammler blendet sie
  aus, damit der Wochenbericht nur Neues zeigt. Rohabzug: `state\scout\last_gather.json`.
* Berichte: `scout\reports\<datum>.md`, Kurzindex: `scout\INDEX.md`.
* r/comfyui ist ueber die Reddit-API geblockt (403) — nur ueber Browser/Web-Suche erreichbar.
  arXiv weist eigene User-Agents mit RST ab; das Skript nutzt den Standard-Header und 3 Versuche.
* Cron-Wrapper: `%LOCALAPPDATA%\hermes\scripts\studio_scout.py` (ruft das venv-Skript auf,
  stdout wird als Kontext in den Prompt injiziert).

### News-Fenster im Web-Chat

Der Button **News** (Sidebar unten) oeffnet den Wochenbericht im Chat: Kopfzeilen-Karten,
Test-Bilder (Klick = Lightbox), die Kandidaten-Tabelle mit Urteil-Pills und der volle Bericht.
Ein Punkt am Button zeigt an, dass ein neuer Lauf da ist.

```
<ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\tools\scout_publish.py [--date 2026-12-09]
```

* Baut `static/news/` aus dem neuesten Bericht: `manifest.json`, `report.md`, `img/*`, `archiv/<datum>.md`.
  Das Frontend liest nur diese Dateien — **kein Serverneustart** noetig (Static-Mount, no-store).
* Wird vom Scout-Job als letzter Schritt aufgerufen; zusaetzlich laeuft `scout_publish.py`
  taeglich aus `cleanup.py` (4:00) als Netz, falls der Job einmal ohne Veroeffentlichung endet.
* Kopfzeilen (3 Karten) kommen aus dem Abschnitt „Drei Dinge“/„Top-Empfehlungen“, die Tabelle aus
  Abschnitt „Tabelle“, die Fehlerliste aus „gescheitert“. Aendert der Agent die Ueberschriften,
  greift der Parser auf „Top-Empfehlungen“ bzw. leere Listen zurueck.

## Aufraeumen

`<ARBEITSORDNER>\cleanup.py` loescht Uploads/Ergebnisse nach 7 Tagen, `tmp` nach 24 h und
haelt `generated` unter 5 GB. Laeuft taeglich per Hermes-Cronjob; manuell:

    <ARBEITSORDNER>\venv\Scripts\python.exe <ARBEITSORDNER>\cleanup.py

**Nicht parallel laufen lassen:** FAB und RGB MoCap belegen beide die ganze 8-GB-GPU
*und* mehrere GB System-RAM (FAB laedt ~7 GB Gewichte). Laufen beide gleichzeitig, bricht
RGB MoCap mit "available system memory is low" mitten in der HaMeR-Handphase ab
(gemessen: 13,4 GiB frei, davon 0,65 GiB Windows-Headroom). Immer nacheinander starten;
FAB braucht ~30-60 s, RGB MoCap ~2-4 min pro Sekunde Video.
