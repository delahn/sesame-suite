#!/usr/bin/env python3
"""
Hermes Studio — local web chat with an image/3D capable agent.

Backend:
  * serves the single-page chat UI
  * streams agent output from `hermes chat -q --format stream-json --resume <sid>`
  * uploads / downloads / generated-artifact discovery
  * status probe for ComfyUI and Blender

Run:  python server.py   (mit der Umgebung, in die das Beispiel installiert wird)
"""
from __future__ import annotations

import asyncio
import json
import math
import mimetypes
import os
import queue
import re
import secrets
import shutil
import subprocess
import sys
import threading
import time
import urllib.parse
import urllib.request
import uuid
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, AsyncIterator

import logging

import httpx
from fastapi import FastAPI, File, Form, HTTPException, UploadFile
from fastapi.responses import FileResponse, JSONResponse, StreamingResponse
from fastapi.staticfiles import StaticFiles

# ---------------------------------------------------------------- paths / cfg
ROOT = Path(os.environ.get("STUDIO_ROOT", r"<ARBEITSORDNER>"))
STATIC = ROOT / "static"
UPLOADS = ROOT / "uploads"
GENERATED = ROOT / "generated"
TMP = ROOT / "tmp"
STATE = ROOT / "state"
PROMPTS = STATE / "prompts"
SESSIONS_FILE = STATE / "sessions.json"
LOGS = ROOT / "logs"
for d in (STATIC, UPLOADS, GENERATED, TMP, STATE, PROMPTS, LOGS):
    d.mkdir(parents=True, exist_ok=True)

COMFY_OUTPUT = Path(os.environ.get("STUDIO_COMFY_OUTPUT", "output"))
COMFY_URL = os.environ.get("STUDIO_COMFY_URL", "http://127.0.0.1:8189")
BLENDER_EXE = Path(os.environ.get("STUDIO_BLENDER", r"C:\Program Files\Blender Foundation\Blender 5.3\blender.exe"))
HERMES_BIN = Path(os.environ.get("STUDIO_HERMES", shutil.which("hermes") or "hermes"))
PYTHON = ROOT / "venv" / "Scripts" / "python.exe"
ALLOWED_DL_ROOTS = [GENERATED.resolve(), UPLOADS.resolve(), COMFY_OUTPUT.resolve()]

HOST = os.environ.get("STUDIO_HOST", "0.0.0.0")
PORT = int(os.environ.get("STUDIO_PORT", "8899"))

app = FastAPI(title="Hermes Studio", docs_url=None, redoc_url=None)


@app.middleware("http")
async def no_cache_static(request, call_next):
    resp = await call_next(request)
    if (request.url.path.startswith("/static") or request.url.path == "/"
            or request.url.path.startswith("/api/progress")):
        resp.headers["Cache-Control"] = "no-store, max-age=0"
    return resp

# ---------------------------------------------------------------- session store
_lock = threading.Lock()


def _now() -> float:
    return time.time()


def load_db() -> dict:
    if SESSIONS_FILE.exists():
        try:
            return json.loads(SESSIONS_FILE.read_text(encoding="utf-8"))
        except Exception:
            return {"sessions": {}}
    return {"sessions": {}}


def save_db(db: dict) -> None:
    tmp = SESSIONS_FILE.with_suffix(".tmp")
    tmp.write_text(json.dumps(db, ensure_ascii=False, indent=1), encoding="utf-8")
    tmp.replace(SESSIONS_FILE)


DB = load_db()
# Nach einem Neustart laeuft garantiert kein Auftrag mehr: haengende busy-Flags aus
# einem abgebrochenen Turn wuerden die Sitzung sonst dauerhaft sperren (409).
if any(s.get("busy") for s in DB["sessions"].values()):
    for s in DB["sessions"].values():
        s["busy"] = False
    save_db(DB)


def new_session(title: str = "Neuer Chat") -> dict:
    sid = datetime.now().strftime("%Y%m%d-%H%M%S") + "-" + uuid.uuid4().hex[:4]
    s = {
        "id": sid,
        "title": title,
        "created": _now(),
        "updated": _now(),
        "hermes_session": None,
        "messages": [],
        "busy": False,
    }
    with _lock:
        DB["sessions"][sid] = s
        save_db(DB)
    return s


def get_session(sid: str) -> dict:
    s = DB["sessions"].get(sid)
    if not s:
        raise HTTPException(404, "Session nicht gefunden")
    return s


# ---------------------------------------------------------------- helpers
def human_size(n: int) -> str:
    for unit in ("B", "KB", "MB", "GB"):
        if n < 1024 or unit == "GB":
            return f"{n:.0f} {unit}" if unit == "B" else f"{n/1:.1f} {unit}".replace(".0 ", " ")
        n /= 1024.0
    return f"{n:.1f} GB"


def kind_of(p: Path) -> str:
    ext = p.suffix.lower()
    if ext in {".png", ".jpg", ".jpeg", ".webp", ".gif", ".bmp"}:
        return "image"
    if ext in {".mp4", ".webm", ".mov", ".mkv"}:
        return "video"
    if ext in {".glb", ".gltf", ".obj", ".fbx", ".stl", ".blend", ".ply", ".usdz"}:
        return "model"
    if ext in {".csv", ".json", ".txt", ".md", ".log", ".py", ".js", ".html"}:
        return "text"
    if ext in {".zip", ".7z"}:
        return "archive"
    return "file"


def file_record(p: Path) -> dict:
    st = p.stat()
    return {
        "name": p.name,
        "path": str(p),
        "size": st.st_size,
        "size_h": human_size(st.st_size),
        "mtime": st.st_mtime,
        "kind": kind_of(p),
        "url": "/api/file?path=" + str(p).replace("\\", "/"),
        "download": "/api/file?download=1&path=" + str(p).replace("\\", "/"),
    }


def safe_dl_path(raw: str) -> Path:
    p = Path(raw).resolve()
    if not any(str(p).startswith(str(r)) for r in ALLOWED_DL_ROOTS):
        raise HTTPException(403, "Pfad nicht erlaubt")
    if not p.is_file():
        raise HTTPException(404, "Datei nicht gefunden")
    return p


def scan_files(roots: list[Path], newer_than: float | None = None, limit: int = 400) -> list[dict]:
    out: list[dict] = []
    for root in roots:
        if not root.exists():
            continue
        for p in root.rglob("*"):
            try:
                if not p.is_file() or p.name.endswith((".blend1", ".blend2")):
                    continue
                st = p.stat()
                if newer_than is not None and st.st_mtime < newer_than:
                    continue
                out.append(file_record(p))
            except OSError:
                continue
    out.sort(key=lambda r: r["mtime"], reverse=True)
    return out[:limit]


# ---------------------------------------------------------------- status
_status_cache: dict[str, Any] = {"blender": None, "comfy": None, "at": 0}


def probe_comfy() -> dict:
    try:
        with httpx.Client(timeout=2.0) as c:
            r = c.get(COMFY_URL + "/system_stats")
            r.raise_for_status()
            d = r.json()
            return {"online": True, "version": d.get("system", {}).get("comfyui_version", "?")}
    except Exception as e:  # noqa: BLE001
        return {"online": False, "error": str(e)[:120]}


def probe_blender() -> dict:
    if not BLENDER_EXE.exists():
        return {"online": False, "error": "nicht installiert"}
    try:
        r = subprocess.run([str(BLENDER_EXE), "--version"], capture_output=True, text=True, timeout=20)
        m = re.search(r"Blender\s+([\d.]+)", r.stdout + r.stderr)
        return {"online": True, "version": m.group(1) if m else "?"}
    except Exception as e:  # noqa: BLE001
        return {"online": False, "error": str(e)[:120]}


@app.get("/api/status")
def api_status() -> dict:
    now = _now()
    if now - _status_cache["at"] > 15:
        _status_cache.update(comfy=probe_comfy(), blender=probe_blender(), at=now)
    du = shutil.disk_usage(str(ROOT))
    return {
        "comfy": _status_cache["comfy"],
        "blender": _status_cache["blender"],
        "disk": {"free": du.free, "free_h": human_size(du.free), "total_h": human_size(du.total)},
        "lan_ip": lan_ip(),
        "port": PORT,
    }


