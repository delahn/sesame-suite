#!/usr/bin/env python3
"""Studio-Scout: sammelt neue Open-Source-Software und ComfyUI-Workflows/Nodes.

Sammelt (ohne LLM) Kandidaten aus GitHub, dem ComfyUI-Registry und HuggingFace,
filtert bereits gemeldete Eintraege weg (state/scout/seen.json) und gibt eine
kompakte Markdown-Uebersicht auf stdout aus. Das Bewerten macht der Agent, der
diesen Text als Kontext bekommt.

    python tools/scout.py [--days 14] [--max-items 80] [--dry-run]

Exit 0 immer, auch wenn eine Quelle ausfaellt (Status steht im Kopf der Ausgabe).
"""
from __future__ import annotations

import argparse
import json
import os
import re
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timedelta, timezone

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
STATE_DIR = os.path.join(ROOT, "state", "scout")
SEEN_PATH = os.path.join(STATE_DIR, "seen.json")
LAST_PATH = os.path.join(STATE_DIR, "last_gather.json")
UA = {"User-Agent": "hermes-studio-scout/1.0", "Accept": "application/vnd.github+json"}

# Begriffe aus unserem Stack -> solche Treffer zuerst zeigen
RELEVANT = [
    "comfyui", "trellis", "hunyuan3d", "hi3d", "pixal3d", "qwen-image", "qwen_image",
    "flux", "gguf", "fp8", "int8", "sage", "attention", "vram", "lowvram", "tiled",
    "upscale", "textur", "pbr", "uv", "retopo", "remesh", "lowpoly", "glb", "gltf",
    "blender", "mocap", "smpl", "rig", "workflow", "3d", "text-to-3d", "image-to-3d",
]

STATUS: dict[str, str] = {}


def get_json(url: str, timeout: int = 30, headers: dict | None = None):
    req = urllib.request.Request(url, headers={**UA, **(headers or {})})
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return json.loads(r.read().decode("utf-8", "replace"))


def lic(x) -> str:
    if isinstance(x, str):
        s = x.strip()
        if s.startswith("{"):
            try:
                x = json.loads(s)
            except ValueError:
                return ""
        else:
            return s
    if isinstance(x, dict):
        return str(x.get("text") or x.get("spdx_id") or x.get("name") or "")
    return ""


def iso(dt: datetime) -> str:
    return dt.strftime("%Y-%m-%dT%H:%M:%SZ")


def load_seen() -> dict:
    try:
        with open(SEEN_PATH, "r", encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return {}


STATE_PATH = os.path.join(ROOT, "scout", "state.json")


def load_state_keys() -> set[str]:
    """Schluessel, die im Bericht-State (scout/state.json) schon mit Urteil stehen."""
    try:
        with open(STATE_PATH, "r", encoding="utf-8") as f:
            st = json.load(f)
    except (OSError, ValueError):
        return set()
    rows = st.get("items") if isinstance(st, dict) else st
    keys: set[str] = set()
    for row in rows or []:
        if not isinstance(row, dict):
            continue
        for f in ("key", "name", "url"):
            v = row.get(f)
            if v:
                keys.add(str(v).strip().lower())
                if f == "url":
                    keys.add(str(v).rstrip("/").lower())
    return keys


def save_json(path: str, data) -> None:
    os.makedirs(os.path.dirname(path), exist_ok=True)
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=1, ensure_ascii=False)
    os.replace(tmp, path)


# ---------------------------------------------------------------- GitHub
def gh_search(query: str, sort: str = "stars", per_page: int = 15) -> list[dict]:
    url = (
        "https://api.github.com/search/repositories?q="
        + urllib.parse.quote(query)
        + f"&sort={sort}&order=desc&per_page={per_page}"
    )
    d = get_json(url)
    out = []
    for it in d.get("items", []):
        out.append(
            {
                "source": "github",
                "key": "gh:" + it["full_name"],
                "name": it["full_name"],
                "desc": (it.get("description") or "").strip(),
                "url": it["html_url"],
                "stars": it.get("stargazers_count", 0),
                "created": (it.get("created_at") or "")[:10],
                "pushed": (it.get("pushed_at") or "")[:10],
                "topics": it.get("topics") or [],
                "license": lic(it.get("license")) or "?",
            }
        )
    return out


