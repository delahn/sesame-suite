#!/usr/bin/env python3
"""Veroeffentlicht den letzten Scout-Bericht als News-Fenster im Web-Chat.

Schreibt nach static/news/:
  manifest.json        Metadaten fuer das Panel (Kopfzeilen, Tabelle, Counts, Bilder)
  report.md            der vollstaendige Bericht (Markdown)
  img/*.png            die Test-Ergebnisse (Bilder aus der Sandbox)
  archiv/<datum>.md    Kopie des Berichts pro Lauf

Der Web-Chat liest nur /static/news/... — kein Serverneustart noetig.

    python tools/scout_publish.py [--date 2026-12-09] [--max-img 8]
"""
from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import time
from datetime import datetime

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SCOUT = os.path.join(ROOT, "scout")
REPORTS = os.path.join(SCOUT, "reports")
NEWS = os.path.join(ROOT, "static", "news")
IMG = os.path.join(NEWS, "img")
ARCHIV = os.path.join(NEWS, "archiv")


def newest_report(explicit: str | None) -> str | None:
    if explicit:
        p = os.path.join(REPORTS, explicit[:10] + ".md")
        return p if os.path.exists(p) else None
    files = [os.path.join(REPORTS, f) for f in os.listdir(REPORTS) if f.endswith(".md")] \
        if os.path.isdir(REPORTS) else []
    return max(files, key=os.path.getmtime) if files else None


def section(md: str, needle: str) -> str:
    """Text zwischen einer '## ...-Ueberschrift mit needle' und der naechsten H2."""
    m = re.search(r"^##[^\n]*" + re.escape(needle) + r"[^\n]*$", md, re.M)
    if not m:
        return ""
    rest = md[m.end():]
    nxt = re.search(r"^## ", rest, re.M)
    return rest[: nxt.start()] if nxt else rest


def parse_headlines(md: str) -> list[dict]:
    body = section(md, "Drei Dinge") or section(md, "Top-Empfehlungen")
    out: list[dict] = []
    # Muster: **1. Titel — Untertitel.**  oder  **Titel.**  oder  ### Titel
    for m in re.finditer(r"^\*\*(.+?)\*\*\s*$", body, re.M):
        block = body[m.end():]
        stop = re.search(r"^\*\*(.+?)\*\*\s*$", block, re.M)
        text = (block[: stop.start()] if stop else block).strip()
        text = re.sub(r"\s+", " ", text)
        title = m.group(1).strip()
        title = re.sub(r"^\d+\.\s*", "", title)
        title = title.split(" — ")[0].split(" – ")[0].strip()
        if len(title) > 90:
            title = title[:87] + "…"
        if title and text:
            out.append({"title": title, "text": text[:420]})
        if len(out) >= 3:
            break
    return out


def parse_table(md: str) -> list[dict]:
    body = section(md, "Tabelle")
    rows: list[dict] = []
    for line in body.splitlines():
        line = line.strip()
        if not line.startswith("|") or set(line) <= set("|-: "):
            continue
        cells = [c.strip() for c in line.strip("|").split("|")]
        if len(cells) < 7 or cells[0].lower().startswith("kandidat"):
            continue
        name_cell = cells[0]
        link = re.search(r"\[([^\]]+)\]\(([^)]+)\)", name_cell)
        name = link.group(1) if link else re.sub(r"[*`]", "", name_cell)
        url = link.group(2) if link else ""
        test = cells[5]
        verdict = re.sub(r"[*`]", "", cells[6]).strip().lower()
        rows.append(
            {
                "name": name,
                "url": url,
                "type": cells[1],
                "license": cells[2],
                "vram": cells[3],
                "effort": cells[4],
                "test": test,
                "verdict": verdict if verdict in ("probieren", "beobachten", "ignorieren") else "beobachten",
                "tested": not test.lower().startswith("nicht getestet"),
            }
        )
    return rows


