#!/usr/bin/env python3
"""Stufe-1-Pruefung fuer ComfyUI-Workflows: JSON gueltig? Knoten aufloesbar? Modelle da?

    python tools/scout_check.py --workflow pfad.json [--url http://127.0.0.1:8199] [--json out.json]

Prueft nur, installiert nichts, veraendert nichts. Exit 0 = alles aufloesbar,
1 = fehlende Knoten/Modelle, 2 = Datei/JSON kaputt.
"""
from __future__ import annotations

import argparse
import json
import os
import sys
import urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
CACHE = os.path.join(ROOT, "tmp", "object_info_cache.json")
MODEL_EXT = (".safetensors", ".ckpt", ".pt", ".pth", ".bin", ".gguf", ".onnx", ".sft", ".pkl")
VIRTUAL = {"Reroute", "Note", "MarkdownNote", "PrimitiveNode", "workflow>", "workflow", "Group"}


def fetch_object_info(url: str, refresh: bool = False) -> dict:
    key = url.rstrip("/")
    if not refresh and os.path.exists(CACHE):
        try:
            with open(CACHE, "r", encoding="utf-8") as f:
                blob = json.load(f)
            if blob.get("url") == key:
                return blob["data"]
        except (OSError, ValueError):
            pass
    with urllib.request.urlopen(key + "/object_info", timeout=120) as r:
        data = json.loads(r.read().decode("utf-8"))
    os.makedirs(os.path.dirname(CACHE), exist_ok=True)
    with open(CACHE, "w", encoding="utf-8") as f:
        json.dump({"url": key, "data": data}, f)
    return data


def combo_values(spec) -> list[str]:
    """Liefert die Optionsliste eines COMBO-Inputs (ComfyUI 0.46: [[opt,...], {...}])."""
    if isinstance(spec, (list, tuple)) and spec:
        first = spec[0]
        if isinstance(first, list) and all(isinstance(x, str) for x in first):
            return first
        if first in ("COMBO",) and len(spec) > 1 and isinstance(spec[1], dict):
            opts = spec[1].get("options")
            if isinstance(opts, list):
                return [str(o) for o in opts]
    return []


def all_model_files(oi: dict) -> set[str]:
    out: set[str] = set()
    for node in oi.values():
        req = (node.get("input") or {}).get("required") or {}
        opt = (node.get("input") or {}).get("optional") or {}
        for spec in list(req.values()) + list(opt.values()):
            for v in combo_values(spec):
                if v.lower().endswith(MODEL_EXT):
                    out.add(v)
    return out


def node_model_inputs(node: dict) -> dict[str, list[str]]:
    """input_name -> erlaubte Dateien (nur COMBOs mit Modelldateien)."""
    out: dict[str, list[str]] = {}
    req = (node.get("input") or {}).get("required") or {}
    opt = (node.get("input") or {}).get("optional") or {}
    for name, spec in {**req, **opt}.items():
        vals = [v for v in combo_values(spec) if v.lower().endswith(MODEL_EXT)]
        if vals:
            out[name] = vals
    return out


def iter_nodes(wf: dict):
    if isinstance(wf.get("nodes"), list):  # UI-Format
        for n in wf["nodes"]:
            yield str(n.get("id")), n.get("type") or "", "ui", n
    else:  # API-Format
        for nid, n in wf.items():
            if isinstance(n, dict) and "class_type" in n:
                yield str(nid), n["class_type"], "api", n


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--workflow", required=True)
    ap.add_argument("--url", default="http://127.0.0.1:8189")
    ap.add_argument("--json", dest="json_out")
    ap.add_argument("--refresh", action="store_true", help="object_info neu holen")
    args = ap.parse_args()

    rep: dict = {"workflow": args.workflow, "url": args.url, "ok": False}
    try:
        with open(args.workflow, "r", encoding="utf-8") as f:
            wf = json.load(f)
    except (OSError, ValueError) as e:
        rep["error"] = f"Workflow nicht lesbar/kein gueltiges JSON: {e}"
        print(json.dumps(rep, indent=1, ensure_ascii=False))
        return 2

    try:
        oi = fetch_object_info(args.url, args.refresh)
    except Exception as e:  # noqa: BLE001
        rep["error"] = f"object_info nicht erreichbar ({args.url}): {type(e).__name__}: {e}"
        print(json.dumps(rep, indent=1, ensure_ascii=False))
        return 2

    known_files = all_model_files(oi)
    missing_nodes: dict[str, int] = {}
    missing_files: dict[str, dict] = {}
    unknown_inputs: list[str] = []
    n_nodes = 0

    for nid, ntype, fmt, node in iter_nodes(wf):
        n_nodes += 1
        if ntype in VIRTUAL:
            continue
        spec = oi.get(ntype)
        if spec is None:
            missing_nodes[ntype] = missing_nodes.get(ntype, 0) + 1
            continue
        if fmt == "api":
            inputs = node.get("inputs") or {}
            for iname, ival in inputs.items():
                if not isinstance(ival, str) or not ival.lower().endswith(MODEL_EXT):
                    continue
                allowed = node_model_inputs(spec).get(iname)
                if allowed is not None and ival not in allowed:
                    missing_files.setdefault(ival, {"node": ntype, "input": iname, "node_id": nid})
                elif allowed is None and known_files and ival not in known_files:
                    missing_files.setdefault(ival, {"node": ntype, "input": iname, "node_id": nid})
            req = (spec.get("input") or {}).get("required") or {}
            for iname in req:
                if iname not in inputs:
                    unknown_inputs.append(f"{ntype}#{nid}: Pflicht-Input '{iname}' fehlt im Workflow")
        else:
            for w in node.get("widgets_values") or []:
                if isinstance(w, str) and w.lower().endswith(MODEL_EXT) and w not in known_files:
                    missing_files.setdefault(w, {"node": ntype, "input": "widget", "node_id": nid})

    rep.update(
        {
            "nodes": n_nodes,
            "resolvable": n_nodes - sum(missing_nodes.values()),
            "missing_nodes": missing_nodes,
            "missing_files": missing_files,
            "warnings": unknown_inputs[:20],
            "ok": not missing_nodes and not missing_files,
        }
    )

    print(f"Workflow: {args.workflow}")
    print(f"Knoten: {n_nodes}, aufloesbar: {rep['resolvable']} (object_info {args.url}, {len(oi)} Typen)")
    if missing_nodes:
        print("FEHLENDE KNOTENTYPEN (Custom Node nicht installiert):")
        for k, v in sorted(missing_nodes.items(), key=lambda x: -x[1]):
            print(f"  - {k} ({v}x)")
    if missing_files:
        print("FEHLENDE MODELLDATEIEN:")
        for k, v in sorted(missing_files.items()):
            print(f"  - {k}  (Node {v['node']}, Input {v['input']})")
    if unknown_inputs:
        print("HINWEISE:")
        for w in unknown_inputs[:10]:
            print(f"  - {w}")
    print("ERGEBNIS:", "aufloesbar" if rep["ok"] else "NICHT aufloesbar")

    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as f:
            json.dump(rep, f, indent=1, ensure_ascii=False)
    return 0 if rep["ok"] else 1


if __name__ == "__main__":
    sys.exit(main())