def collect_github(since: datetime, days: int) -> list[dict]:
    d = since.strftime("%Y-%m-%d")
    queries = [
        ("comfyui-nodes-neu", f"topic:comfyui created:>{d}", "stars", 20),
        ("comfyui-name-neu", f"comfyui in:name created:>{d}", "stars", 20),
        ("comfyui-etabliert", f"topic:comfyui stars:>80 pushed:>{d}", "stars", 12),
        ("image-to-3d-neu", f"image-to-3d in:name,description created:>{d}", "stars", 12),
        ("mocap-neu", f"\"motion capture\" in:name,description created:>{d}", "stars", 8),
        ("blender-neu", f"blender addon in:name,description created:>{d}", "stars", 8),
    ]
    items: list[dict] = []
    ok = 0
    for label, q, sort, n in queries:
        try:
            res = gh_search(q, sort=sort, per_page=n)
            ok += 1
            if label == "comfyui-name-neu":
                # ohne topic-Tag ist die Trefferliste verrauscht -> nur echte Node-Repos
                res = [
                    r for r in res
                    if re.search(r"comfyui", r["name"], re.I)
                    and re.search(r"node|workflow|custom|manager|pack|extension|plugin", r["name"] + " " + r["desc"], re.I)
                ]
            for r in res:
                r["query"] = label
            items.extend(res)
        except Exception as e:  # noqa: BLE001
            STATUS[f"github:{label}"] = f"FEHLER {type(e).__name__}: {e}"
        time.sleep(2)
    STATUS["github"] = f"ok ({ok}/{len(queries)} Queries)"
    return items


# ---------------------------------------------------------------- ComfyUI Registry
def collect_registry(since: datetime) -> list[dict]:
    items: list[dict] = []
    try:
        stamp = urllib.parse.quote(iso(since))
        page, pages = 1, 1
        while page <= pages and page <= 6:
            d = get_json(f"https://api.comfy.org/nodes?limit=100&page={page}&timestamp={stamp}")
            pages = d.get("totalPages", 1)
            for n in d.get("nodes", []):
                nid = n.get("id") or ""
                lv = n.get("latest_version") or {}
                items.append(
                    {
                        "source": "registry",
                        "key": "reg:" + nid,
                        "name": nid,
                        "desc": (n.get("description") or "").strip()[:220],
                        "url": "https://registry.comfy.org/nodes/" + urllib.parse.quote(nid),
                        "stars": n.get("github_stars") or 0,
                        "downloads": n.get("downloads") or 0,
                        "created": (n.get("created_at") or "")[:10],
                        "updated": (lv.get("createdAt") or n.get("created_at") or "")[:10],
                        "repo": n.get("repository") or "",
                        "license": lic(n.get("license")),
                    }
                )
            page += 1
            time.sleep(0.4)
        before = len(items)
        items = [i for i in items if (i.get("downloads") or 0) >= 15 or (i.get("stars") or 0) >= 3]
        STATUS["registry"] = f"ok ({len(items)} von {before} Nodes seit {since:%Y-%m-%d}, Rest ohne Downloads/Sterne)"
    except Exception as e:  # noqa: BLE001
        STATUS["registry"] = f"FEHLER {type(e).__name__}: {e}"
    return items


# ---------------------------------------------------------------- HuggingFace
def collect_hf() -> list[dict]:
    items: list[dict] = []
    ok = 0
    for pipeline in ("text-to-image", "image-to-3d", "image-text-to-text"):
        try:
            d = get_json(
                "https://huggingface.co/api/models?sort=trendingScore&direction=-1"
                f"&limit=20&filter={pipeline}"
            )
            ok += 1
            for m in d:
                tags = m.get("tags") or []
                mid = m.get("id") or ""
                items.append(
                    {
                        "source": "hf",
                        "key": "hf:" + mid,
                        "name": mid,
                        "desc": ", ".join(t for t in tags if t in (
                            "gguf", "fp8", "int8", "nf4", "comfyui", "quantized", "3d",
                            "text-to-3d", "image-to-3d", "lora", "diffusers")),
                        "url": "https://huggingface.co/" + mid,
                        "likes": m.get("likes", 0),
                        "trending": m.get("trendingScore", 0),
                        "downloads": m.get("downloads", 0),
                        "tags": tags[:12],
                        "pipeline": pipeline,
                    }
                )
        except Exception as e:  # noqa: BLE001
            STATUS[f"hf:{pipeline}"] = f"FEHLER {type(e).__name__}: {e}"
        time.sleep(0.5)
    before = len(items)
    items = [
        i for i in items
        if (i.get("trending") or 0) >= 15
        or (i.get("downloads") or 0) >= 20000
        or "comfyui" in [t.lower() for t in (i.get("tags") or [])]
    ]
    STATUS["huggingface"] = f"ok ({ok}/3 Pipelines, {len(items)} von {before} Modellen nach Schwelle)"
    return items


