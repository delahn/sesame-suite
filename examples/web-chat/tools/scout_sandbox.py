#!/usr/bin/env python3
"""Sandbox-ComfyUI fuer Stufe-2-Tests: zweite Instanz auf eigenem Port.

Die Produktivinstallation (8189) wird NICHT angefasst: die Sandbox bekommt ein
eigenes --base-directory unter scout/<datum>/sandbox (eigene custom_nodes, output,
user) und liest Modelle nur ueber eine Kopie der extra_model_paths.yaml.

    python tools/scout_sandbox.py start [--date 2026-12-09] [--port 8199] [--cpu]
    python tools/scout_sandbox.py status
    python tools/scout_sandbox.py stop

Wichtig: Bei 8 GB VRAM vorher die Produktions-Instanz entlasten (Memory-Cleaner)
oder mit --cpu starten (reicht, um zu pruefen, ob Nodes/Modelle laden).
"""
from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.request
from datetime import date

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
COMFY = r"C:\AI\ComfyUI-Easy\ComfyUI-Easy-Install\ComfyUI"
PY = r"C:\AI\ComfyUI-Easy\ComfyUI-Easy-Install\python_embeded\python.exe"


def sandbox_dir(day: str) -> str:
    return os.path.join(ROOT, "scout", day, "sandbox")


def paths(day: str) -> dict[str, str]:
    sb = sandbox_dir(day)
    return {
        "sandbox": sb,
        "pid": os.path.join(sb, "comfy.pid"),
        "log": os.path.join(sb, "comfy.log"),
        "info": os.path.join(sb, "sandbox.json"),
    }


def up(url: str, timeout: float = 2.0) -> bool:
    try:
        with urllib.request.urlopen(url + "/system_stats", timeout=timeout) as r:
            return r.status == 200
    except (urllib.error.URLError, OSError):
        return False


def prepare(day: str) -> str:
    p = paths(day)
    sb = p["sandbox"]
    for sub in ("custom_nodes", "models", "output", "input", "user"):
        os.makedirs(os.path.join(sb, sub), exist_ok=True)
    # Modellpfade uebernehmen (nur die lokale Easy-Install-Sektion, NAS bleibt aussen vor)
    src = os.path.join(COMFY, "extra_model_paths.yaml")
    dst = os.path.join(sb, "extra_model_paths.yaml")
    if os.path.exists(src):
        keep, writing = [], False
        for line in open(src, encoding="utf-8", errors="replace"):
            if line.strip() and not line.startswith((" ", "\t", "#")):
                writing = line.startswith("easy_ssd")
            if writing or line.startswith("#") or not line.strip():
                keep.append(line)
        with open(dst, "w", encoding="utf-8") as f:
            f.writelines(keep)
    return sb


def cmd_start(args) -> int:
    day = args.date or date.today().isoformat()
    p = paths(day)
    if up(f"http://127.0.0.1:{args.port}"):
        print(json.dumps({"ok": True, "already_running": True, "url": f"http://127.0.0.1:{args.port}"}))
        return 0
    sb = prepare(day)
    argv = [
        PY, "-s", "main.py",
        "--port", str(args.port),
        "--base-directory", sb,
        "--disable-auto-launch",
    ]
    if args.cpu:
        argv.append("--cpu")
    log = open(p["log"], "wb")
    env = dict(os.environ, PYTHONUNBUFFERED="1")
    proc = subprocess.Popen(argv, cwd=COMFY, stdout=log, stderr=subprocess.STDOUT, env=env)
    with open(p["pid"], "w", encoding="utf-8") as f:
        f.write(str(proc.pid))
    url = f"http://127.0.0.1:{args.port}"
    deadline = time.time() + args.timeout
    while time.time() < deadline:
        if up(url):
            n = 0
            try:
                with urllib.request.urlopen(url + "/object_info", timeout=180) as r:
                    n = len(json.loads(r.read().decode("utf-8")))
            except Exception:  # noqa: BLE001
                pass
            meta = {"ok": True, "url": url, "pid": proc.pid, "sandbox": sb, "nodes": n,
                    "cpu": args.cpu, "started": time.strftime("%Y-%m-%dT%H:%M:%S")}
            with open(p["info"], "w", encoding="utf-8") as f:
                json.dump(meta, f, indent=1)
            print(json.dumps(meta, ensure_ascii=False))
            return 0
        if proc.poll() is not None:
            tail = open(p["log"], "rb").read()[-1500:].decode("utf-8", "replace")
            print(json.dumps({"ok": False, "error": "Prozess beendet", "port": args.port,
                              "log_tail": tail}, ensure_ascii=False))
            return 1
        time.sleep(3)
    print(json.dumps({"ok": False, "error": f"Timeout nach {args.timeout}s", "log": p["log"]}, ensure_ascii=False))
    return 1


def cmd_stop(args) -> int:
    day = args.date or date.today().isoformat()
    p = paths(day)
    pid = None
    if os.path.exists(p["pid"]):
        try:
            pid = int(open(p["pid"]).read().strip())
        except ValueError:
            pid = None
    if pid:
        subprocess.run(["taskkill", "/PID", str(pid), "/T", "/F"], capture_output=True)
        try:
            os.remove(p["pid"])
        except OSError:
            pass
    print(json.dumps({"ok": True, "stopped_pid": pid, "port": args.port, "still_up": up(f"http://127.0.0.1:{args.port}")}))
    return 0


def cmd_status(args) -> int:
    day = args.date or date.today().isoformat()
    p = paths(day)
    print(json.dumps({
        "sandbox": p["sandbox"],
        "port_up": up(f"http://127.0.0.1:{args.port}"),
        "pid_file": os.path.exists(p["pid"]),
        "info": json.load(open(p["info"], encoding="utf-8")) if os.path.exists(p["info"]) else None,
        "log": p["log"],
    }, ensure_ascii=False, indent=1))
    return 0


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("command", choices=["start", "stop", "status"])
    ap.add_argument("--date", help="Datum des Scout-Laufs (YYYY-MM-DD), Default heute")
    ap.add_argument("--port", type=int, default=8199)
    ap.add_argument("--cpu", action="store_true", help="ohne GPU starten (schont die 8 GB)")
    ap.add_argument("--timeout", type=int, default=300, help="Wartezeit auf /system_stats")
    args = ap.parse_args()
    return {"start": cmd_start, "stop": cmd_stop, "status": cmd_status}[args.command](args)


if __name__ == "__main__":
    sys.exit(main())
