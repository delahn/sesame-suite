#!/usr/bin/env python3
"""Laedt alle automatisch verfuegbaren RGB-MoCap-Modelle nach, die noch fehlen.

Nuetzlich nach einem Update von RGB MoCap oder wenn einzelne Modelle fehlen.
Gated Modelle (Hugging-Face-Lizenz, SMPL/MANO, MAMMA) koennen nicht automatisch
geladen werden - das Skript listet sie am Ende auf.

  python tools/mocap_models.py            # fehlende automatische Modelle laden
  python tools/mocap_models.py --list     # nur anzeigen
  python tools/mocap_models.py --only pva footmr
"""
from __future__ import annotations

import argparse
import json
import subprocess
import sys
import time
from pathlib import Path

ROOT = Path(r"C:\AI\RGBMoCap\toyxyz_RGBMocap")
PY = ROOT / "runtime" / "python.exe"
CLI = ROOT / "cli_boot.py"
LOG = Path(r"<ARBEITSORDNER>\logs\rgbmocap_models.log")


def log(msg: str) -> None:
    LOG.parent.mkdir(parents=True, exist_ok=True)
    with open(LOG, "a", encoding="utf-8") as fh:
        fh.write(f"[{time.strftime('%Y-%m-%d %H:%M:%S')}] {msg}\n")


def cli(args: list[str], timeout: int = 3600) -> tuple[int, str]:
    cmd = [str(PY), "-I", "-X", "utf8", "-B", str(CLI)] + args
    log("$ " + " ".join(cmd))
    try:
        p = subprocess.run(cmd, capture_output=True, text=True, encoding="utf-8",
                           errors="replace", timeout=timeout, cwd=str(ROOT))
    except subprocess.TimeoutExpired:
        return 124, "timeout"
    out = (p.stdout or "") + (p.stderr or "")
    log(out[-1500:])
    return p.returncode, out


def models() -> list[dict]:
    rc, out = cli(["models", "list"])
    start = out.find("{")
    if start < 0:
        raise SystemExit("konnte Modellliste nicht lesen:\n" + out[:2000])
    end = out.rfind("}")
    return json.loads(out[start:end + 1])["models"]


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--list", action="store_true")
    ap.add_argument("--only", nargs="*")
    ap.add_argument("--timeout", type=int, default=3600)
    a = ap.parse_args()

    items = models()
    missing = [m for m in items if not m["ready"]]
    auto = [m for m in missing if m.get("automatically_downloadable")]
    manual = [m for m in missing if not m.get("automatically_downloadable")]
    if a.only:
        auto = [m for m in auto if m["key"] in a.only]

    print(json.dumps({"missing": len(missing), "auto": [m["key"] for m in auto],
                      "manual": [m["key"] for m in manual]}, ensure_ascii=False))
    if a.list:
        return 0

    ok, failed = [], []
    for m in auto:
        t0 = time.time()
        rc, out = cli(["models", "download", m["key"]], timeout=a.timeout)
        entry = {"key": m["key"], "rc": rc, "s": round(time.time() - t0, 1)}
        if rc == 0:
            ok.append(entry)
            print(f"OK   {m['key']} ({entry['s']}s)", flush=True)
        else:
            failed.append({**entry, "tail": out[-300:]})
            print(f"FEHL {m['key']} rc={rc}", flush=True)

    # Status neu einlesen
    try:
        after = {m["key"]: m["ready"] for m in models()}
    except SystemExit:
        after = {}

    result = {
        "ok": True,
        "downloaded": ok,
        "failed": failed,
        "still_missing_manual": [m["key"] for m in manual],
        "now_missing_auto": [k for k, r in after.items() if not r and k in [x["key"] for x in auto]],
    }
    print(json.dumps(result, ensure_ascii=False))
    log("ERGEBNIS " + json.dumps(result, ensure_ascii=False))
    return 0 if not failed else 1


if __name__ == "__main__":
    sys.exit(main())