# ---------------------------------------------------------------- ComfyUI Core
def collect_core() -> list[dict]:
    items: list[dict] = []
    try:
        rel = get_json("https://api.github.com/repositories/589831718/releases?per_page=4")
        for r in rel[:4]:
            body = r.get("body") or ""
            hits = sorted({k for k in (
                "fp8", "gguf", "sage", "attention", "lowvram", "vram", "tiled", "sampler",
                "3d", "trellis", "hunyuan", "qwen", "flux", "text encoder", "clip", "upscal",
                "turing", "sm75", "sm 7.5", "pytorch", "cuda")
                if k in body.lower()})
            items.append(
                {
                    "source": "core",
                    "key": "core:" + (r.get("tag_name") or ""),
                    "name": "ComfyUI " + (r.get("tag_name") or "?"),
                    "desc": f"Release {(r.get('published_at') or '')[:10]} — Themen: " + (", ".join(hits) or "—"),
                    "url": r.get("html_url") or "",
                    "created": (r.get("published_at") or "")[:10],
                }
            )
        STATUS["comfyui-core"] = f"ok ({len(items)} Releases)"
    except Exception as e:  # noqa: BLE001
        STATUS["comfyui-core"] = f"FEHLER {type(e).__name__}: {e}"
    return items


# ---------------------------------------------------------------- Civitai (nur SFW)
CIVI_TYPES = ("Checkpoint", "LORA", "LoCon", "Controlnet", "Upscaler", "MotionModule")


def collect_civitai(since: datetime) -> list[dict]:
    items: list[dict] = []
    try:
        per_type: dict[str, int] = {}
        for t in CIVI_TYPES:
            d = get_json(
                "https://civitai.com/api/v1/models?sort=Newest&nsfw=false&limit=12&types=" + t,
                headers={"User-Agent": "Mozilla/5.0 hermes-studio-scout"},
            )
            for m in d.get("items", []):
                created = (m.get("createdAt") or "")[:10]
                if created and created < since.strftime("%Y-%m-%d"):
                    continue
                if m.get("nsfw"):
                    continue
                cuse = m.get("allowCommercialUse") or []
                if isinstance(cuse, str):
                    cuse = [cuse]
                lic_txt = "Civitai: Verkauf erlaubt" if "Sell" in cuse else "Civitai: kein Verkauf"
                if not m.get("allowDerivatives", True):
                    lic_txt += ", keine Derivate"
                base = ((m.get("modelVersions") or [{}])[0].get("baseModel")) or ""
                tags = ", ".join(
                    t2 if isinstance(t2, str) else str((t2 or {}).get("name", ""))
                    for t2 in (m.get("tags") or [])[:5]
                )
                per_type[t] = per_type.get(t, 0) + 1
                items.append(
                    {
                        "source": "civitai",
                        "key": "civ:" + str(m.get("id")),
                        "name": m.get("name") or "?",
                        "desc": f"{t} · {base} · {tags}",
                        "url": "https://civitai.com/models/" + str(m.get("id")),
                        "stars": (m.get("stats") or {}).get("thumbsUpCount") or 0,
                        "downloads": sum((v.get("stats") or {}).get("downloadCount", 0)
                                         for v in (m.get("modelVersions") or [])[:1]),
                        "created": created,
                        "license": lic_txt,
                    }
                )
            time.sleep(0.8)
        before = len(items)
        items = [i for i in items if (i.get("stars") or 0) >= 10 or (i.get("downloads") or 0) >= 300]
        STATUS["civitai"] = f"ok ({len(items)} von {before} Modellen (SFW, ohne Nulllaeufer))"
    except Exception as e:  # noqa: BLE001
        STATUS["civitai"] = f"FEHLER {type(e).__name__}: {e}"
    return items


# ---------------------------------------------------------------- arXiv (neue Methoden)
ARXIV_QUERIES = [
    'abs:"image-to-3D" OR abs:"text-to-3D" OR abs:"3D generation"',
    'abs:"mesh generation" OR abs:"rigging" OR abs:"Gaussian splatting"',
]


