#!/usr/bin/env python3
r"""studio_job.py - Auftrag an den Hub geben und Ergebnis abholen.

Warum es das gibt
-----------------
Der Chat auf dem NAS rechnet nicht selbst: ComfyUI steht auf dem GPU-Rechner, und
der holt sich Auftraege aus dem Hub. Dieses Skript macht aus einem Satz Beschreibung
einen Auftrag, wartet auf das Ergebnis und legt die Datei dort ab, wo der Chat sie
als Download-Karte zeigt. Damit ist der umstaendliche Weg (POST, pollen, GET) ein
Befehl - und niemand kommt auf die Idee, ComfyUI vom Container aus aufzurufen.

Seit der Ueberarbeitung koennen auch ROH-Auftraege (Befehle fuer eine Kiste) darueber
laufen (--command), nicht nur Bildvorlagen. Beides wartet auf DENSELBEN Weg: auf die
Einzelabfrage GET /job?id=. Frueher pollte das Skript /jobs?limit=5 und uebersah den
Auftrag, sobald fuenf juengere in die Liste rutschten - es wartete bis zum Zeitlimit,
obwohl der Job laengst fertig war. Genau das war das "er bekommt nicht mit, wenn ein
Job fertig ist".

Beispiele
---------
    python3 tools/studio_job.py --workflow foto \
        --prompt "a red ceramic cup on light wood, product photo" \
        --w 512 --h 512 --steps 12 --out /opt/studio/generated/<session>/tasse.png

    python3 tools/studio_job.py --title "BVHs hochladen" --tags pc1 \
        --shell powershell --command "..." --timeout 1200

Letzte Zeile ist JSON: {"ok": true, ...}
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

HUB = os.environ.get("STUDIO_HUB_PUBLIC") or os.environ.get("STUDIO_HUB_URL") or ""
if not HUB:
    sys.exit("HUB fehlt: STUDIO_HUB_URL oder STUDIO_HUB_PUBLIC setzen (Adresse aus der Installation).")


def api(path: str, payload=None, method: str | None = None, timeout: float = 30.0):
    url = HUB.rstrip("/") + path
    data = None
    headers = {}
    if payload is not None:
        data = json.dumps(payload).encode()
        headers["Content-Type"] = "application/json"
        method = method or "POST"
    req = urllib.request.Request(url, data=data, headers=headers, method=method or "GET")
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode())


def download(name: str, target: str) -> int:
    url = HUB.rstrip("/") + "/files/" + name
    os.makedirs(os.path.dirname(target) or ".", exist_ok=True)
    with urllib.request.urlopen(url, timeout=300) as resp, open(target, "wb") as out:
        total = 0
        while True:
            chunk = resp.read(1 << 16)
            if not chunk:
                break
            out.write(chunk)
            total += len(chunk)
    return total


def wait_for(job_id: str, deadline: float) -> dict:
    """Auf den Auftrag warten - IMMER nach ID fragen.

    GET /job?id= liefert genau diesen Auftrag. Die alte Listensicht (/jobs?limit=5)
    verlor ihn aus dem Fenster, sobald genug juengere Auftraege dazukamen; das
    Skript bemerkte die Fertigstellung dann nie.
    """
    status = "queued"
    while time.time() < deadline:
        time.sleep(3)
        try:
            me = api("/job?id=" + urllib.parse.quote(job_id))
        except urllib.error.HTTPError:
            continue          # (noch) nicht im Store
        except urllib.error.URLError:
            continue          # Hub kurz nicht erreichbar
        if not isinstance(me, dict) or me.get("id") != job_id:
            continue
        status = me.get("status", status)
        if status in ("done", "failed", "canceled"):
            return me
    return {"id": job_id, "status": status, "timeout": True}


def main() -> int:
    p = argparse.ArgumentParser(description="Auftrag an den Studio-Hub (Bildvorlage oder Roh-Befehl)")
    p.add_argument("--workflow", default="foto", help="Vorlagenname im Hub (Standard: foto)")
    p.add_argument("--prompt", default="")
    p.add_argument("--negative", default="")
    p.add_argument("--w", type=int, default=1024)
    p.add_argument("--h", type=int, default=1024)
    p.add_argument("--steps", type=int, default=25)
    p.add_argument("--seed", type=int, default=0)
    p.add_argument("--title", default="")
    p.add_argument("--out", default="", help="Zieldatei, am besten in generated/<sitzung>/")
    p.add_argument("--timeout", type=int, default=900)
    p.add_argument("--roles", default="gpu,comfyui",
                   help="benoetigte Rollen, kommagetrennt. Standard gpu,comfyui rechnet nur "
                        "auf Rechnern mit Grafikkarte; 'comfyui' erlaubt auch CPU-Rechner "
                        "(leichte Auftraege, nicht alle Vorlagen).")
    p.add_argument("--command", default="", help="Roh-Auftrag: auszufuehrender Befehl (statt --prompt)")
    p.add_argument("--shell", default="powershell", choices=["powershell", "cmd", "sh"],
                   help="Shell fuer --command (Standard: powershell)")
    p.add_argument("--tags", default="", help="Maschinen-Tags fuer --command, kommagetrennt (z.B. pc1)")
    p.add_argument("--list-workflows", action="store_true")
    a = p.parse_args()

    if a.list_workflows:
        print(json.dumps(api("/workflows"), indent=2))
        return 0
    raw = bool(a.command)
    if not raw and (not a.prompt or not a.out):
        p.error("--prompt und --out sind noetig (oder --command fuer einen Roh-Auftrag, "
                "oder --list-workflows)")

    if raw:
        job = {
            "title": a.title or a.command[:60],
            "command": a.command,
            "shell": a.shell,
            "tags": [t.strip() for t in a.tags.split(",") if t.strip()],
            "timeout_s": a.timeout,
        }
    else:
        job = {
            "title": a.title or a.prompt[:60],
            "workflow": a.workflow,
            "prompt": a.prompt,
            "negative": a.negative,
            "width": a.w,
            "height": a.h,
            "steps": a.steps,
            "roles": [r.strip() for r in a.roles.split(",") if r.strip()],
            "dir": "job-" + time.strftime("%H%M%S"),
            "timeout_s": a.timeout,
        }
        if a.seed:
            job["seed"] = a.seed

    try:
        created = api("/jobs", job)
    except urllib.error.URLError as e:
        print(json.dumps({"ok": False, "error": f"Hub nicht erreichbar: {e}"}))
        return 1
    # Der Hub antwortet mit dem Auftrag selbst (kein "ok"-Feld); ein Fehler
    # kommt als {"ok": false, "error": ...}.
    if not created.get("id"):
        print(json.dumps({"ok": False, "error": created.get("error", "Auftrag abgelehnt")}))
        return 1
    job_id = created["id"]

    me = wait_for(job_id, time.time() + a.timeout)
    status = me.get("status", "queued")
    if me.get("timeout"):
        print(json.dumps({"ok": False, "job": job_id, "error": f"Zeitlimit erreicht, Status {status}",
                          "hint": "Bleibt der Auftrag auf queued, fehlt der Worker "
                                  "(Desktop-App: 'Auftraege annehmen')."}))
        return 1
    if status != "done":
        print(json.dumps({"ok": False, "job": job_id, "error": me.get("error") or f"Auftrag {status}",
                          "output": (me.get("output") or "")[:800]}, indent=2))
        return 1

    out_text = (me.get("output") or "").strip()
    try:
        result = json.loads(out_text or "{}")
    except json.JSONDecodeError:
        result = {}

    if not a.out:
        # Roh-Auftrag ohne Zieldatei: Ergebnis melden, fertig.
        print(json.dumps({"ok": True, "job": job_id, "machine": me.get("machine"),
                          "exit": me.get("exit"), "elapsed_s": result.get("elapsed_s"),
                          "output": out_text[:800]}, indent=2))
        return 0

    # Der Worker meldet einen Windows-Pfad; basename kennt dort nur "\\".
    produced = os.path.basename(result.get("file", "").replace("\\", "/")) if result.get("file") else ""
    if not produced:
        # Ohne Ausgabename im Ergebnis: das Neueste aus dem Tauschordner nehmen.
        try:
            files = api("/files").get("files", [])
        except urllib.error.URLError:
            files = []
        if not files:
            print(json.dumps({"ok": False, "job": job_id,
                              "error": "Auftrag fertig, aber keine Datei im Tauschordner"}))
            return 1
        produced = sorted(files, key=lambda f: f.get("modified", ""))[-1]["name"]
    size = download(produced, a.out)
    print(json.dumps({"ok": True, "job": job_id, "file": a.out, "size_bytes": size,
                      "seed": result.get("seed"), "elapsed_s": result.get("elapsed_s"),
                      "workflow": a.workflow}, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
