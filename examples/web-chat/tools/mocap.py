#!/usr/bin/env python3
"""Motion capture bridge: FAB (body estimation) and RGB MoCap (video -> FBX/BVH/Blend).

Both tools are already installed on this machine:
  FAB        <FAB-ORDNER>        (venv, model weights, CLI: fab / fab-video / fab-world / fab-retarget)
  RGB MoCap  C:\\AI\\RGBMoCap             (own Python + models; headless CLI via cli_boot.py)

This wrapper gives the Studio agent one entry point, writes a JSON summary as the last
line and copies every result into the folder you name with --out.

Examples
--------
  python tools/mocap.py status
  python tools/mocap.py fab --input C:/path/foto.jpg --out C:/AI/Studio/generated/<sid>/fab --model fab-s
  python tools/mocap.py fabvideo --video C:/path/clip.mp4 --out C:/AI/Studio/generated/<sid>/clip.mp4 --model fab-s
  python tools/mocap.py capture --video C:/path/clip.mp4 --project C:/AI/Studio/tmp/rgb_<sid> \
      --out C:/AI/Studio/generated/<sid>/mocap --model exmr --start 0 --end 5 --format fbx
  python tools/mocap.py export --project C:/AI/Studio/tmp/rgb_<sid> --out <dir> --format bvh
  python tools/mocap.py retarget --project C:/AI/Studio/tmp/rgb_<sid> --asset C:/path/char.fbx --out <file.fbx>
  python tools/mocap.py toglb --fbx <file.fbx> --out <dir>        # Blender: FBX -> .blend + .glb + preview.png
"""
from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import subprocess
import sys
import time
from pathlib import Path

ROOT = Path(r"<ARBEITSORDNER>")
FAB_DIR = Path(r"<FAB-ORDNER>")
FAB_EXE = FAB_DIR / ".venv" / "Scripts" / "fab.exe"
FAB_VIDEO = FAB_DIR / ".venv" / "Scripts" / "fab-video.exe"
FAB_WORLD = FAB_DIR / ".venv" / "Scripts" / "fab-world.exe"

RGB_DIR = Path(r"C:\AI\RGBMoCap\toyxyz_RGBMocap")
RGB_PY = RGB_DIR / "runtime" / "python.exe"
RGB_CLI = RGB_DIR / "cli_boot.py"
RGB_MODELS = RGB_DIR / "models"

BLENDER = Path(r"C:\Program Files\Blender Foundation\Blender 5.3\blender.exe")
LOG = ROOT / "logs" / "mocap.log"
OUT_EXTS = {".fbx", ".bvh", ".blend", ".glb", ".gltf", ".mp4", ".jpg", ".png", ".pkl", ".npz", ".vrm"}


def log(msg: str) -> None:
    LOG.parent.mkdir(parents=True, exist_ok=True)
    with open(LOG, "a", encoding="utf-8") as fh:
        fh.write(f"[{time.strftime('%Y-%m-%d %H:%M:%S')}] {msg}\n")


def emit(payload: dict) -> None:
    payload.setdefault("ok", True)
    print(json.dumps(payload, ensure_ascii=False))


def fail(msg: str, **extra) -> "NoReturn":  # type: ignore[valid-type]
    log("ERROR: " + msg)
    emit({"ok": False, "error": msg, **extra})
    raise SystemExit(1)


def run(cmd: list[str], cwd: Path, timeout: int, label: str) -> tuple[int, str]:
    log("$ " + " ".join(cmd))
    t0 = time.time()
    try:
        p = subprocess.run(
            [str(c) for c in cmd],
            cwd=str(cwd),
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=timeout,
            env={**os.environ, "TORCHDYNAMO_DISABLE": "1", "PYTHONIOENCODING": "utf-8"},
        )
    except subprocess.TimeoutExpired:
        fail(f"{label}: Timeout nach {timeout}s", label=label)
    out = (p.stdout or "") + (p.stderr or "")
    log(f"{label}: exit={p.returncode} dauer={time.time()-t0:.1f}s\n{out[-3000:]}")
    return p.returncode, out