def collect_arxiv(since: datetime) -> list[dict]:
    import xml.etree.ElementTree as ET

    items: list[dict] = []
    ns = {"a": "http://www.w3.org/2005/Atom"}
    try:
        for q in ARXIV_QUERIES:
            url = (
                "https://export.arxiv.org/api/query?search_query="
                + urllib.parse.quote(q)
                + "&sortBy=submittedDate&sortOrder=descending&max_results=12"
            )
            # arXiv weist eigene User-Agents mit RST ab -> Standard-Header von urllib nutzen.
            # Der Host resettet sporadisch, deshalb 3 Versuche mit Pause.
            last: Exception | None = None
            for attempt in range(3):
                try:
                    with urllib.request.urlopen(url, timeout=45) as r:
                        root = ET.fromstring(r.read())
                    last = None
                    break
                except Exception as e:  # noqa: BLE001
                    last = e
                    time.sleep(5)
            if last is not None:
                raise last
            for e in root.findall("a:entry", ns):
                pub = (e.findtext("a:published", "", ns) or "")[:10]
                if pub and pub < since.strftime("%Y-%m-%d"):
                    continue
                link = e.findtext("a:id", "", ns)
                title = " ".join((e.findtext("a:title", "", ns) or "").split())
                items.append(
                    {
                        "source": "arxiv",
                        "key": "ax:" + link.rsplit("/", 1)[-1],
                        "name": title[:120],
                        "desc": " ".join((e.findtext("a:summary", "", ns) or "").split())[:200],
                        "url": link,
                        "created": pub,
                        "stars": 0,
                    }
                )
            time.sleep(3)
        STATUS["arxiv"] = f"ok ({len(items)} Papers)"
    except Exception as e:  # noqa: BLE001
        STATUS["arxiv"] = f"FEHLER {type(e).__name__}: {e}"
    return items


# ---------------------------------------------------------------- Reddit (oft geblockt)
def collect_reddit() -> list[dict]:
    items: list[dict] = []
    try:
        req = urllib.request.Request(
            "https://www.reddit.com/r/comfyui/top.json?t=week&limit=15",
            headers={"User-Agent": "hermes-studio-scout/1.0 (local tool)"},
        )
        with urllib.request.urlopen(req, timeout=20) as r:
            d = json.loads(r.read())
        for c in d.get("data", {}).get("children", []):
            p = c.get("data", {})
            if p.get("over_18"):
                continue
            items.append(
                {
                    "source": "reddit",
                    "key": "rd:" + str(p.get("id")),
                    "name": (p.get("title") or "")[:120],
                    "desc": f"r/comfyui · {p.get('score', 0)} Upvotes · {p.get('num_comments', 0)} Kommentare",
                    "url": "https://reddit.com" + (p.get("permalink") or ""),
                    "stars": p.get("score", 0),
                    "created": time.strftime("%Y-%m-%d", time.gmtime(p.get("created_utc", 0))),
                }
            )
        STATUS["reddit"] = f"ok ({len(items)} Posts)"
    except Exception as e:  # noqa: BLE001
        STATUS["reddit"] = f"uebersprungen ({type(e).__name__}: {e})"
    return items


# ---------------------------------------------------------------- Ausgabe
def relevance(it: dict) -> int:
    blob = " ".join(
        str(it.get(k, "")) for k in ("name", "desc", "repo")
    ).lower() + " " + " ".join(it.get("topics") or []).lower()
    return sum(1 for k in RELEVANT if k in blob)


