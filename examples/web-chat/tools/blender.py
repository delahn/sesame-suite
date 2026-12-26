#!/usr/bin/env python3
"""Run a Blender Python script headless.

Usage:
  python tools/blender.py --script job.py [--blend scene.blend] [--timeout 900]
  python tools/blender.py --script job.py --arg out=render.png --arg frame=1

The script gets a `bpy` context and an `ARGS` dict (from --arg key=value).
Blender's stdout/stderr is streamed and the last 40 lines are printed at the end.
Exit code is Blender's. Every successful run prints a JSON line:
  {"ok": true, "blend": null, "rendered": [...], "duration_s": 12.3}
"""
from __future__ import annotations

import argparse
import json
import subprocess
import sys
import time
from pathlib import Path

BLENDER = Path(r"C:\Program Files\Blender Foundation\Blender 5.3\blender.exe")


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--script", required=True, help="Pfad zum bpy-Skript")
    ap.add_argument("--blend", help="optional: .blend-Datei, die geladen wird")
    ap.add_argument("--arg", action="append", default=[], help="key=value, landet in ARGS")
    ap.add_argument("--timeout", type=int, default=1200)
    ap.add_argument("--quiet", action="store_true")
    a = ap.parse_args()

    script = Path(a.script).resolve()
    if not script.is_file():
        print(json.dumps({"ok": False, "error": f"Skript nicht gefunden: {script}"}))
        return 2
    if not BLENDER.exists():
        print(json.dumps({"ok": False, "error": f"Blender nicht gefunden: {BLENDER}"}))
        return 2

    args = {}
    for kv in a.arg:
        if "=" in kv:
            k, v = kv.split("=", 1)
            args[k] = v

    # ARGS an das Skript übergeben: über env, damit der Aufruf sauber bleibt
    cmd = [str(BLENDER), "-b", "--factory-startup"]
    if a.blend:
        # Blender muss die .blend direkt nach -b bekommen, vor --python
        cmd = [str(BLENDER), "-b", str(Path(a.blend).resolve())]
        if not Path(a.blend).exists():
            print(json.dumps({"ok": False, "error": f"Blend nicht gefunden: {a.blend}"}))
            return 2
    cmd += ["--python-exit-code", "1", "--python", str(script)]
    if args:
        cmd += ["--", json.dumps(args)]

    t0 = time.time()
    if not a.quiet:
        print("$", " ".join(cmd), flush=True)
    proc = subprocess.run(cmd, capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=a.timeout)
    dur = round(time.time() - t0, 1)
    out = (proc.stdout or "") + (proc.stderr or "")
    if not a.quiet:
        print("\n".join(out.strip().splitlines()[-40:]))
    print(json.dumps({"ok": proc.returncode == 0, "exit_code": proc.returncode, "duration_s": dur,
                      "blend": str(Path(a.blend).resolve()) if a.blend else None}))
    return proc.returncode


if __name__ == "__main__":
    sys.exit(main())