def copy_out(files: list[Path], dest: Path) -> list[str]:
    dest.mkdir(parents=True, exist_ok=True)
    got: list[str] = []
    for f in files:
        try:
            if not f.is_file():
                continue
            target = dest / f.name
            n = 1
            while target.exists() and target.stat().st_size != f.stat().st_size:
                target = dest / f"{f.stem}_{n}{f.suffix}"
                n += 1
            if not target.exists():
                shutil.copy2(f, target)
            got.append(str(target))
        except OSError as e:
            log(f"copy failed {f}: {e}")
    return got


def collect_new(roots: list[Path], since: float) -> list[Path]:
    found: list[Path] = []
    for r in roots:
        if not r.exists():
            continue
        for f in r.rglob("*"):
            try:
                if f.is_file() and f.suffix.lower() in OUT_EXTS and f.stat().st_mtime >= since:
                    found.append(f)
            except OSError:
                continue
    return found


# ------------------------------------------------------------------ status
def cmd_status(a) -> None:
    info: dict = {"ok": True}
    info["fab"] = {"dir": str(FAB_DIR), "installed": FAB_EXE.exists(), "weights": None}
    cache = Path(os.environ.get("FAB_HOME", Path.home() / ".cache" / "fab"))
    if cache.exists():
        info["fab"]["weights"] = str(cache)
        info["fab"]["weights_gb"] = round(sum(f.stat().st_size for f in cache.rglob("*") if f.is_file()) / 2**30, 1)
    info["rgbmocap"] = {"dir": str(RGB_DIR), "installed": RGB_PY.exists() and RGB_CLI.exists()}
    if RGB_MODELS.exists():
        info["rgbmocap"]["models"] = sorted(
            d.name for d in RGB_MODELS.iterdir() if d.is_dir() and any(d.iterdir())
        )
    info["blender"] = str(BLENDER) if BLENDER.exists() else None
    try:
        r = subprocess.run(
            ["nvidia-smi", "--query-gpu=name,memory.used,memory.total", "--format=csv,noheader"],
            capture_output=True, text=True, timeout=10,
        )
        info["gpu"] = r.stdout.strip()
    except Exception:
        info["gpu"] = None
    emit(info)


# ------------------------------------------------------------------ FAB
def cmd_fab(a) -> None:
    if not FAB_EXE.exists():
        fail("FAB ist nicht installiert (venv fehlt)")
    src = Path(a.input).resolve()
    if not src.exists():
        fail(f"Eingabe fehlt: {src}")
    out = Path(a.out).resolve()
    out.mkdir(parents=True, exist_ok=True)
    t0 = time.time() - 1
    cmd = [str(FAB_EXE), str(src), "--out", str(out), "--model", a.model]
    if a.eager:
        cmd.append("--eager")  # ohne das will FAB torch.compile + Triton (unter Windows nicht vorhanden)
    rc, txt = run(cmd, FAB_DIR, a.timeout, "fab")
    files = collect_new([out], t0)
    if rc != 0:
        fail("FAB-Lauf fehlgeschlagen", exit_code=rc, tail=txt[-800:])
    emit({"tool": "fab", "input": str(src), "model": a.model,
          "files": [str(f) for f in files], "elapsed_s": round(time.time() - t0, 1)})


def cmd_fabvideo(a) -> None:
    if not FAB_VIDEO.exists():
        fail("fab-video fehlt")
    src = Path(a.video).resolve()
    if not src.exists():
        fail(f"Video fehlt: {src}")
    out = Path(a.out).resolve()
    out.parent.mkdir(parents=True, exist_ok=True)
    t0 = time.time() - 1
    cmd = [str(FAB_VIDEO), str(src), "-o", str(out), "--model", a.model]
    if a.eager:
        cmd.append("--eager")
    rc, txt = run(cmd, FAB_DIR, a.timeout, "fab-video")
    if rc != 0:
        fail("fab-video fehlgeschlagen", exit_code=rc, tail=txt[-800:])
    files = collect_new([out.parent], t0)
    emit({"tool": "fab-video", "input": str(src), "files": [str(f) for f in files],
          "elapsed_s": round(time.time() - t0, 1)})