def stars_of(it: dict) -> int:
    return int(it.get("stars") or it.get("likes") or 0)


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--days", type=int, default=14, help="Zeitfenster in Tagen (Default 14)")
    ap.add_argument("--max-items", type=int, default=90)
    ap.add_argument("--dry-run", action="store_true", help="seen.json nicht fortschreiben")
    args = ap.parse_args()

    now = datetime.now(timezone.utc)
    since = now - timedelta(days=args.days)
    seen = load_seen()

    raw: list[dict] = []
    raw += collect_github(since, args.days)
    raw += collect_registry(since)
    raw += collect_hf()
    raw += collect_civitai(since)
    raw += collect_arxiv(since)
    raw += collect_reddit()
    raw += collect_core()

    # dedupe
    uniq: dict[str, dict] = {}
    for it in raw:
        k = it.get("key")
        if not k:
            continue
        if k in uniq:
            # gleiche Quelle doppelt (mehrere Queries): Metadaten zusammenfuehren
            for f, v in it.items():
                uniq[k].setdefault(f, v)
        else:
            uniq[k] = it

    state_keys = load_state_keys()

    def already(it: dict) -> bool:
        cands = {
            it["key"].lower(),
            (it.get("url") or "").lower().rstrip("/"),
            (it.get("name") or "").lower(),
        }
        return it["key"] in seen or bool(cands & state_keys)

    fresh, known = [], []
    for it in uniq.values():
        it["score"] = relevance(it)
        (known if already(it) else fresh).append(it)

    # Spam-Muster: brandneue Repos mit vielen Sternen, aber ohne Stack-Bezug
    def suspect(i: dict) -> bool:
        if i.get("source") != "github" or i["score"] > 0:
            return False
        try:
            age = (now.date() - datetime.strptime(i.get("created") or "", "%Y-%m-%d").date()).days
        except ValueError:
            return False
        return age <= 2 and stars_of(i) >= 40

    suspects = [i for i in fresh if suspect(i)]
    fresh = [i for i in fresh if not suspect(i)]

    fresh.sort(key=lambda i: (-i["score"], -stars_of(i)))
    fresh = fresh[: args.max_items]

    # ---- stdout-Digest
    out: list[str] = []
    out.append(f"# Scout-Rohdaten {now:%Y-%m-%d %H:%M} UTC · Fenster {args.days} Tage")
    out.append("")
    out.append("Quellen: " + " | ".join(f"{k}: {v}" for k, v in sorted(STATUS.items())))
    out.append("")
    out.append(f"Neu seit letztem Lauf: {len(fresh)} (bekannt/frueher gemeldet: {len(known)})")
    out.append("")

    groups = [
        ("GitHub (Workflows, Nodes, Tools)", lambda i: i.get("source") == "github"),
        ("ComfyUI-Registry (Nodes/Packs)", lambda i: i.get("source") == "registry"),
        ("Civitai (nur SFW)", lambda i: i.get("source") == "civitai"),
        ("HuggingFace (Modelle, Trending)", lambda i: i.get("source") == "hf"),
        ("arXiv (neue Methoden)", lambda i: i.get("source") == "arxiv"),
        ("r/comfyui", lambda i: i.get("source") == "reddit"),
        ("ComfyUI-Core", lambda i: i.get("source") == "core"),
    ]
    for title, pred in groups:
        sel = [i for i in fresh if pred(i)]
        if not sel:
            continue
        out.append(f"## {title} ({len(sel)})")
        for i in sel:
            bits = []
            if i.get("stars"):
                bits.append(f"★{i['stars']}")
            if i.get("downloads"):
                bits.append(f"{i['downloads']} DL")
            if i.get("trending"):
                bits.append(f"trend {i['trending']}")
            if i.get("license") and i["license"] not in ("?", ""):
                bits.append(str(i["license"]))
            date = i.get("created") or i.get("updated") or ""
            if date:
                bits.append(date)
            meta = ", ".join(bits)
            out.append(f"- {i['name']} — {i.get('desc','')[:180]} [{meta}] {i.get('url','')}")
        out.append("")

    if suspects:
        out.append(
            f"_Ausgeblendet (Spam-Muster: <3 Tage alt, viele Sterne, kein Stack-Bezug): "
            f"{len(suspects)} Repos._"
        )
        out.append("")

    if not fresh:
        out.append("_Keine neuen Kandidaten im Zeitfenster._")

    digest = "\n".join(out)
    if len(digest) > 12000:
        digest = digest[:12000] + "\n… (gekuerzt, vollstaendig in last_gather.json)"

    # ---- state
    for i in fresh:
        seen.setdefault(i["key"], now.strftime("%Y-%m-%d"))
    # alte Eintraege (>120 Tage) aufraeumen
    cutoff = (now - timedelta(days=120)).strftime("%Y-%m-%d")
    seen = {k: v for k, v in seen.items() if v >= cutoff}

    if not args.dry_run:
        save_json(SEEN_PATH, seen)
        save_json(LAST_PATH, {"generated": iso(now), "status": STATUS, "items": fresh})

    print(digest)
    return 0


if __name__ == "__main__":
    sys.exit(main())