def lan_ip() -> str:
    try:
        import socket

        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.connect(("192.0.2.1", 80))  # TEST-Netz, wird nie geroutet
        ip = s.getsockname()[0]
        s.close()
        return ip
    except Exception:  # noqa: BLE001
        return "127.0.0.1"


# ---------------------------------------------------------------- sessions API
@app.post("/api/client")
async def api_client(
    name: str = Form(...),
    role: str = Form(""),
    passphrase: str = Form(""),
    only: str = Form(""),
    ssh: str = Form(""),
    conf: UploadFile = File(...),
) -> JSONResponse:
    """Nimmt eine Fritzbox-Config, gibt Bundle + Schluessel zurueck."""
    safe = re.sub(r"[^A-Za-z0-9._-]", "-", name).strip("-")[:40]
    if not safe:
        raise HTTPException(400, "Name fehlt")
    # SSH ist bewusst Opt-in: ohne Haken bekommt das Bundle keinen Zugang und
    # der Client richtet nichts ein.
    ssh_on = str(ssh).strip().lower() in ("on", "true", "1", "yes")
    generated = ""
    if not passphrase.strip():
        # Ohne Eingabe erzeugt der Hub eine Passphrase und zeigt sie genau einmal
        # an — der Nutzer notiert sie, gespeichert wird sie nirgends.
        alphabet = "ABCDEFGHJKMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"
        passphrase = "-".join(
            "".join(secrets.choice(alphabet) for _ in range(4)) for _ in range(4))
        generated = passphrase
    elif len(passphrase) < 8:
        raise HTTPException(400, "Passphrase braucht mindestens 8 Zeichen")
    raw = (await conf.read()).decode("utf-8", "replace").lstrip("\ufeff")
    if "[Interface]" not in raw or "PrivateKey" not in raw:
        raise HTTPException(400, "Das sieht nicht nach einer WireGuard-Config aus")
    outdir = Path(os.environ.get("STUDIO_CLIENTS", "/out"))
    outdir.mkdir(parents=True, exist_ok=True)
    tmp = outdir / (safe + ".conf")
    tmp.write_text(raw, encoding="utf-8")
    env = dict(os.environ, SESAME_SEAL_PASSPHRASE=passphrase)
    keydir = Path(os.environ.get("STUDIO_KEYS", "/keys"))
    keydir.mkdir(parents=True, exist_ok=True)
    cmd = [os.environ.get("STUDIO_SESAME_HUB", "/opt/bin/sesame-hub"), "import",
           "--wg", str(tmp), "--name", safe,
           "--config", os.environ.get("STUDIO_HUB_JSON", "/data/hub.json"),
           "--out", str(outdir / (safe + ".sesame")),
           "--identity-out", str(keydir / (safe + "_ed25519"))]
    if role.strip():
        cmd += ["--role", role.strip()]
    # Ziel-Adressen: ohne Vorgabe nur der Hub. Das Bundle wuerde sonst die
    # AllowedIPs des Routers uebernehmen (/24) und unterwegs das Heimnetz
    # entfuehren — verstecktes Feld darf keine leere Vorgabe bedeuten.
    only_used = only.strip()
    if not only_used:
        host = urllib.parse.urlparse(os.environ.get("STUDIO_HUB_PUBLIC", "")).hostname
        if not host:
            raise HTTPException(500, "STUDIO_HUB_PUBLIC fehlt - Ziel-Scope laesst sich nicht ableiten")
        only_used = host + "/32"
    cmd += ["--only", only_used]
    if not ssh_on:
        cmd += ["--no-ssh"]
    # Adresse, unter der der Client den Hub erreicht - nicht die interne
    # Container-Adresse: das Bundle wandert auf einen fremden Rechner.
    hub_public = os.environ.get("STUDIO_HUB_PUBLIC", "").strip()
    if hub_public:
        cmd += ["--hub", hub_public]
    proc = await asyncio.create_subprocess_exec(
        *cmd, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    out, _ = await proc.communicate()
    tmp.unlink(missing_ok=True)
    text = out.decode("utf-8", "replace")
    if proc.returncode != 0:
        raise HTTPException(500, "import fehlgeschlagen: " + text[-400:])
    pub = ""
    pubfile = keydir / (safe + "_ed25519.pub")
    if ssh_on and pubfile.exists():
        pub = pubfile.read_text(encoding="utf-8").strip()
        try:
            os.chmod(pubfile.with_name(safe + "_ed25519"), 0o600)
        except OSError:
            pass
    return JSONResponse({
        "ok": True, "name": safe, "log": text, "pubkey": pub,
        "generated_passphrase": generated, "only": only_used, "ssh": ssh_on,
        "bundle": "/api/client/download?f=" + safe + ".sesame",
        "keypath": str(keydir / (safe + "_ed25519")),
        "bundle_size": (outdir / (safe + ".sesame")).stat().st_size,
    })


@app.get("/api/client/download")
async def api_client_download(f: str) -> FileResponse:
    safe = os.path.basename(f)
    p = Path(os.environ.get("STUDIO_CLIENTS", "/out")) / safe
    if not p.exists():
        raise HTTPException(404, "nicht gefunden")
    return FileResponse(str(p), filename=safe)

@app.post("/api/adopt")
async def api_adopt(payload: dict) -> JSONResponse:
    """Nimmt einen Scout-Fund in die Software-Liste des Hubs auf."""
    import urllib.request

    name = str(payload.get("name") or "").strip()
    if not name:
        raise HTTPException(400, "name fehlt")
    slug = re.sub(r"[^A-Za-z0-9._-]", "-", name.lower()).strip("-")[:40] or "fund"
    hub = (os.environ.get("STUDIO_HUB_URL") or "http://hub:8080").rstrip("/")

    def hub_call(path: str, body: dict | None = None):
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(hub + path, data=data,
                                     headers={"Content-Type": "application/json"},
                                     method="PUT" if body is not None else "GET")
        with urllib.request.urlopen(req, timeout=10) as resp:
            return json.loads(resp.read().decode())

    try:
        tools = hub_call("/tools").get("tools", [])
    except Exception as exc:  # noqa: BLE001
        raise HTTPException(502, f"Hub nicht erreichbar: {exc}") from exc
    if any(t.get("name") == slug for t in tools):
        return JSONResponse({"ok": True, "already": True, "name": slug})

    is_flow = "workflow" in str(payload.get("type") or "").lower()
    parts = ["Scout " + time.strftime("%d.%m.%Y") + ": " + str(payload.get("type") or "Fund")]
    if payload.get("license"):
        parts.append(str(payload["license"]))
    if payload.get("test"):
        parts.append("Test: " + str(payload["test"])[:180])
    if payload.get("url"):
        parts.append(str(payload["url"]))
    hint = ". ".join(parts)

    entry = {
        "name": slug,
        "label": name[:58] + (" (Vorlage)" if is_flow else ""),
        "hint": hint,
        "installable": False,
        "which": [],
        "paths": [],
    }
    tools.append(entry)
    try:
        hub_call("/tools", {"tools": tools})
    except Exception as exc:  # noqa: BLE001
        raise HTTPException(502, f"Hub nahm die Liste nicht an: {exc}") from exc
    return JSONResponse({"ok": True, "name": slug, "count": len(tools)})


@app.get("/api/fleet")
async def api_fleet() -> JSONResponse:
    """Rechner-Liste vom sesame-Hub. Faellt sauber aus, wenn er nicht laeuft."""
    base = os.environ.get("STUDIO_HUB_URL", "http://127.0.0.1:8080").rstrip("/")
    try:
        with urllib.request.urlopen(base + "/fleet", timeout=4) as r:
            return JSONResponse(json.loads(r.read().decode("utf-8")))
    except Exception as exc:  # noqa: BLE001
        return JSONResponse({"machines": [], "online": 0, "error": str(exc)})


@app.get("/api/sessions")
def api_sessions() -> dict:
    items = sorted(DB["sessions"].values(), key=lambda s: s["updated"], reverse=True)
    return {
        "sessions": [
            {
                "id": s["id"],
                "title": s["title"],
                "updated": s["updated"],
                "count": len([m for m in s["messages"] if m["role"] == "user"]),
            }
            for s in items
        ]
    }


@app.post("/api/sessions")
def api_new_session(payload: dict | None = None) -> dict:
    return new_session((payload or {}).get("title") or "Neuer Chat")


@app.get("/api/sessions/{sid}")
def api_get_session(sid: str) -> dict:
    return get_session(sid)


@app.patch("/api/sessions/{sid}")
def api_rename(sid: str, payload: dict) -> dict:
    s = get_session(sid)
    t = (payload.get("title") or "").strip()
    if t:
        s["title"] = t[:80]
        save_db(DB)
    return {"ok": True, "title": s["title"]}


@app.delete("/api/sessions/{sid}")
def api_delete(sid: str) -> dict:
    get_session(sid)
    DB["sessions"].pop(sid, None)
    save_db(DB)
    shutil.rmtree(GENERATED / sid, ignore_errors=True)
    shutil.rmtree(UPLOADS / sid, ignore_errors=True)
    return {"ok": True}


# ---------------------------------------------------------------- files
@app.get("/api/files")
def api_files(limit: int = 300) -> dict:
    return {"files": scan_files([GENERATED, UPLOADS], limit=limit)}


@app.get("/api/file-info")
def api_file_info(path: str) -> dict:
    return file_record(safe_dl_path(path))


@app.get("/api/file")
def api_file(path: str, download: int = 0):
    p = safe_dl_path(path)
    mt = mimetypes.guess_type(p.name)[0] or "application/octet-stream"
    inline = mt.startswith("image/") or mt.startswith("video/") or mt.startswith("audio/") or mt == "application/pdf"
    return FileResponse(
        p,
        media_type=mt,
        filename=None if inline and not download else p.name,
        content_disposition_type="attachment" if (download or not inline) else "inline",
    )


@app.post("/api/upload")
async def api_upload(session: str = Form(...), file: UploadFile = File(...)) -> dict:
    s = get_session(session)
    dest_dir = UPLOADS / s["id"]
    dest_dir.mkdir(parents=True, exist_ok=True)
    raw = Path(file.filename or "datei")
    name = re.sub(r"[^\w.\- ()\[\]]+", "_", raw.name) or "datei"
    stamp = datetime.now().strftime("%H%M%S")
    target = dest_dir / f"{stamp}_{name}"
    n = 1
    while target.exists():
        target = dest_dir / f"{stamp}_{n}_{name}"
        n += 1
    size = 0
    with target.open("wb") as fh:
        while chunk := await file.read(1024 * 1024):
            fh.write(chunk)
            size += len(chunk)
    rec = file_record(target)
    rec["id"] = str(uuid.uuid4())[:8]
    rec["mime"] = file.content_type or mimetypes.guess_type(name)[0] or "application/octet-stream"
    return rec


# ---------------------------------------------------------------- chat bridge
RUNNING: dict[str, subprocess.Popen] = {}
SESSION_LOCKS: dict[str, asyncio.Lock] = {}
TOOL_LABELS = {
    "terminal": "Terminal",
    "read_file": "Datei lesen",
    "write_file": "Datei schreiben",
    "patch": "Datei bearbeiten",
    "search_files": "Suche",
    "vision_analyze": "Bild ansehen",
    "browser_exec": "Browser",
    "execute_code": "Code",
    "web_search": "Websuche",
    "web_extract": "Webseite",
    "delegate_task": "Teilagent",
    "skill_view": "Skill",
    "todo_list": "Plan",
    "image_generate": "Bild erzeugen",
    "text_to_speech": "Sprache",
}

# ---------------------------------------------------------------- progress
# Live-Zustand des laufenden Auftrags pro Sitzung + gelernte Dauer-Schaetzungen.
# Die Anzeige im Sidebar-Panel haengt an GET /api/progress.
STATS_FILE = STATE / "progress_stats.json"
PROGRESS: dict[str, dict] = {}
DONE: dict[str, dict] = {}
_stats_lock = threading.Lock()

DEFAULT_TOOL_SECONDS = {
    "terminal": 5.0, "read_file": 0.6, "write_file": 0.8, "patch": 1.0, "search_files": 1.5,
    "vision_analyze": 12.0, "browser_exec": 18.0, "execute_code": 8.0, "web_search": 6.0,
    "web_extract": 7.0, "delegate_task": 40.0, "skill_view": 1.0, "todo_list": 0.5,
    "comfy:t2i": 45.0, "comfy:edit": 45.0, "comfy:img23d": 150.0, "comfy:run": 45.0,
    "comfy:models": 3.0, "mocap:fab": 70.0, "mocap:capture": 200.0, "mocap:fabvideo": 140.0,
    "blender": 30.0, "mesh": 25.0, "ffmpeg": 12.0,
}
DEFAULT_TURN_SECONDS = 60.0
COMFY_SUB_LABELS = {
    "t2i": "Bild rendern",
    "edit": "Bild bearbeiten",
    "img23d": "3D-Modell erzeugen",
    "run": "ComfyUI-Workflow",
    "models": "Modelle prüfen",
}

# Mindestdauern je Auftragsart: der Balken soll nicht nach 5 Sekunden bei 80 % stehen,
# auch wenn die echte Dauer (noch) unbekannt ist. Wird von den gemessenen Zeiten
# tatsaechlicher Auftraege nach oben korrigiert (STATS["kinds"]).
KIND_FLOORS = {"bild": 45.0, "3d": 120.0, "mocap": 150.0, "video": 120.0, "code": 25.0, "text": 20.0}
# Zwei Spuren: reiner Chat (text, code) braucht keinen Rechner und stellt sich nicht
# hinter Maschinen-Auftraege an. Nur die Auftraege mit Rechner teilen sich die
# Ein-Schlangen-Ordnung, weil dort dieselbe GPU rechnet.
CHAT_KINDS = {"text", "code"}
KIND_LABELS = {"bild": "Bild", "3d": "3D", "mocap": "Motion Capture",
               "video": "Video", "code": "Code", "text": "Text"}
MAX_WAIT_JUMP = 480.0  # nach 8 Minuten Wartezeit ruecken schwere Auftraege vor


def classify_job(text: str) -> str:
    t = (text or "").lower()
    if any(k in t for k in ("mocap", "motion capture", "fab ", "animation", "rigge", "fbx", "bvh")):
        return "mocap"
    if any(k in t for k in ("3d", "glb", "mesh", "trellis", "obj ", "stl", "modell")):
        return "3d"
    if any(k in t for k in ("video", "mp4", "film", "clip")):
        return "video"
    if any(k in t for k in ("bild", "image", "foto", "rendere", "generiere", "variante",
                            "freistell", "zeichne", "grafik")):
        return "bild"
    if any(k in t for k in ("code", "script", "python", "bug", "funktion", "refactor", "test")):
        return "code"
    return "text"


def kind_estimate(kind: str) -> float:
    """Erwartete Dauer einer Auftragsart: gemessener Durchschnitt, mindestens die Untergrenze."""
    with _stats_lock:
        b = (STATS.get("kinds") or {}).get(kind) or {}
    return max(KIND_FLOORS.get(kind, 20.0), float(b.get("avg") or 0.0))


# ---------------------------------------------------------------- Job-Queue
# Ein Rechner, eine GPU: es laeuft immer nur ein Auftrag. Wartende Auftraege werden nach
# Aufwand sortiert - leichte zuerst, damit die meisten schnell drankommen; nach
# MAX_WAIT_JUMP ruecken schwere Auftraege vor, damit nichts verhungert.
class JobQueue:
    def __init__(self) -> None:
        self.pending: list[dict] = []
        self.current: dict | None = None
        self._lock = threading.Lock()

    def add(self, sid: str, title: str, goal: str, kind: str) -> dict:
        job = {"id": uuid.uuid4().hex[:8], "sid": sid, "title": title or "Chat",
               "goal": _short(goal, 90), "kind": kind,
               "weight": round(kind_estimate(kind), 1), "enqueued": _now()}
        with self._lock:
            self.pending.append(job)
            self._sort()
        return job

    def _sort(self) -> None:
        now = _now()
        self.pending.sort(key=lambda j: (0 if now - j["enqueued"] > MAX_WAIT_JUMP else 1,
                                         j["weight"], j["enqueued"]))

    def position(self, job: dict) -> int:
        with self._lock:
            self._sort()
            for i, j in enumerate(self.pending):
                if j["id"] == job["id"]:
                    return i + 1
            return 0 if self.current and self.current["id"] == job["id"] else -1

    def try_acquire(self, job: dict) -> bool:
        with self._lock:
            if self.current is not None:
                return False
            self._sort()
            if not self.pending or self.pending[0]["id"] != job["id"]:
                return False
            self.pending.remove(job)
            self.current = job
            job["started"] = _now()
            return True

    def release(self, job: dict | None = None) -> None:
        with self._lock:
            if self.current and (job is None or self.current["id"] == job["id"]):
                self.current = None
            if job is not None:
                self.pending = [j for j in self.pending if j["id"] != job["id"]]

    def snapshot(self) -> list[dict]:
        with self._lock:
            self._sort()
            now = _now()
            out = []
            for i, j in enumerate(self.pending):
                out.append({
                    "sid": j["sid"], "title": j["title"], "goal": j["goal"],
                    "kind": j["kind"], "kind_label": KIND_LABELS.get(j["kind"], j["kind"]),
                    "weight": j["weight"], "position": i + 1,
                    "waited": round(now - j["enqueued"], 1),
                })
            return out


QUEUE = JobQueue()



def _load_stats() -> dict:
    try:
        d = json.loads(STATS_FILE.read_text(encoding="utf-8"))
        if isinstance(d, dict):
            d.setdefault("turn", {"n": 0, "avg": DEFAULT_TURN_SECONDS})
            d.setdefault("tools", {})
            d.setdefault("kinds", {})
            return d
    except Exception:  # noqa: BLE001
        pass
    return {"turn": {"n": 0, "avg": DEFAULT_TURN_SECONDS}, "tools": {}, "kinds": {}}


STATS = _load_stats()


def _save_stats() -> None:
    try:
        tmp = STATS_FILE.with_suffix(".tmp")
        tmp.write_text(json.dumps(STATS, ensure_ascii=False, indent=1), encoding="utf-8")
        tmp.replace(STATS_FILE)
    except Exception:  # noqa: BLE001
        pass


def _observe(bucket: dict, seconds: float) -> None:
    """Gleitender Mittelwert; n ist bei 40 gedeckelt, damit alte Laeufe verblassen."""
    n = min(int(bucket.get("n") or 0), 40) + 1
    avg = float(bucket.get("avg") or seconds)
    bucket["avg"] = round((avg * (n - 1) + seconds) / n, 2) if n > 1 else round(seconds, 2)
    bucket["n"] = n


def tool_estimate(key: str) -> float:
    with _stats_lock:
        b = STATS["tools"].get(key) or {}
    return float(b.get("avg") or DEFAULT_TOOL_SECONDS.get(key, 8.0))


def turn_estimate() -> float:
    with _stats_lock:
        return float(STATS["turn"].get("avg") or DEFAULT_TURN_SECONDS)


def _short(v: Any, n: int = 90) -> str:
    s = str(v or "").replace("\r", "").strip()
    return s.split("\n")[0][:n]


def describe_tool(name: str, inp: Any) -> tuple[str, str, str]:
    """(Anzeigetext, Detail, Schätzschluessel) fuer einen Werkzeugaufruf."""
    inp = inp if isinstance(inp, dict) else {}
    cmd = str(inp.get("command") or "")
    low = cmd.lower()
    if "comfy.py" in low:
        m = re.search(r"comfy\.py\s+([a-z0-9_]+)", low)
        sub = m.group(1) if m else "run"
        label = COMFY_SUB_LABELS.get(sub, "ComfyUI")
        prompt = ""
        pm = re.search(r"--prompt[= ]+(?:\"([^\"]+)\"|'([^']+)'|(\S+))", cmd, re.I)
        if pm:
            prompt = next((g for g in pm.groups() if g), "")
        if not prompt:
            pm = re.search(r"--image[= ]+(?:\"([^\"]+)\"|'([^']+)'|(\S+))", cmd, re.I)
            if pm:
                prompt = next((g for g in pm.groups() if g), "")
        detail = _short(Path(prompt).name if prompt and ("/" in prompt or "\\" in prompt) else prompt, 90)
        return label, detail, "comfy:" + sub
    if "mocap.py" in low:
        m = re.search(r"mocap\.py\s+([a-z0-9_]+)", low)
        sub = m.group(1) if m else ""
        return "Motion Capture", sub, "mocap:" + (sub or "run")
    if "blender.py" in low:
        return "Blender rendert", _short(inp.get("script") or cmd, 80), "blender"
    if "optimize_glb" in low:
        return "Mesh verkleinern", "", "mesh"
    if "preview_mesh" in low:
        return "Mesh prüfen", "", "mesh"
    if "ffmpeg" in low:
        return "Video", "", "ffmpeg"
    label = TOOL_LABELS.get(name, name or "Werkzeug")
    detail = _short(
        inp.get("path") or inp.get("file_path") or inp.get("query") or inp.get("url")
        or inp.get("prompt") or inp.get("pattern") or inp.get("name") or inp.get("script")
        or (cmd if name == "terminal" else ""),
        90,
    )
    return label, detail, name or "?"


def progress_start(sess: dict, text: str, kind: str = "text") -> None:
    PROGRESS[sess["id"]] = {
        "started": _now(),
        "last_event": _now(),
        "kind": kind,
        "phase": "think",
        "label": "Denkt nach",
        "detail": "",
        "step_key": "",
        "step_est": 0.0,
        "step_started": 0.0,
        "steps_done": 0,
        "pct_max": 2.0,
        "turn_est": kind_estimate(kind),
        "goal": _short(text, 100) or "Datei verarbeiten",
        "recent": [],
    }


def progress_tool_start(sess: dict, tool: dict) -> None:
    st = PROGRESS.get(sess["id"])
    if not st:
        return
    label, detail, key = describe_tool(tool.get("name", ""), tool.get("input") or {})
    st.update(phase="tool", label=label, detail=detail, step_key=key,
              step_started=_now(), step_est=tool_estimate(key), last_event=_now())


def progress_tool_end(sess: dict, tool: dict, ok: Any) -> None:
    st = PROGRESS.get(sess["id"])
    if not st:
        return
    dur = None
    try:
        if tool.get("dur"):
            dur = float(tool["dur"]) / 1000.0
    except (TypeError, ValueError):
        dur = None
    if not dur and st.get("step_started"):
        dur = _now() - st["step_started"]
    key = st.get("step_key") or tool.get("name") or "?"
    if dur and 0.05 < dur < 1800:
        with _stats_lock:
            _observe(STATS["tools"].setdefault(key, {"n": 0, "avg": dur}), dur)
            _save_stats()
    st["steps_done"] = int(st.get("steps_done") or 0) + 1
    st["recent"] = (st.get("recent") or [])[-3:] + [{
        "label": st.get("label"), "detail": st.get("detail"),
        "ok": ok is not False, "dur": round(dur or 0.0, 1),
    }]
    st.update(phase="think", label="Denkt nach", detail="", step_key="",
              step_started=0.0, step_est=0.0, last_event=_now())


def progress_text(sess: dict) -> None:
    st = PROGRESS.get(sess["id"])
    if st and st.get("phase") != "tool":
        st.update(phase="write", label="Schreibt Antwort", detail="", last_event=_now())


def progress_finish(sess: dict, ok: bool = True) -> None:
    st = PROGRESS.pop(sess["id"], None)
    if not st:
        return
    dur = _now() - st.get("started", _now())
    if ok and 1.0 < dur < 3600:
        kind = st.get("kind") or "text"
        with _stats_lock:
            _observe(STATS["turn"], dur)
            _observe(STATS.setdefault("kinds", {}).setdefault(kind, {"n": 0, "avg": dur}), dur)
            _save_stats()
    # kurz "fertig" nachleuchten lassen, damit der Balken nicht bei 30 % verschwindet
    DONE[sess["id"]] = {
        "at": _now(),
        "dur": round(dur, 1),
        "steps_done": int(st.get("steps_done") or 0),
        "ok": bool(ok),
    }


def _prune_done() -> None:
    cutoff = _now() - 6.0
    for sid in [k for k, v in DONE.items() if v.get("at", 0) < cutoff]:
        DONE.pop(sid, None)


def _clock(sec: float) -> str:
    sec = max(0, int(round(sec)))
    return f"{sec // 60}:{sec % 60:02d}"


# Alle 5 Minuten eine kurze Statuszeile in den Chat (waehrend lange Jobs laufen)
STATUS_EVERY = float(os.environ.get("STUDIO_STATUS_INTERVAL", "300"))


def status_text(sid: str) -> str:
    st = PROGRESS.get(sid)
    if not st:
        return ""
    now = _now()
    el = now - st.get("started", now)
    step_el = now - st["step_started"] if st.get("step_started") else 0.0
    est = max(float(st.get("turn_est") or DEFAULT_TURN_SECONDS),
              el + max(0.0, float(st.get("step_est") or 0.0) - step_el) + 5.0, 8.0)
    eta = max(0.0, est - el)
    txt = "⏳ " + (st.get("label") or "Arbeitet")
    if st.get("detail"):
        txt += f" ({_short(st['detail'], 50)})"
    txt += f" — seit {_clock(el)}"
    if eta <= 1:
        txt += ", gleich fertig"
    elif el > est:
        txt += ", läuft länger als üblich"
    else:
        txt += f", noch ca. {_clock(eta)}"
    if st.get("steps_done"):
        txt += f" · {st['steps_done']} Schritte"
    return txt


@app.get("/api/progress")
def api_progress() -> dict:
    now = _now()
    # abgebrochene Zustände (Client weg, Server-Hänger) nicht ewig anzeigen
    for sid in [k for k, v in PROGRESS.items() if now - v.get("started", now) > 7200]:
        PROGRESS.pop(sid, None)
    active = list(PROGRESS.items())
    queue = QUEUE.snapshot()
    current = QUEUE.current
    if not active:
        _prune_done()
        recent = sorted(DONE.items(), key=lambda kv: kv[1].get("at", 0), reverse=True)
        done = now - recent[0][1].get("at", 0) < 5.0 if recent else False
        base = {"active": False, "queue": queue}
        if not done:
            base["running"] = bool(current)
            return base
        sid, d = recent[0]
        sess = DB["sessions"].get(sid) or {}
        return {
            **base,
            "done": True,
            "session": sid,
            "title": sess.get("title") or "Chat",
            "goal": "",
            "phase": "done",
            "label": "Fertig" if d.get("ok") else "Abgebrochen",
            "detail": "",
            "elapsed": d.get("dur", 0.0),
            "step_elapsed": 0.0,
            "eta": 0.0,
            "percent": 100.0,
            "steps_done": d.get("steps_done", 0),
            "recent": [],
            "late": False,
            "others": 0,
            "kind": "",
        }
    # laengster laufender Auftrag zuerst
    sid, st = min(active, key=lambda kv: kv[1].get("started", now))
    sess = DB["sessions"].get(sid) or {}
    elapsed = max(0.0, now - st.get("started", now))
    step_el = max(0.0, now - st["step_started"]) if st.get("step_started") else 0.0
    est = float(st.get("turn_est") or DEFAULT_TURN_SECONDS)
    est = max(est, elapsed + max(0.0, float(st.get("step_est") or 0.0) - step_el) + 5.0, 8.0)
    # Sublinear: frueh langsam, gegen die geschaetzte Dauer hin schneller. Nach der
    # Schaetzung kriecht der Balken langsam weiter (nie ueber 98 %), statt einzufrieren.
    if elapsed <= est:
        pct = min(92.0, 100.0 * (elapsed / est) ** 1.5)
    else:
        pct = min(98.0, 92.0 + 6.0 * (1.0 - math.exp(-(elapsed - est) / 90.0)))
    st["pct_max"] = max(float(st.get("pct_max") or 0.0), pct)
    return {
        "active": True,
        "session": sid,
        "title": sess.get("title") or "Chat",
        "goal": st.get("goal") or "",
        "phase": st.get("phase") or "think",
        "label": st.get("label") or "Arbeitet",
        "detail": st.get("detail") or "",
        "elapsed": round(elapsed, 1),
        "estimate": round(est, 1),
        "step_elapsed": round(step_el, 1),
        "eta": round(max(0.0, est - elapsed), 1),
        "percent": round(st["pct_max"], 1),
        "steps_done": int(st.get("steps_done") or 0),
        "recent": st.get("recent") or [],
        "late": elapsed > est * 1.35,
        "others": len(active) - 1,
        "kind": st.get("kind") or "",
        "kind_label": KIND_LABELS.get(st.get("kind") or "", ""),
        "stalled": bool(st.get("stalled")),
        "queue": queue,
    }


# Der Brief wird aus der Umgebung gebaut, nicht fest verdrahtet: derselbe Code
# läuft auf dem Windows-Studio und im Container auf dem NAS, und dort sind
# <ARBEITSORDNER> und 127.0.0.1:8189 falsch.
STUDIO_ROOT = os.environ.get("STUDIO_ROOT", "/opt/studio")
STUDIO_COMFY = os.environ.get("STUDIO_COMFY_URL", "http://127.0.0.1:8189")
IS_WINDOWS = os.name == "nt"

BRIEF_WINDOWS = """\
Motion Capture: tools/mocap.py (status | fab | fabvideo | capture | export | retarget | preview | toglb) —
FAB für Körperhaltung aus Bild/Video, RGB MoCap für Video -> FBX/BVH/Blend.
Blender 5.3 headless über {root}\\tools\\blender.py --script <py> [--blend <blend>];
Beispiel: {root}\\tools\\examples\\lowpoly_scene.py. Modelle liegen in <MODELLORDNER>
(qwen-image 2.1, FLUX.2-klein, TRELLIS2, Hi3D). Details: {root}\\tools\\README.md."""

BRIEF_NAS = """\
Bilder und 3D laufen NICHT in diesem Container. ComfyUI steht auf dem GPU-Rechner im LAN
({gpu}), der Rechner holt sich Auftraege selbst aus dem Hub. Nichts hier ausfuehren.
Workflows liegen im Hub und werden hier gepflegt (HTTP):
- GET  http://<HUB>:7331/workflows             Vorlagen auflisten
- GET  http://<HUB>:7331/workflows/<name>.json  eine Vorlage ansehen
- PUT  http://<HUB>:7331/workflows/<name>       anlegen oder aendern (Body: API-Format)
- DELETE .../<name>                                     entfernen
Vorlage = ComfyUI-Graph im API-Format mit Platzhaltern in doppelten Klammern fuer
prompt, negative, width, height, steps, seed und prefix. Der Hub lehnt UI-Format ab.
Wenn du eine neue Vorlage baust, hol die Modellnamen vorher aus der laufenden Instanz:
GET http://<COMFY>:8189/object_info (UNETLoader.unet_name, CLIPLoader.clip_name, VAELoader.vae_name).

Auftrag stellen — ein Befehl, der alles macht (einreihen, warten, Ergebnis holen):
python3 /opt/studio/tools/studio_job.py --workflow foto \
  --prompt 'english prompt, style, light' --w 1024 --h 1024 --steps 25 \
  --out /opt/studio/generated/<sitzung>/bild.png
Letzte Zeile ist JSON mit ok, file, seed. --list-workflows zeigt die Vorlagen im Hub.
Bei ok:true ist die Datei da; sieh sie dir an, bevor du sie meldest. Bei ok:false steht
der Grund in "error" (queued = kein Worker, refused = ComfyUI aus).

Fehlt der Workflow oder passt er nicht: erst die Vorlage im Hub korrigieren, dann erneut
auftragen. Bleibt ein Auftrag auf queued, fehlt der Worker; Connection refused heisst:
ComfyUI auf dem GPU-Rechner nicht gestartet."""

BRIEF = """\
Du bist der Agent hinter "Hermes Studio" (Web-Chat im LAN). Antworte auf Deutsch, knapp und konkret.
Arbeitsordner: {root}. Dateien für den Download des Nutzers immer nach
{root}/generated/{sid}/ schreiben (erscheinen automatisch als Download-Karte im Chat),
temporäre Zwischendateien nach {root}/tmp/ und danach löschen.
Werkzeuge: ComfyUI läuft auf {comfy} — Bild/3D über {root}/tools/comfy.py
(models | t2i | edit | run | img23d, Hilfe mit --help); 3D-Meshes danach mit
tools/optimize_glb.py verkleinern und mit tools/preview_mesh.py als PNG prüfen.
{extra}
KEIN RECHNER VERFUEGBAR — dann diese Anleitung an den Nutzer ausgeben:
Wenn /fleet keinen passenden Rechner online zeigt oder ein Auftrag auf "queued" stehen
bleibt, nicht raten und nicht warten: kurzer Satz, dann genau diese Schritte, sonst nichts.
**1.** Die Fernwartung des Rechners oeffnen (<FERNSTEUERUNG-LINK>, Zertifikatswarnung fuer dieses Ziel bestaetigen) und anmelden (Zugang liegt im Passwort-Tresor).
**2.** Dort den Einschaltknopf genau einmal druecken.
**3.** 90 Sekunden warten, dann die Anmeldung am Rechner durch den Nutzer erledigen lassen.
**4.** Hier kurz "ist an" schreiben — dann Verbindung pruefen und den Auftrag erneut einstellen.
Hinweis dazu: erst pruefen, ob der Rechner wirklich aus ist (ein Druck auf einen laufenden
Rechner faehrt ihn herunter), und nur einmal druecken.

VOR DEM START FRAGEN — Pflicht bei jeder neuen Aufgabe:
Bevor du rechnest, baust oder einen Auftrag einstellst: 3 bis 6 Rueckfragen zu allem, was
im Auftrag nicht eindeutig ist (Format, Groesse, Stil/Licht, Anzahl, Dauer, Zielordner).
Jede Frage bekommt eine fette Ueberschrift und darunter die Optionen — JEDE OPTION IN EINER
EIGENEN ZEILE, beginnend mit "- [ ] " (Standard angehakt: "- [x] "). Niemals zwei Optionen
in einer Zeile und niemals als Fliesstext, sonst zeigt der Chat keine Kaestchen.
Nach jeder fetten Ueberschrift ein Zeilenumbruch, dann die Optionen: niemals Ueberschrift und
erste Option in derselben Zeile, niemals zwei Optionen in einer Zeile.

Beispiel, genau in dieser Form:
**Format**
- [x] 1024x1024 (quadratisch, Standard)
- [ ] 1536x864 (16:9, breit)
- [ ] 1024x1536 (2:3, hoch)

**Licht**
- [x] warmes Nachmittagslicht, weiche Schatten
- [ ] kuehles Morgenlicht, klar
- [ ] Gegenlicht mit Silhouette
Nenne immer eine geschaetzte Laufzeit als Spanne und worauf sie beruht: GET /jobs?limit=20
und elapsed_s derselben Vorlage ansehen; lag der letzte Lauf >10 min zurueck, 30-60 s
Modell-Laden dazurechnen. Danach warten: der Chat zeigt unter deinen Fragen den Knopf
"Los gehts", der die Auswahl als Nachricht zurueckschickt ("Los gehts. [x] ..."). Erst
dann handeln. Ausnahmen: reine Wissensfragen beantwortest du direkt, und innerhalb einer
laufenden Aufgabe fragst du nicht erneut.

Regel: Erst erzeugen, dann prüfen (Datei existiert, > 0 Byte), dann antworten — keine
Erfolgsmeldung ohne echte Datei. Bestehende ComfyUI-/Blender-Installationen nicht verändern.
"""


# --- Rechnerstatus aus dem Hub, damit der Agent nicht raten muss -------------
# Der Agent prueft erfahrungsgemaess nur /jobs (alte done/canceled) und merkt
# nicht, dass der GPU-Rechner aus ist. Diese Zeile liefert den Status vor der
# Nachricht, damit die Einschalt-Anleitung nicht ausbleibt.
HUB_LAN = os.environ.get("STUDIO_HUB_LAN", "")


def _hub_get(path: str):
    bases = []
    env = (os.environ.get("STUDIO_HUB_URL") or "").rstrip("/")
    if env:
        bases.append(env)
    if HUB_LAN:
        bases.append(HUB_LAN)
    for base in bases:
        if "//hub:" in base or "127.0.0.1" in base:
            continue
        try:
            with urllib.request.urlopen(base + path, timeout=2.5) as r:
                return json.loads(r.read().decode("utf-8", "replace"))
        except Exception:
            continue
    return None


def machine_status_line() -> str:
    d = _hub_get("/fleet")
    if not isinstance(d, dict):
        return ("[RECHNER-STATUS: unbekannt (Hub antwortet nicht). "
                "Vor jedem Auftrag GET /fleet pruefen, nicht raten.]")
    now = time.time()
    ready, off = [], []
    for m in d.get("machines") or []:
        name = str(m.get("name") or "?")
        try:
            seen = datetime.strptime(str(m.get("last_seen") or ""),
                                     "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc)
            age = int(max(0, now - seen.timestamp()))
        except Exception:
            age = 10 ** 6
        label = name if age >= 10 ** 6 else "%s (letztes Lebenszeichen %d min alt)" % (name, age // 60)
        (ready if (m.get("online") and age <= 120) else off).append(label)
    if ready and not off:
        return "[RECHNER-STATUS (geprueft): bereit - %s. Normal weiterarbeiten.]" % "; ".join(ready)
    if ready:
        return ("[RECHNER-STATUS (geprueft): bereit - %s; nicht bereit - %s.]"
                % ("; ".join(ready), "; ".join(off)))
    return ("[RECHNER-STATUS (geprueft): KEIN RECHNER BEREIT - %s. Jetzt KEINE Rueckfragen "
            "stellen und KEINEN Auftrag einreihen (/jobs sagt nichts ueber den Rechnerzustand): "
            "kurzer Satz, dann die Einschalt-Anleitung aus dem Brief, danach warten.]"
            % ("; ".join(off) or "Fleet leer"))


def build_brief(sid: str) -> str:
    extra = (BRIEF_WINDOWS if IS_WINDOWS else BRIEF_NAS).format(
        root=STUDIO_ROOT, comfy=STUDIO_COMFY, gpu=os.environ.get("STUDIO_GPU_HOST", "GPU-RECHNER"))
    return BRIEF.format(sid=sid, root=STUDIO_ROOT, comfy=STUDIO_COMFY, extra=extra)


def build_prompt(sess: dict, text: str, attachments: list[dict]) -> str:
    sid = sess["id"]
    lines = [
        "[Studio-Sitzung " + sid + "]",
        machine_status_line(),
        build_brief(sid).strip(),
        "",
        "----- Nutzernachricht -----",
        text.strip(),
    ]
    if attachments:
        lines += ["", "Angehängte Dateien (Pfade auf diesem Rechner):"]
        for a in attachments:
            lines.append(f"- {a['path']}  ({a.get('mime','?')}, {a.get('size_h','?')})")
    return "\n".join(lines)


def _reader(proc: subprocess.Popen, q: "queue.Queue[Any]") -> None:
    assert proc.stdout
    try:
        for line in iter(proc.stdout.readline, ""):
            q.put(line)
    except Exception as e:  # noqa: BLE001
        q.put({"__err": str(e)})
    q.put(None)


async def run_agent(sess: dict, prompt: str, job: dict | None = None) -> AsyncIterator[str]:
    sid = sess["id"]
    lock = SESSION_LOCKS.setdefault(sid, asyncio.Lock())
    if lock.locked():
        # Nie ablehnen: die Nachricht laeuft nach dem laufenden Durchlauf derselben
        # Sitzung einfach weiter - der Auftrag ist damit immer anlegbar.
        yield sse({"type": "status", "text": "läuft im Anschluss an den laufenden Durchlauf"})

    if job is None:
        kind = classify_job(prompt)
        if kind in CHAT_KINDS:
            job = {"id": uuid.uuid4().hex[:8], "sid": sid, "title": sess.get("title") or "Chat",
                   "goal": _short(prompt, 90), "kind": kind,
                   "weight": 0.0, "enqueued": _now(), "chat": True}
        else:
            job = QUEUE.add(sid, sess.get("title") or "Chat", prompt, kind)

    # Maschinen-Auftraege warten auf den freien Rechner - Position laeuft als SSE-Event mit.
    # Reiner Chat laeuft sofort durch, er braucht keine GPU.
    if not job.get("chat"):
        try:
            while not QUEUE.try_acquire(job):
                pos = QUEUE.position(job)
                yield sse({"type": "queued", "position": max(pos, 1), "length": len(QUEUE.pending)})
                await asyncio.sleep(2.0)
        except asyncio.CancelledError:
            QUEUE.release(job)          # Client weg, waehrend der Auftrag noch wartet
            raise
        except GeneratorExit:
            QUEUE.release(job)
            raise

    async with lock:
        # Erst hinter der Sitzungssperre: sonst ueberschreibt eine wartende zweite
        # Nachricht die Anzeige der gerade laufenden.
        progress_start(sess, job.get("goal") or "", job.get("kind") or "text")
        pf = PROMPTS / f"{uuid.uuid4().hex}.txt"
        pf.write_text(prompt, encoding="utf-8")
        if sid in PROGRESS:
            PROGRESS[sid]["prompt_file"] = str(pf)
        cmd = [
            str(HERMES_BIN),
            "chat",
            "--query-file",
            str(pf),
            "--format",
            "stream-json",
            # Studio-Chat läuft unbeaufsichtigt: Werkzeuge ohne Rückfrage ausführen
            "--yolo",
        ]
        if sess.get("hermes_session"):
            cmd += ["--resume", sess["hermes_session"]]

        env = os.environ.copy()
        env["PYTHONIOENCODING"] = "utf-8"
        env["HERMES_NO_UPDATE_CHECK"] = "1"
        env.setdefault("HERMES_HOME", str(Path.home() / ".hermes"))

        started = _now() - 2
        q: "queue.Queue[Any]" = queue.Queue()
        try:
            proc = subprocess.Popen(
                cmd,
                cwd=str(ROOT),
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                stdin=subprocess.DEVNULL,
                text=True,
                encoding="utf-8",
                errors="replace",
                bufsize=1,
                env=env,
            )
        except Exception as e:  # noqa: BLE001
            QUEUE.release(job)
            progress_finish(sess, False)
            yield sse({"type": "error", "text": f"Agent konnte nicht gestartet werden: {e}"})
            return

        RUNNING[sid] = proc
        sess["busy"] = True
        threading.Thread(target=_reader, args=(proc, q), daemon=True).start()
        yield sse({"type": "started", "sid": sid})

        text_buf: list[str] = []
        tools: list[dict] = []
        got_text = False
        persisted = False
        last_beat = time.time()
        last_status = time.time()

        def persist(note: str | None = None) -> dict:
            """Antwort in der Session speichern."""
            nonlocal persisted
            files = scan_files([GENERATED / sid, GENERATED, COMFY_OUTPUT], newer_than=started)
            seen: set[str] = set()
            uniq: list[dict] = []
            for f in files:
                if f["path"] in seen:
                    continue
                seen.add(f["path"])
                uniq.append(f)
            for f in uniq:
                f["session_file"] = f["path"].startswith(str(GENERATED / sid))
            # ComfyUI-Ausgaben, die der Agent schon kopiert hat, nicht doppelt zeigen
            session_sizes = {f["size"] for f in uniq if f["session_file"]}
            if session_sizes:
                uniq = [f for f in uniq if f["session_file"]
                        or not (f["size"] in session_sizes and f["kind"] == "image")]

            answer = "".join(text_buf).strip()
            stopped = bool(sess.pop("stopped", False))
            if not answer and not got_text:
                answer = ("_(Abgebrochen — keine Antwort gespeichert.)_" if stopped
                          else "_(Keine Textantwort — siehe Aktivität oben.)_")
            elif stopped:
                answer = answer + "\n\n⏹ Abgebrochen."
            if not note and (PROGRESS.get(sid) or {}).get("stalled"):
                note = "⏱ Zeitüberschreitung — der Agent hat nicht geantwortet und wurde abgebrochen."
            if note:
                answer = (answer + "\n\n" + note).strip()

            msg = {"role": "assistant", "text": answer, "ts": _now(), "tools": tools, "files": uniq[:60]}
            sess["messages"].append(msg)
            sess["updated"] = _now()
            if sess["title"] in ("Neuer Chat", ""):
                first = next((m for m in sess["messages"] if m["role"] == "user"), None)
                if first:
                    sess["title"] = first["text"].strip().splitlines()[0][:60]
            save_db(DB)
            persisted = True
            return msg

        def handle(line: str) -> list[dict]:
            """Eine Zeile Agent-Ausgabe verarbeiten und SSE-Events zurueckgeben."""
            nonlocal got_text
            events: list[dict] = []
            line = line.strip()
            if not line:
                return events
            if not line.startswith("{"):
                m = re.search(r"Session:\s*(\S+)", line)
                if m:
                    sess["hermes_session"] = m.group(1)
                return events
            try:
                ev = json.loads(line)
            except json.JSONDecodeError:
                return events
            et = ev.get("type")
            if et == "text":
                t = ev.get("text") or ""
                if t:
                    text_buf.append(t)
                    got_text = True
                    progress_text(sess)
                    events.append({"type": "text", "text": t})
            elif et == "tool_use":
                tools.append({
                    "name": ev.get("name", "?"),
                    "label": TOOL_LABELS.get(ev.get("name", ""), ev.get("name", "?")),
                    "input": ev.get("input", {}),
                    "id": ev.get("tool_call_id"),
                    "output": None,
                    "ok": None,
                    "dur": None,
                })
                progress_tool_start(sess, tools[-1])
                events.append({"type": "tool", "tool": tools[-1]})
            elif et == "tool_result":
                tcid = ev.get("tool_call_id")
                for t in reversed(tools):
                    if t["id"] == tcid and t["output"] is None:
                        out = ev.get("output")
                        t["output"] = str(out)[:4000] if out is not None else ""
                        t["ok"] = not ev.get("is_error", False)
                        t["dur"] = ev.get("duration_ms")
                        progress_tool_end(sess, t, t["ok"])
                        events.append({"type": "tool_result", "tool": t})
                        break
            elif et == "result":
                sid_h = ev.get("session_id")
                if sid_h:
                    sess["hermes_session"] = sid_h
                events.append({"type": "usage", "tokens": ev.get("tokens"),
                               "duration_ms": ev.get("duration_ms")})
            elif et == "error":
                events.append({"type": "error", "text": str(ev.get("error") or ev.get("text") or ev)})
            return events

        async def drain_and_persist() -> None:
            """Laeuft weiter, wenn der Browser die Verbindung verliert."""
            try:
                while True:
                    try:
                        item = await asyncio.to_thread(q.get, True, 0.5)
                    except queue.Empty:
                        if proc.poll() is not None and q.empty():
                            break
                        continue
                    if item is None:
                        break
                    if isinstance(item, dict):
                        continue
                    for _ in handle(str(item)):
                        pass
            finally:
                RUNNING.pop(sid, None)
                sess["busy"] = False
                pf.unlink(missing_ok=True)
                if not persisted:
                    persist()
                progress_finish(sess, True)
                QUEUE.release(job)

        try:
            while True:
                try:
                    item = await asyncio.to_thread(q.get, True, 0.5)
                except queue.Empty:
                    if proc.poll() is not None and q.empty():
                        break
                    # Heartbeat: haelt die Verbindung offen, wenn ein Werkzeug lange laeuft
                    if time.time() - last_beat > 15:
                        last_beat = time.time()
                        yield ": ping\n\n"
                    # alle STATUS_EVERY Sekunden eine kurze Statuszeile in den Chat
                    if time.time() - last_status >= STATUS_EVERY:
                        last_status = time.time()
                        line = status_text(sid)
                        if line:
                            yield sse({"type": "status", "text": line})
                    continue
                if item is None:
                    break
                if isinstance(item, dict):
                    yield sse({"type": "error", "text": item.get("__err", "Lesefehler")})
                    continue
                for ev in handle(str(item)):
                    yield sse(ev)
        except asyncio.CancelledError:
            # Browser weg (Tab zu, WLAN weg, Handy im Standby): Agent laeuft weiter,
            # die Antwort wird im Hintergrund fertig geschrieben und steht nach dem
            # Neuladen der Sitzung vollstaendig da.
            logging.getLogger("studio").info("SSE abgebrochen (%s) - lese im Hintergrund weiter", sid)
            asyncio.create_task(drain_and_persist())
            raise

        # Prozess darf auslaufen; nicht hart beenden, damit Hintergrundarbeit ueberlebt
        try:
            proc.wait(timeout=15)
        except subprocess.TimeoutExpired:
            pass
        RUNNING.pop(sid, None)
        sess["busy"] = False
        pf.unlink(missing_ok=True)

        msg = persist()
        progress_finish(sess, True)
        QUEUE.release(job)
        yield sse({"type": "done", "message": msg, "title": sess["title"]})


def sse(obj: dict) -> str:
    return "data: " + json.dumps(obj, ensure_ascii=False) + "\n\n"


# ---------------------------------------------------------------- Stall-Waechter
# Ein Agent kann haengen, *bevor* er etwas tut (keine Modellantwort, tote Verbindung).
# Waehrend ein Werkzeug laeuft, darf er NICHT abgebrochen werden: ComfyUI- und
# Blender-Jobs brauchen legitim 5-20 Minuten und liefern in der Zeit kein Ereignis.
# (Genau daran sind am 06.12. drei Lok-Auftraege gescheitert - 480-s-Renders wurden
# nach 420 s gekillt.)
_STALL_IDLE = 600.0     # ohne Werkzeug: 10 Min ohne jedes Lebenszeichen
_STALL_TOOL = 1800.0    # mit laufendem Werkzeug: erst nach 30 Min
_comfy_cache = {"at": 0.0, "busy": False}
_watch_started = False


def comfy_busy() -> bool:
    """Rendert ComfyUI gerade etwas? (15 s gecacht, blockiert nie laenger als 2 s)"""
    if _now() - _comfy_cache["at"] < 15:
        return _comfy_cache["busy"]
    busy = False
    try:
        with urllib.request.urlopen("http://127.0.0.1:8189/queue", timeout=2) as r:
            d = json.loads(r.read().decode("utf-8", "replace"))
        busy = bool(d.get("queue_running") or d.get("queue_pending"))
    except Exception:  # noqa: BLE001
        pass
    _comfy_cache.update(at=_now(), busy=busy)
    return busy


def stall_limit(st: dict) -> float | None:
    """Sekunden ohne Ereignis, ab denen abgebrochen wird. None = jetzt nicht abbrechen."""
    if st.get("phase") == "tool":
        if comfy_busy():
            return None
        age = _now() - float(st.get("step_started") or 0.0)
        return _STALL_TOOL if age >= _STALL_TOOL else None
    return max(_STALL_IDLE, 3.0 * float(st.get("step_est") or 0.0))


async def stall_watchdog() -> None:
    while True:
        await asyncio.sleep(20)
        now = _now()
        for sid, proc in list(RUNNING.items()):
            st = PROGRESS.get(sid)
            if not st:
                continue
            limit = stall_limit(st)
            if limit is None:
                continue
            last = float(st.get("last_event") or st.get("started") or now)
            if now - last <= limit:
                continue
            st["stalled"] = True
            logging.getLogger("studio").warning(
                "Agent %s haengt seit %ds ohne Ausgabe (Phase %s) - wird beendet",
                sid, int(now - last), st.get("phase"))
            _kill_turn(sid, proc, st)


def _kill_turn(sid: str, proc: subprocess.Popen, st: dict) -> None:
    """Prozessbaum des Turns beenden - auch den echten Agenten, der nicht Kind des
    Starters ist (er wird ueber seine Prompt-Datei in der Kommandozeile gefunden)."""
    pids = set()
    try:
        pids.add(int(proc.pid))
    except Exception:  # noqa: BLE001
        pass
    pf = st.get("prompt_file") or ""
    if pf:
        try:
            out = subprocess.run(
                ["powershell.exe", "-NoProfile", "-Command",
                 "Get-CimInstance Win32_Process | Where-Object { $_.CommandLine -like '*"
                 + pf.replace("'", "") + "*' } | Select-Object -ExpandProperty ProcessId"],
                capture_output=True, text=True, timeout=25).stdout
            pids |= {int(x) for x in out.split() if x.strip().isdigit()}
        except Exception:  # noqa: BLE001
            pass
    for pid in pids:
        try:
            subprocess.run(["taskkill", "/PID", str(pid), "/T", "/F"],
                           capture_output=True, timeout=20)
        except Exception:  # noqa: BLE001
            pass


@app.post("/api/chat")
async def api_chat(payload: dict) -> StreamingResponse:
    global _watch_started
    if not _watch_started:
        _watch_started = True
        asyncio.create_task(stall_watchdog())
    sid = payload.get("session")
    text = (payload.get("text") or "").strip()
    attachments = payload.get("attachments") or []
    if not text and not attachments:
        raise HTTPException(400, "Leere Nachricht")
    if not sid:
        sess = new_session()
    else:
        sess = get_session(sid)
    if sess.get("busy") and sid not in RUNNING:
        # verwaister Zustand: Sitzung als beschaeftigt markiert, aber kein Prozess mehr da
        sess["busy"] = False

    user_msg = {"role": "user", "text": text, "ts": _now(), "files": attachments, "tools": []}
    sess["messages"].append(user_msg)
    sess["updated"] = _now()
    kind = classify_job(text)
    if kind in CHAT_KINDS:
        # Kein Rechner noetig: kein Platz in der Maschinen-Warteschlange, es geht sofort los.
        job = {"id": uuid.uuid4().hex[:8], "sid": sess["id"], "title": sess.get("title") or "Chat",
               "goal": _short(text or "Datei verarbeiten", 90), "kind": kind,
               "weight": 0.0, "enqueued": _now(), "chat": True}
    else:
        job = QUEUE.add(sess["id"], sess.get("title") or "Chat", text or "Datei verarbeiten", kind)
    if sess["title"] in ("Neuer Chat", ""):
        sess["title"] = (text.strip().splitlines()[0] if text.strip() else "Datei")[:60]
    save_db(DB)

    prompt = build_prompt(sess, text, attachments)
    headers = {"X-Accel-Buffering": "no", "Cache-Control": "no-cache"}
    gen = run_agent(sess, prompt, job)
    return StreamingResponse(gen, media_type="text/event-stream", headers=headers)


@app.post("/api/stop")
def api_stop(payload: dict) -> dict:
    sid = payload.get("session") or ""
    proc = RUNNING.get(sid)
    if not proc:
        return {"ok": False, "reason": "läuft nicht"}
    # Nicht nur den Starter-Prozess killen, sondern den ganzen Baum: der eigentliche
    # Agent laeuft als Kind weiter und schreibt sonst in eine tote Leitung.
    sess = DB["sessions"].get(sid)
    if sess is not None:
        sess["stopped"] = True
    try:
        subprocess.run(["taskkill", "/PID", str(proc.pid), "/T", "/F"],
                       capture_output=True, timeout=20)
    except Exception:  # noqa: BLE001
        try:
            proc.kill()
        except Exception:  # noqa: BLE001
            pass
    return {"ok": True}


# ---------------------------------------------------------------- static UI
app.mount("/static", StaticFiles(directory=str(STATIC)), name="static")


@app.get("/")
def index():
    return FileResponse(STATIC / "index.html")


@app.get("/favicon.ico")
def favicon():
    f = STATIC / "favicon.svg"
    if f.exists():
        return FileResponse(f, media_type="image/svg+xml")
    return JSONResponse({}, status_code=204)


if __name__ == "__main__":
    import uvicorn
    
    logging.basicConfig(
        filename=str(LOGS / "server.log"),
        level=logging.INFO,
        format="%(asctime)s %(levelname)s %(message)s",
        encoding="utf-8",
    )
    for noisy in ("uvicorn.access", "httpx", "httpcore"):
        logging.getLogger(noisy).setLevel(logging.WARNING)
    log = logging.getLogger("studio")
    log.info("Hermes Studio startet auf http://0.0.0.0:%s (LAN: http://%s:%s)", PORT, lan_ip(), PORT)
    uvicorn.run(app, host=HOST, port=PORT, log_level="info", log_config=None)