# ------------------------------------------------------------------ RGB MoCap
def rgb(args: list[str], timeout: int, label: str) -> dict:
    if not (RGB_PY.exists() and RGB_CLI.exists()):
        fail("RGB MoCap ist nicht installiert (runtime/cli_boot.py fehlt)")
    cmd = [str(RGB_PY), "-I", "-X", "utf8", "-B", str(RGB_CLI)] + args
    rc, txt = run(cmd, RGB_DIR, timeout, label)
    data: dict = {}
    for line in reversed(txt.strip().splitlines()):
        line = line.strip()
        if line.startswith("{"):
            try:
                data = json.loads(line)
                break
            except json.JSONDecodeError:
                continue
    if rc != 0 or data.get("ok") is False:
        fail(f"{label} fehlgeschlagen", exit_code=rc, result=data or None, tail=txt[-800:])
    return data


def cmd_capture(a) -> None:
    video = Path(a.video).resolve()
    if not video.exists():
        fail(f"Video fehlt: {video}")
    project = Path(a.project).resolve()
    out = Path(a.out).resolve()
    project.mkdir(parents=True, exist_ok=True)
    out.mkdir(parents=True, exist_ok=True)
    t0 = time.time()

    rargs = ["reconstruct", str(video), "--model", a.model, "--project", str(project), "--json"]
    if a.start is not None:
        rargs += ["--start", str(a.start)]
    if a.end is not None:
        rargs += ["--end", str(a.end)]
    if a.camera:
        rargs += ["--camera", a.camera]
    if a.low_memory:
        rargs += ["--compute", "low_memory"]
    rec = rgb(rargs, a.timeout, "reconstruct")

    eargs = ["export", str(project), "--model", a.model, "--format", a.format,
             "--output-dir", str(out), "--json", "--overwrite"]
    if a.mesh:
        eargs.append("--include-mesh")
    exp = rgb(eargs, 900, "export")

    # nur echte Ergebnisse kopieren, keine Frame-Sequenzen aus dem Projekt
    got = copy_out(collect_new([out], t0), out)
    root_files = [f for f in project.iterdir() if f.is_file()
                  and f.suffix.lower() in {".json", ".npz", ".bvh", ".fbx"}]
    got += copy_out(root_files, out)
    emit({"tool": "rgbmocap", "video": str(video), "project": str(project), "model": a.model,
          "reconstruct": {k: rec.get(k) for k in ("result", "range_seconds", "stages") if k in rec},
          "export": exp, "files": got, "elapsed_s": round(time.time() - t0, 1)})


def cmd_export(a) -> None:
    project = Path(a.project).resolve()
    out = Path(a.out).resolve()
    out.mkdir(parents=True, exist_ok=True)
    t0 = time.time()
    eargs = ["export", str(project), "--model", a.model, "--format", a.format,
             "--output-dir", str(out), "--json", "--overwrite"]
    if a.mesh:
        eargs.append("--include-mesh")
    exp = rgb(eargs, 900, "export")
    emit({"tool": "rgbmocap-export", "export": exp,
          "files": [str(f) for f in collect_new([out], t0)]})


def cmd_retarget(a) -> None:
    project = Path(a.project).resolve()
    asset = Path(a.asset).resolve()
    out = Path(a.out).resolve()
    out.parent.mkdir(parents=True, exist_ok=True)
    res = rgb(["character", str(project), "--asset", str(asset), "--output", str(out),
               "--json", "--overwrite" if a.overwrite else "--no-mesh"], a.timeout, "character")
    emit({"tool": "rgbmocap-retarget", "result": res, "files": [str(out)] if out.exists() else []})


def cmd_preview(a) -> None:
    project = Path(a.project).resolve()
    out = Path(a.out).resolve()
    out.parent.mkdir(parents=True, exist_ok=True)
    res = rgb(["preview", str(project), "--output", str(out), "--json"],
              a.timeout, "preview")
    emit({"tool": "rgbmocap-preview", "result": res, "files": [str(out)] if out.exists() else []})


# ------------------------------------------------------------------ Blender
def cmd_toglb(a) -> None:
    fbx = Path(a.fbx).resolve()
    if not fbx.exists():
        fail(f"FBX fehlt: {fbx}")
    out = Path(a.out).resolve()
    out.mkdir(parents=True, exist_ok=True)
    script = ROOT / "tools" / "fbx_to_glb.py"
    rc, txt = run([str(BLENDER), "-b", "--factory-startup", "--python-exit-code", "1",
                   "--python", str(script), "--",
                   json.dumps({"in": str(fbx).replace("\\", "/"), "out": str(out).replace("\\", "/")})],
                  ROOT, a.timeout, "fbx->glb")
    if rc != 0:
        fail("FBX-Import in Blender fehlgeschlagen", exit_code=rc, tail=txt[-800:])
    files = [str(p) for p in out.iterdir() if p.suffix.lower() in {".glb", ".blend", ".png"}]
    emit({"tool": "fbx->glb", "files": files})