def parse_failures(md: str) -> list[str]:
    body = section(md, "gescheitert")
    out = []
    for line in body.splitlines():
        s = line.strip()
        if s.startswith(("- ", "* ")):
            s = re.sub(r"^\*\s*", "", s)[2:]
            s = re.sub(r"[*`]", "", s).strip()
            if s:
                out.append(s[:300])
        if len(out) >= 5:
            break
    return out


def collect_images(day: str, limit: int) -> list[dict]:
    base = os.path.join(SCOUT, day, "sandbox")
    cands: list[str] = []
    for rel in ("output", ""):
        d = os.path.join(base, rel)
        if not os.path.isdir(d):
            continue
        for f in os.listdir(d):
            p = os.path.join(d, f)
            if f.lower().endswith(".png") and os.path.getsize(p) > 4000:
                cands.append(p)
    cands.sort(key=os.path.getmtime)
    picked, out = [], []
    for p in cands:
        if len(picked) >= limit:
            break
        name = os.path.basename(p)
        if name in picked:
            continue
        picked.append(name)
        dst = os.path.join(IMG, name)
        shutil.copy2(p, dst)
        out.append({"src": "/static/news/img/" + name, "name": name,
                    "size": os.path.getsize(dst)})
    # Bilder alter Laeufe aus dem Web-Ordner entfernen (Archiv bleibt in scout/)
    keep = {i["name"] for i in out}
    for f in os.listdir(IMG):
        if f not in keep and f.lower().endswith((".png", ".jpg", ".jpeg", ".webp")):
            try:
                os.remove(os.path.join(IMG, f))
            except OSError:
                pass
    return out


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--date", help="Datum des Laufs (YYYY-MM-DD), Default: neuester Bericht")
    ap.add_argument("--max-img", type=int, default=8)
    args = ap.parse_args()

    rep = newest_report(args.date)
    if not rep:
        print(json.dumps({"ok": False, "error": "kein Bericht in scout/reports/"}))
        return 1
    day = os.path.basename(rep)[:10]
    md = open(rep, encoding="utf-8").read()

    for d in (NEWS, IMG, ARCHIV):
        os.makedirs(d, exist_ok=True)
    shutil.copy2(rep, os.path.join(ARCHIV, day + ".md"))
    with open(os.path.join(NEWS, "report.md"), "w", encoding="utf-8") as f:
        f.write(md)

    rows = parse_table(md)
    state = {}
    try:
        st = json.load(open(os.path.join(SCOUT, "state.json"), encoding="utf-8"))
        state = {"items": len(st.get("items", [])),
                 "probieren": sum(1 for i in st.get("items", []) if i.get("verdict") == "probieren")}
    except (OSError, ValueError):
        pass

    history = []
    idx = os.path.join(SCOUT, "INDEX.md")
    if os.path.exists(idx):
        for line in open(idx, encoding="utf-8"):
            s = line.strip()
            if s.startswith("- "):
                history.append(s[2:])
    history = history[-8:]

    manifest = {
        "generated": datetime.now().isoformat(timespec="seconds"),
        "date": day,
        "title": f"Studio-Scout · {day}",
        "report": "/static/news/report.md",
        "report_archive": "/static/news/archiv/%s.md" % day,
        "next_run": "montags 8:00",
        "stats": {
            "tested": sum(1 for r in rows if r["tested"]),
            "candidates": len(rows),
            "probieren": sum(1 for r in rows if r["verdict"] == "probieren"),
            "ignorieren": sum(1 for r in rows if r["verdict"] == "ignorieren"),
            "state_items": state.get("items", 0),
        },
        "headlines": parse_headlines(md),
        "failures": parse_failures(md),
        "rows": rows,
        "images": collect_images(day, args.max_img),
        "history": history,
    }
    with open(os.path.join(NEWS, "manifest.json"), "w", encoding="utf-8") as f:
        json.dump(manifest, f, indent=1, ensure_ascii=False)

    print(json.dumps({"ok": True, "manifest": os.path.join(NEWS, "manifest.json"),
                      "date": day, "rows": len(rows), "headlines": len(manifest["headlines"]),
                      "images": len(manifest["images"])}, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