# ------------------------------------------------------------------ CLI
def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)

    sub.add_parser("status", help="Installation, Modelle und GPU prüfen").set_defaults(func=cmd_status)

    f = sub.add_parser("fab", help="FAB: Bild(er) -> Keypoints/SMPL (pkl + Vorschau)")
    f.add_argument("--input", required=True, help="Bilddatei oder Ordner")
    f.add_argument("--out", required=True)
    f.add_argument("--model", default="fab-s", choices=["fab-s", "fab-l", "fab-h"])
    f.add_argument("--eager", action=argparse.BooleanOptionalAction, default=True,
                   help="ohne torch.compile laufen (Standard an; --no-eager nur mit Triton)")
    f.add_argument("--timeout", type=int, default=1800)
    f.set_defaults(func=cmd_fab)

    fv = sub.add_parser("fabvideo", help="FAB: Video -> Bewegung, Render + pkl")
    fv.add_argument("--video", required=True)
    fv.add_argument("--out", required=True, help="Ziel-MP4")
    fv.add_argument("--model", default="fab-s", choices=["fab-s", "fab-l", "fab-h"])
    fv.add_argument("--eager", action=argparse.BooleanOptionalAction, default=True,
                    help="ohne torch.compile laufen (Standard an)")
    fv.add_argument("--timeout", type=int, default=3600)
    fv.set_defaults(func=cmd_fabvideo)

    c = sub.add_parser("capture", help="RGB MoCap: Video -> Motion Capture (Projekt + FBX/BVH/BLEND)")
    c.add_argument("--video", required=True)
    c.add_argument("--project", required=True)
    c.add_argument("--out", required=True)
    c.add_argument("--model", default="exmr", choices=["exmr", "flowhmr", "gvhmr", "gemx"])
    c.add_argument("--start", type=float)
    c.add_argument("--end", type=float)
    c.add_argument("--camera", choices=["static", "moving"])
    c.add_argument("--format", default="fbx", choices=["fbx", "bvh", "blend"])
    c.add_argument("--low-memory", action="store_true")
    c.add_argument("--mesh", action="store_true", help="SMPL-Körper mit exportieren (FBX mit Mesh)")
    c.add_argument("--timeout", type=int, default=3600)
    c.set_defaults(func=cmd_capture)

    e = sub.add_parser("export", help="RGB MoCap: Projekt erneut exportieren")
    e.add_argument("--project", required=True)
    e.add_argument("--out", required=True)
    e.add_argument("--model", default="exmr", choices=["exmr", "flowhmr", "gvhmr", "gemx"])
    e.add_argument("--format", default="fbx", choices=["fbx", "bvh", "blend"])
    e.add_argument("--mesh", action="store_true", help="SMPL-Körper mit exportieren")
    e.set_defaults(func=cmd_export)

    r = sub.add_parser("retarget", help="RGB MoCap: Motion auf eigenen Charakter (Mixamo-FBX/VRM/PMX)")
    r.add_argument("--project", required=True)
    r.add_argument("--asset", required=True)
    r.add_argument("--out", required=True)
    r.add_argument("--overwrite", action="store_true")
    r.add_argument("--timeout", type=int, default=1800)
    r.set_defaults(func=cmd_retarget)

    p = sub.add_parser("preview", help="RGB MoCap: MP4-Vorschau rendern")
    p.add_argument("--project", required=True)
    p.add_argument("--out", required=True)
    p.add_argument("--timeout", type=int, default=1800)
    p.set_defaults(func=cmd_preview)

    g = sub.add_parser("toglb", help="FBX -> Blender (.blend, .glb, Vorschau-PNG)")
    g.add_argument("--fbx", required=True)
    g.add_argument("--out", required=True)
    g.add_argument("--timeout", type=int, default=900)
    g.set_defaults(func=cmd_toglb)

    a = ap.parse_args(argv)
    a.func(a)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
