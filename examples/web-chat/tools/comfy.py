#!/usr/bin/env python3
r"""comfy.py - small, dependency-light CLI for the local ComfyUI HTTP API.

Why this exists
---------------
The LAN chat front-end needs to ask ComfyUI for images / 3D models without
driving the browser UI.  This script talks to the ComfyUI *server* API only
(/prompt, /history/{id}, /view, /object_info, /api/models/<folder>,
/upload/image) and never touches the ComfyUI installation itself.

Design notes
------------
* Only stdlib + httpx are used.
* Every sub-command prints exactly one line of JSON as the LAST line of
  stdout, e.g. {"ok": true, "files": [...]}.  On failure it prints a readable
  error and exits with a non-zero status; the JSON line then contains
  {"ok": false, "error": "..."}.
* Nothing is hard-coded about the model set: available checkpoints, UNETs,
  text encoders and VAEs are read from /object_info at runtime, so the tool
  keeps working when the owner swaps model files, and it fails with a precise
  message when a stack is incomplete instead of sending a broken graph.

Sub-commands
------------
  models                      list model files per folder
  t2i    --prompt --out       text-to-image
  edit   --image --prompt --out   instruction-based image edit / img2img
  run    --workflow wf.json   submit an API-format workflow, collect outputs
  img23d --image --out        image-to-3D mesh (TRELLIS.2 stack)

Environment
-----------
  COMFY_URL     default http://127.0.0.1:8189 (Studio-Instanz, alle Modelle)
  COMFY_LOG     default <ARBEITSORDNER>\\logs\\comfy_probe.log

Studio setup (as shipped)
-------------------------
The CLI now defaults to the *Studio* ComfyUI instance on http://127.0.0.1:8189
(Easy-Install, extra_model_paths -> F:\ComfyUI-Models).  That instance sees
every model, so t2i / edit / img23d all work there.  Override with --url or
COMFY_URL.

t2i uses Qwen-Image 2.1 exactly like the official ComfyUI template:
UNETLoader qwen_image_2.1_int8_convrot + CLIPLoader (qwen3vl_8b, type
qwen_image) + VAELoader qwen_image_2.1_vae + TextEncodeQwenImage21 +
EmptyLatentImage + KSampler(cfg 1.0, 25 steps, euler/simple) + VAEDecode.
Deviating from that (SD3 latent, cfg 4+) yields pure noise - it looks like it
ran fine, so always eyeball the first image.

Legacy note: a *different* portable instance can run on 8188
(F:\ComfyUI\ComfyUI_windows_portable).  It has no extra_model_paths.yaml and
no text encoders, so t2i/edit fail there while img23d still works.  Don't
point the Studio at it.

img23d notes
-------------
The graph is hand-built in API format from /object_info (Trellis2Conditioning ->
KSampler -> VaeDecodeStructureTrellis2 -> Trellis2ShapeStage -> KSampler ->
VaeDecodeShapeTrellis -> SaveGLB).  Texture is not applied: the texture branch
is not wired yet, so meshes come out untextured.  Default quality takes ~2 min
on the 8 GB Quadro RTX 4000 and yields 1-2 Mio. triangles; --quality high
aborts out of VRAM.  Decimate with tools/optimize_glb.py and check with
tools/preview_mesh.py.
The UI-format workflows in user/default/workflows (ImgTo3D.json = TripoSplat,
PixelArtistry_Hi3D_0*.json) cannot be fed to /prompt and are not needed: the
Trellis2 graph above reproduces the shape branch of PixelArtistry_Hi3D_01.
"""

from __future__ import annotations

import argparse
import json
import os
import random
import secrets
import shutil
import sys
import time
import uuid
from datetime import datetime
from pathlib import Path

try:
    import httpx
except ImportError:  # pragma: no cover
    sys.stderr.write("httpx is missing; run with C:/AI/Studio/venv/Scripts/python.exe\n")
    raise

DEFAULT_URL = os.environ.get("COMFY_URL", "http://127.0.0.1:8189")
DEFAULT_LOG = os.environ.get("COMFY_LOG", r"<ARBEITSORDNER>\logs\comfy_probe.log")
DEFAULT_OUTDIR = r"<ARBEITSORDNER>\generated"

# Bild->3D-Graphen als API-Format-JSON. Sie ersetzen den frueheren handgebauten
# TRELLIS.2-Graph, weil sie Textur-, UV- und Bake-Zweige mitbringen.
WORKFLOW_DIR = Path(__file__).resolve().parent.parent / "workflows"
IMG23D_WORKFLOWS = {
    "pixal3d": WORKFLOW_DIR / "3d_pixal3d_trellis2_image_to_model.json",
    "direct3d": WORKFLOW_DIR / "PixelArtistry_Direct3D_01_Default.json",
}


# --------------------------------------------------------------------------- #
# logging / output helpers
# --------------------------------------------------------------------------- #
def log_probe(tag: str, message: str) -> None:
    """Append a timestamped line to the probe log (best effort, never fatal)."""
    try:
        path = Path(DEFAULT_LOG)
        path.parent.mkdir(parents=True, exist_ok=True)
        stamp = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
        with path.open("a", encoding="utf-8") as fh:
            fh.write(f"[{stamp}] {tag}: {message}\n")
    except OSError:
        pass


def emit(payload: dict) -> None:
    """Print the machine-readable summary (always the last stdout line)."""
    payload.setdefault("ok", True)
    print(json.dumps(payload, ensure_ascii=False))


def fail(message: str, **extra) -> "NoReturn":  # type: ignore[valid-type]
    payload = {"ok": False, "error": message, "files": []}
    payload.update(extra)
    log_probe("error", message)
    sys.stderr.write(f"error: {message}\n")
    emit(payload)
    raise SystemExit(1)


# --------------------------------------------------------------------------- #
# ComfyUI client
# --------------------------------------------------------------------------- #
class ComfyError(RuntimeError):
    pass


class Comfy:
    def __init__(self, url: str = DEFAULT_URL, timeout: float = 60.0) -> None:
        self.url = url.rstrip("/")
        self.http = httpx.Client(base_url=self.url, timeout=timeout)
        self.client_id = str(uuid.uuid4())
        self._oi: dict | None = None

    # -- discovery ---------------------------------------------------------
    def object_info(self, refresh: bool = False) -> dict:
        if self._oi is None or refresh:
            r = self.http.get("/object_info", timeout=120.0)
            r.raise_for_status()
            self._oi = r.json()
        return self._oi

    def node(self, name: str) -> dict | None:
        return self.object_info().get(name)

    def enum(self, node: str, field: str) -> list[str]:
        """Return the allowed values of an enum input of a node ([] if none)."""
        info = self.node(node) or {}
        for section in ("required", "optional"):
            spec = (info.get("input") or {}).get(section) or {}
            if field in spec:
                val = spec[field]
                if isinstance(val, list) and val:
                    first = val[0]
                    if isinstance(first, list):
                        return list(first)
                    if first == "COMBO":  # newer ComfyUI node schema
                        return list((val[1] or {}).get("options") or [])
        return []

    def models(self, folder: str) -> list[str]:
        """Model files of a folder; falls back to the loader enum when the
        folder key is unknown to the server (e.g. old 'unet' alias, 404)."""
        try:
            r = self.http.get(f"/api/models/{folder}", timeout=30.0)
            if r.status_code == 200:
                return sorted(r.json())
        except httpx.HTTPError:
            pass
        fallback = {"unet": ("UNETLoader", "unet_name"),
                    "diffusion_models": ("UNETLoader", "unet_name"),
                    "checkpoints": ("CheckpointLoaderSimple", "ckpt_name"),
                    "text_encoders": ("CLIPLoader", "clip_name"),
                    "vae": ("VAELoader", "vae_name"),
                    "clip_vision": ("CLIPVisionLoader", "clip_name")}.get(folder)
        if fallback:
            return sorted(self.enum(*fallback))
        return []

    def stats(self) -> dict:
        try:
            r = self.http.get("/system_stats", timeout=15.0)
            r.raise_for_status()
            return r.json()
        except httpx.HTTPError:
            return {}

    # -- files -------------------------------------------------------------
    def upload_image(self, path: str) -> str:
        p = Path(path)
        if not p.is_file():
            raise ComfyError(f"input image not found: {path}")
        mime = {".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
                ".webp": "image/webp", ".bmp": "image/bmp"}.get(p.suffix.lower(), "application/octet-stream")
        with p.open("rb") as fh:
            r = self.http.post(
                "/upload/image",
                files={"image": (p.name, fh.read(), mime)},
                data={"overwrite": "true", "type": "input"},
                timeout=120.0,
            )
        r.raise_for_status()
        info = r.json()
        name = info.get("name") or p.name
        sub = info.get("subfolder") or ""
        return f"{sub}/{name}" if sub else name

    def view_bytes(self, filename: str, subfolder: str = "", kind: str = "output") -> bytes:
        r = self.http.get("/view", params={"filename": filename,
                                           "subfolder": subfolder, "type": kind},
                          timeout=300.0)
        r.raise_for_status()
        return r.content

    # -- queue / execution -------------------------------------------------
    def submit(self, workflow: dict) -> str:
        payload = {"prompt": workflow, "client_id": self.client_id}
        r = self.http.post("/prompt", json=payload, timeout=120.0)
        if r.status_code >= 400:
            detail = r.text
            try:
                data = r.json()
                bits = [f"{data.get('error', {}).get('message', '')}"]
                for node_id, err in (data.get("node_errors") or {}).items():
                    for e in err.get("errors", []):
                        bits.append(f"node {node_id} ({err.get('class_type')}): {e.get('message')} {e.get('details','')}")
                detail = " | ".join(b for b in bits if b)
            except (ValueError, AttributeError):
                pass
            raise ComfyError(f"ComfyUI rejected the prompt: {detail.strip()}")
        data = r.json()
        pid = data.get("prompt_id")
        if not pid:
            raise ComfyError(f"no prompt_id in response: {data}")
        return pid

    def wait(self, prompt_id: str, timeout: float = 1800.0, poll: float = 1.0) -> dict:
        deadline = time.time() + timeout
        started = time.time()
        while time.time() < deadline:
            r = self.http.get(f"/history/{prompt_id}", timeout=60.0)
            if r.status_code == 200:
                hist = r.json()
                entry = hist.get(prompt_id)
                if entry:
                    status = entry.get("status") or {}
                    if status.get("status_str") == "error":
                        raise ComfyError(self._format_exec_error(entry))
                    if status.get("completed") or entry.get("outputs"):
                        if status.get("completed", True):
                            return entry
            # also surface hard failures reported through /queue being empty
            time.sleep(poll)
        raise ComfyError(f"timed out after {timeout:.0f}s waiting for prompt {prompt_id}")

    @staticmethod
    def _format_exec_error(entry: dict) -> str:
        msgs = (entry.get("status") or {}).get("messages") or []
        for item in msgs:
            if not (isinstance(item, list) and len(item) >= 2):
                continue
            kind, data = item[0], (item[1] or {})
            if kind == "execution_error":
                return (f"node {data.get('node_id')} ({data.get('node_type')}) failed: "
                        f"{data.get('exception_type')}: {data.get('exception_message')}")
            if kind == "execution_interrupted":
                return (f"execution interrupted at node {data.get('node_id')} "
                        f"({data.get('node_type')}); on a small GPU this is almost always "
                        f"an out-of-VRAM abort - retry with a smaller --quality/--steps")
        return "execution failed (no detail reported by ComfyUI)"

    def collect_files(self, entry: dict, out_dir: str, prefix_name: str | None = None) -> list[str]:
        """Copy every produced file of a finished prompt into out_dir."""
        target_dir = Path(out_dir)
        target_dir.mkdir(parents=True, exist_ok=True)
        found: list[dict] = []

        def walk(obj) -> None:
            if isinstance(obj, dict):
                if "filename" in obj and isinstance(obj["filename"], str):
                    found.append(obj)
                else:
                    for v in obj.values():
                        walk(v)
            elif isinstance(obj, list):
                for v in obj:
                    walk(v)

        walk(entry.get("outputs") or {})

        saved: list[str] = []
        seen: set[str] = set()
        for item in found:
            fname = item["filename"]
            if fname in seen:
                continue
            seen.add(fname)
            data = self.view_bytes(fname, item.get("subfolder", ""), item.get("type", "output"))
            dest = target_dir / fname
            if prefix_name and dest.suffix:
                dest = target_dir / f"{prefix_name}{dest.suffix}"
            dest.write_bytes(data)
            saved.append(str(dest.resolve()))
        return saved


# --------------------------------------------------------------------------- #
# workflow building blocks
# --------------------------------------------------------------------------- #
class Graph:
    """Tiny helper for hand-written API-format workflows."""

    def __init__(self) -> None:
        self.nodes: dict[str, dict] = {}
        self._next = 1

    def add(self, class_type: str, inputs: dict, node_id: str | None = None) -> str:
        nid = node_id or str(self._next)
        self._next = max(self._next, int(nid) + 1) if nid.isdigit() else self._next + 1
        self.nodes[nid] = {"class_type": class_type, "inputs": inputs}
        return nid

    def link(self, node_id: str, slot: int) -> list:
        return [node_id, slot]

    def as_dict(self) -> dict:
        return self.nodes


def pick_enum(client: Comfy, node: str, field: str, candidates: list[str]) -> str | None:
    """First candidate actually loadable according to /object_info."""
    allowed = [a.lower() for a in client.enum(node, field)]
    for cand in candidates:
        if cand.lower() in allowed:
            return cand
    return None


def pick_vae_for(client: Comfy, *needles: str, strict: bool = True) -> str | None:
    """VAE whose filename contains one of the hints (first one if strict=False)."""
    allowed = client.enum("VAELoader", "vae_name")
    for needle in needles:
        for name in allowed:
            if needle.lower() in name.lower():
                return name
    return None if strict else (allowed[0] if allowed else None)


def pick_unet_for(client: Comfy, *needles: str) -> str | None:
    allowed = client.enum("UNETLoader", "unet_name") or client.models("diffusion_models")
    for needle in needles:
        for name in allowed:
            if needle.lower() in name.lower():
                return name
    return None


def pick_clip_for(client: Comfy, *needles: str) -> str | None:
    allowed = client.enum("CLIPLoader", "clip_name")
    for needle in needles:
        for name in allowed:
            if needle.lower() in name.lower():
                return name
    return None


def has_node(client: Comfy, name: str) -> bool:
    return client.node(name) is not None


# --------------------------------------------------------------------------- #
# t2i / edit
# --------------------------------------------------------------------------- #
QWEN_UNET_HINTS = ("qwen_image", "qwen-image")
QWEN_CLIP_HINTS = ("qwen_image_2.1_pe_t2i", "qwen3vl_8b", "qwen3.5_9b_qwen_image", "qwen_image")
FLUX_UNET_HINTS = ("flux-2", "flux2", "flux")
FLUX_CLIP_HINTS = ("qwen3-8b", "qwen_2.5_vl", "t5xxl", "clip_l")


def detect_t2i_stack(client: Comfy) -> dict:
    """Work out which text-to-image stack this server can actually run.

    Returns {"kind": "qwen"|"flux"|"checkpoint", ...} or raises ComfyError with
    an explanation of everything that was missing.
    """
    oi = client.object_info()
    notes: list[str] = []

    unet_qwen = pick_unet_for(client, *QWEN_UNET_HINTS)
    clip_qwen = pick_clip_for(client, *QWEN_CLIP_HINTS)
    vae_qwen = pick_vae_for(client, "qwen_image")
    if unet_qwen and clip_qwen and vae_qwen and has_node(client, "EmptySD3LatentImage"):
        return {"kind": "qwen", "unet": unet_qwen, "clip": clip_qwen, "vae": vae_qwen}

    notes.append(
        "qwen_image stack incomplete: "
        f"unet={unet_qwen or 'NOT VISIBLE'} clip={clip_qwen or 'NOT VISIBLE'} "
        f"qwen_vae={vae_qwen or 'NOT VISIBLE'} "
        f"(visible VAEs: {client.enum('VAELoader', 'vae_name')})"
    )

    unet_flux = pick_unet_for(client, *FLUX_UNET_HINTS)
    clip_flux = pick_clip_for(client, *FLUX_CLIP_HINTS)
    vae_flux = pick_vae_for(client, "flux2", "flux")
    if unet_flux and clip_flux and vae_flux and has_node(client, "EmptyFlux2LatentImage"):
        return {"kind": "flux", "unet": unet_flux, "clip": clip_flux, "vae": vae_flux}
    notes.append(
        "flux2 stack incomplete: "
        f"unet={unet_flux or 'NOT VISIBLE'} clip={clip_flux or 'NOT VISIBLE'} vae={vae_flux or 'MISSING'} "
        f"EmptyFlux2LatentImage={has_node(client, 'EmptyFlux2LatentImage')}"
    )

    ckpts = client.enum("CheckpointLoaderSimple", "ckpt_name")
    for ckpt in ckpts:
        if "3d" in ckpt.lower() or "hi3d" in ckpt.lower() or "hunyuan" in ckpt.lower():
            continue
        return {"kind": "checkpoint", "ckpt": ckpt}
    notes.append(f"no usable checkpoint for t2i (checkpoints on server: {ckpts or 'none'})")

    if "hi3d_v1_int8.safetensors" in ckpts:
        notes.append(
            "hi3d_v1_int8.safetensors is an image-to-3D checkpoint (Hi3DCheckpointLoader exposes only "
            "MODEL+VAE, no CLIP), so it cannot do text-to-image"
        )

    raise ComfyError("no text-to-image stack is runnable on this ComfyUI: " + "; ".join(notes))


def build_t2i(client: Comfy, stack: dict, prompt: str, negative: str, width: int, height: int,
              steps: int, seed: int, cfg: float | None) -> dict:
    g = Graph()
    if stack["kind"] == "qwen":
        unet = g.add("UNETLoader", {"unet_name": stack["unet"], "weight_dtype": "default"})
        clip = g.add("CLIPLoader", {"clip_name": stack["clip"], "type": "qwen_image"})
        vae = g.add("VAELoader", {"vae_name": stack["vae"]})
        if has_node(client, "TextEncodeQwenImage21"):
            enc = g.add("TextEncodeQwenImage21", {"clip": g.link(clip, 0), "prompt": prompt,
                                                  "negative_prompt": negative, "resolution": 1024})
            pos, neg = g.link(enc, 0), g.link(enc, 1)
        else:
            pos = g.link(g.add("CLIPTextEncode", {"clip": g.link(clip, 0), "text": prompt}), 0)
            neg = g.link(g.add("CLIPTextEncode", {"clip": g.link(clip, 0), "text": negative}), 0)
        # Qwen-Image 2.1: official template uses a plain EmptyLatentImage, cfg 1.0, 25 steps
        latent = g.add("EmptyLatentImage", {"width": width, "height": height, "batch_size": 1})
        sampler = g.add("KSampler", {
            "model": g.link(unet, 0), "positive": pos, "negative": neg,
            "latent_image": g.link(latent, 0), "seed": seed, "steps": steps,
            "cfg": cfg if cfg is not None else 1.0, "sampler_name": "euler",
            "scheduler": "simple", "denoise": 1.0})
    elif stack["kind"] == "flux":
        unet = g.add("UNETLoader", {"unet_name": stack["unet"], "weight_dtype": "default"})
        clip = g.add("CLIPLoader", {"clip_name": stack["clip"], "type": "flux2"})
        vae = g.add("VAELoader", {"vae_name": stack["vae"]})
        pos = g.link(g.add("CLIPTextEncode", {"clip": g.link(clip, 0), "text": prompt}), 0)
        neg = g.link(g.add("CLIPTextEncode", {"clip": g.link(clip, 0), "text": negative}), 0)
        latent = g.add("EmptyFlux2LatentImage", {"width": width, "height": height, "batch_size": 1})
        sampler = g.add("KSampler", {
            "model": g.link(unet, 0), "positive": pos, "negative": neg,
            "latent_image": g.link(latent, 0), "seed": seed, "steps": steps,
            "cfg": cfg if cfg is not None else 1.0, "sampler_name": "euler",
            "scheduler": "simple", "denoise": 1.0})
    else:
        ckpt = g.add("CheckpointLoaderSimple", {"ckpt_name": stack["ckpt"]})
        pos = g.link(g.add("CLIPTextEncode", {"clip": g.link(ckpt, 1), "text": prompt}), 0)
        neg = g.link(g.add("CLIPTextEncode", {"clip": g.link(ckpt, 1), "text": negative}), 0)
        latent = g.add("EmptyLatentImage", {"width": width, "height": height, "batch_size": 1})
        sampler = g.add("KSampler", {
            "model": g.link(ckpt, 0), "positive": pos, "negative": neg,
            "latent_image": g.link(latent, 0), "seed": seed, "steps": steps,
            "cfg": cfg if cfg is not None else 7.0, "sampler_name": "euler",
            "scheduler": "normal", "denoise": 1.0})
        vae = ckpt
    decode = g.add("VAEDecode", {"samples": g.link(sampler, 0), "vae": g.link(vae, 0)})
    g.add("SaveImage", {"images": g.link(decode, 0), "filename_prefix": "comfy_cli/t2i"})
    return g.as_dict()


def build_edit(client: Comfy, stack: dict, image_name: str, prompt: str, negative: str,
               steps: int, seed: int, cfg: float | None, denoise: float) -> dict:
    g = Graph()
    load = g.add("LoadImage", {"image": image_name})

    if stack["kind"] == "qwen" and has_node(client, "TextEncodeQwenImageEditPlus"):
        unet = g.add("UNETLoader", {"unet_name": stack["unet"], "weight_dtype": "default"})
        clip = g.add("CLIPLoader", {"clip_name": stack["clip"], "type": "qwen_image"})
        vae = g.add("VAELoader", {"vae_name": stack["vae"]})
        enc = g.add("TextEncodeQwenImageEditPlus", {
            "clip": g.link(clip, 0), "prompt": prompt, "vae": g.link(vae, 0),
            "image1": g.link(load, 0)})
        neg = g.link(g.add("CLIPTextEncode", {"clip": g.link(clip, 0), "text": negative}), 0)
        encode = g.add("VAEEncode", {"pixels": g.link(load, 0), "vae": g.link(vae, 0)})
        sampler = g.add("KSampler", {
            "model": g.link(unet, 0), "positive": g.link(enc, 0), "negative": neg,
            "latent_image": g.link(encode, 0), "seed": seed, "steps": steps,
            "cfg": cfg if cfg is not None else 2.5, "sampler_name": "euler",
            "scheduler": "simple", "denoise": denoise})
    elif stack["kind"] == "checkpoint":
        ckpt = g.add("CheckpointLoaderSimple", {"ckpt_name": stack["ckpt"]})
        pos = g.link(g.add("CLIPTextEncode", {"clip": g.link(ckpt, 1), "text": prompt}), 0)
        neg = g.link(g.add("CLIPTextEncode", {"clip": g.link(ckpt, 1), "text": negative}), 0)
        encode = g.add("VAEEncode", {"pixels": g.link(load, 0), "vae": g.link(ckpt, 2)})
        sampler = g.add("KSampler", {
            "model": g.link(ckpt, 0), "positive": pos, "negative": neg,
            "latent_image": g.link(encode, 0), "seed": seed, "steps": steps,
            "cfg": cfg if cfg is not None else 6.0, "sampler_name": "euler",
            "scheduler": "normal", "denoise": denoise})
        vae = ckpt
    else:
        raise ComfyError("image editing is not supported by the detected stack: " + stack["kind"])
    decode = g.add("VAEDecode", {"samples": g.link(sampler, 0), "vae": g.link(vae, 0)})
    g.add("SaveImage", {"images": g.link(decode, 0), "filename_prefix": "comfy_cli/edit"})
    return g.as_dict()


# --------------------------------------------------------------------------- #
# image -> 3D (TRELLIS.2)
# --------------------------------------------------------------------------- #
def detect_3d_stack(client: Comfy) -> dict:
    unet = pick_unet_for(client, "trellis_2", "trellis2")
    vae = pick_vae_for(client, "trellis_2_shape", "trellis")
    dino = pick_enum(client, "CLIPVisionLoader", "clip_name", ["dino_v3_L_naf_fp32.safetensors",
                                                              "dinov2-large.safetensors",
                                                              "clip-vit-large-patch14.safetensors"])
    required = ["Trellis2Conditioning", "EmptyTrellis2LatentStructure", "Trellis2ShapeStage",
                "VaeDecodeStructureTrellis2", "VaeDecodeShapeTrellis", "SaveGLB", "KSampler"]
    missing = [n for n in required if not has_node(client, n)]
    if unet and vae and dino and not missing:
        return {"kind": "trellis2", "unet": unet, "vae": vae, "clip_vision": dino}
    raise ComfyError(
        "no runnable image-to-3D stack: "
        f"unet={unet or 'NOT VISIBLE'} shape_vae={vae or 'NOT VISIBLE'} "
        f"clip_vision={dino or 'NOT VISIBLE'} missing_nodes={missing or 'none'}"
    )


def build_img23d(client: Comfy, stack: dict, image_name: str, steps: int, seed: int,
                 resolution: str = "32", upsample: bool = False, target_res: int = 1024) -> dict:
    g = Graph()
    load = g.add("LoadImage", {"image": image_name})
    scaled = g.add("ImageScale", {"image": g.link(load, 0), "upscale_method": "lanczos",
                                  "width": 1024, "height": 1024, "crop": "center"})
    cvis = g.add("CLIPVisionLoader", {"clip_name": stack["clip_vision"]})
    cond = g.add("Trellis2Conditioning", {"clip_vision_model": g.link(cvis, 0),
                                          "image": g.link(scaled, 0)})
    unet = g.add("UNETLoader", {"unet_name": stack["unet"], "weight_dtype": "default"})
    model = g.link(unet, 0)
    if has_node(client, "CFGOverride"):
        cfg_node = g.add("CFGOverride", {"model": model, "cfg": 1.0,
                                         "start_percent": 0.0, "end_percent": 1.0})
        model = g.link(cfg_node, 0)
    if has_node(client, "RescaleCFG"):
        rescale = g.add("RescaleCFG", {"model": model, "multiplier": 0.7})
        model = g.link(rescale, 0)
    if has_node(client, "ModelSamplingSD3"):
        sampling = g.add("ModelSamplingSD3", {"model": model, "shift": 5.0})
        model = g.link(sampling, 0)

    vae = g.add("VAELoader", {"vae_name": stack["vae"]})
    empty = g.add("EmptyTrellis2LatentStructure", {"batch_size": 1})
    sampler = g.add("KSampler", {
        "model": model, "positive": g.link(cond, 0), "negative": g.link(cond, 1),
        "latent_image": g.link(empty, 0), "seed": seed, "steps": steps,
        "cfg": 7.5, "sampler_name": "euler", "scheduler": "normal", "denoise": 1.0})
    structure = g.add("VaeDecodeStructureTrellis2", {"samples": g.link(sampler, 0),
                                                     "vae": g.link(vae, 0),
                                                     "resolution": resolution})
    stage = g.add("Trellis2ShapeStage", {"positive": g.link(cond, 0), "negative": g.link(cond, 1),
                                         "voxel": g.link(structure, 0)})
    sampler2 = g.add("KSampler", {
        "model": model, "positive": g.link(stage, 0), "negative": g.link(stage, 1),
        "latent_image": g.link(stage, 2), "seed": seed, "steps": steps,
        "cfg": 7.5, "sampler_name": "euler", "scheduler": "normal", "denoise": 1.0})
    latent = g.link(sampler2, 0)

    if upsample and has_node(client, "Trellis2UpsampleStage"):
        up = g.add("Trellis2UpsampleStage", {"positive": g.link(stage, 0), "negative": g.link(stage, 1),
                                             "shape_latent": latent, "vae": g.link(vae, 0),
                                             "target_resolution": target_res})
        sampler3 = g.add("KSampler", {
            "model": model, "positive": g.link(up, 0), "negative": g.link(up, 1),
            "latent_image": g.link(up, 2), "seed": seed, "steps": max(6, steps // 2),
            "cfg": 7.5, "sampler_name": "euler", "scheduler": "simple", "denoise": 1.0})
        latent = g.link(sampler3, 0)

    decode = g.add("VaeDecodeShapeTrellis", {"samples": latent, "vae": g.link(vae, 0)})
    g.add("SaveGLB", {"mesh": g.link(decode, 0), "filename_prefix": "comfy_cli/mesh"})
    return g.as_dict()


# --------------------------------------------------------------------------- #
# run: generic API-format workflow
# --------------------------------------------------------------------------- #
def apply_overrides(workflow: dict, overrides: list[str]) -> dict:
    for raw in overrides:
        if "=" not in raw:
            raise ComfyError(f"--set needs node.field=value, got {raw!r}")
        target, value = raw.split("=", 1)
        if "." not in target:
            raise ComfyError(f"--set needs node.field=value, got {raw!r}")
        node_id, field = target.split(".", 1)
        node = workflow.get(node_id)
        if node is None:
            raise ComfyError(f"--set: no node {node_id!r} in workflow")
        try:
            parsed = json.loads(value)
        except ValueError:
            parsed = value
        if isinstance(parsed, str) and parsed in ("true", "false"):
            parsed = parsed == "true"
        node.setdefault("inputs", {})[field] = parsed
    return workflow


# --------------------------------------------------------------------------- #
# commands
# --------------------------------------------------------------------------- #
def cmd_models(args) -> None:
    client = Comfy(args.url)
    folders = args.folder or ["checkpoints", "diffusion_models", "unet", "text_encoders",
                              "vae", "clip_vision", "loras", "upscale_models"]
    listing: dict[str, list[str]] = {}
    for folder in folders:
        files = client.models(folder)
        listing[folder] = files
        print(f"{folder}: {len(files)} file(s)")
        for f in files:
            print(f"  - {f}")
    stats = client.stats().get("system", {})
    emit({"ok": True, "files": [], "folders": listing,
          "comfyui_version": stats.get("comfyui_version"),
          "argv": stats.get("argv")})


def _t2i_job(args) -> tuple[dict, dict]:
    client = Comfy(args.url)
    stack = detect_t2i_stack(client)
    workflow = build_t2i(client, stack, args.prompt, args.negative, args.w, args.h,
                         args.steps, args.seed, args.cfg)
    return client, {"stack": stack, "workflow": workflow}


def cmd_t2i(args) -> None:
    started = time.time()
    try:
        client, job = _t2i_job(args)
    except ComfyError as exc:
        fail(str(exc), cmd="t2i", hint="see " + DEFAULT_LOG)
    pid = client.submit(job["workflow"])
    entry = client.wait(pid, timeout=args.timeout)
    files = client.collect_files(entry, str(Path(args.out).parent), Path(args.out).stem)
    if not files:
        fail("ComfyUI finished but produced no image", cmd="t2i", prompt_id=pid)
    final = Path(args.out).resolve()
    final.parent.mkdir(parents=True, exist_ok=True)
    if Path(files[0]).resolve() != final:
        shutil.copyfile(files[0], final)
        Path(files[0]).unlink(missing_ok=True)
    emit({"ok": True, "files": [str(final)], "size_bytes": final.stat().st_size,
          "width": args.w, "height": args.h, "steps": args.steps, "seed": args.seed,
          "model": job["stack"], "prompt_id": pid,
          "elapsed_s": round(time.time() - started, 1)})


def cmd_edit(args) -> None:
    started = time.time()
    try:
        client = Comfy(args.url)
        stack = detect_t2i_stack(client)
        image_name = client.upload_image(args.image)
        workflow = build_edit(client, stack, image_name, args.prompt, args.negative,
                              args.steps, args.seed, args.cfg, args.denoise)
    except ComfyError as exc:
        fail(str(exc), cmd="edit")
    pid = client.submit(workflow)
    entry = client.wait(pid, timeout=args.timeout)
    files = client.collect_files(entry, str(Path(args.out).parent), Path(args.out).stem)
    if not files:
        fail("ComfyUI finished but produced no image", cmd="edit", prompt_id=pid)
    final = Path(args.out).resolve()
    final.parent.mkdir(parents=True, exist_ok=True)
    if Path(files[0]).resolve() != final:
        shutil.copyfile(files[0], final)
        Path(files[0]).unlink(missing_ok=True)
    emit({"ok": True, "files": [str(final)], "size_bytes": final.stat().st_size,
          "model": stack, "prompt_id": pid, "elapsed_s": round(time.time() - started, 1)})


def cmd_run(args) -> None:
    started = time.time()
    wf_path = Path(args.workflow)
    if not wf_path.is_file():
        fail(f"workflow file not found: {wf_path}", cmd="run")
    try:
        workflow = json.loads(wf_path.read_text(encoding="utf-8"))
    except ValueError as exc:
        fail(f"workflow is not valid JSON: {exc}", cmd="run")
    if "nodes" in workflow and "links" in workflow:
        fail("this looks like a UI-format workflow (nodes/links). /prompt needs API format: "
             "open it in the ComfyUI UI and use 'Export (API)'.", cmd="run")
    try:
        apply_overrides(workflow, args.set or [])
        client = Comfy(args.url)
        pid = client.submit(workflow)
        entry = client.wait(pid, timeout=args.timeout)
        files = client.collect_files(entry, args.out)
    except ComfyError as exc:
        fail(str(exc), cmd="run")
    emit({"ok": True, "files": files, "prompt_id": pid,
          "elapsed_s": round(time.time() - started, 1),
          "sizes_bytes": {f: os.path.getsize(f) for f in files}})


def load_img23d_workflow(pipeline: str, image_name: str, seed: int | None = None,
                         overrides: list[str] | None = None) -> dict:
    """Lade einen der geprueften Bild->3D-Graphen und setze Bild + Seed."""
    path = IMG23D_WORKFLOWS.get(pipeline)
    if path is None:
        raise ComfyError(f"unbekannte Pipeline {pipeline!r}; bekannt: {sorted(IMG23D_WORKFLOWS)}")
    if not path.is_file():
        raise ComfyError(f"Workflow-Datei fehlt: {path}")
    workflow = json.loads(path.read_text(encoding="utf-8"))
    for node in workflow.values():
        ctype = node.get("class_type")
        if ctype == "LoadImage":
            node["inputs"]["image"] = image_name
        elif ctype == "KSampler" and seed is not None:
            node["inputs"]["seed"] = seed
    if overrides:
        workflow = apply_overrides(workflow, overrides)
    return workflow


def cmd_img23d(args) -> None:
    started = time.time()
    pipeline = args.pipeline
    quality = {"low": (8, "32", False), "medium": (14, "32", False), "high": (20, "64", True)}
    steps, resolution, upsample = quality[args.quality]
    if args.steps:
        steps = args.steps
    try:
        client = Comfy(args.url)
        image_name = client.upload_image(args.image)
        if pipeline in IMG23D_WORKFLOWS:
            stack = {"pipeline": pipeline, "workflow": str(IMG23D_WORKFLOWS[pipeline])}
            workflow = load_img23d_workflow(pipeline, image_name, args.seed, args.set)
            steps = steps if args.steps else "workflow"
            resolution = "workflow"
        else:
            stack = detect_3d_stack(client)
            workflow = build_img23d(client, stack, image_name, steps, args.seed,
                                    resolution=resolution, upsample=upsample)
    except ComfyError as exc:
        fail(str(exc), cmd="img23d",
             hint="Bild->3D braucht den TRELLIS.2-Stack (trellis_2 unet + trellis_2_shape_vae + "
                  "dino_v3 clip_vision) und die Workflow-JSONs in <ARBEITSORDNER>\\workflows")
    log_probe("img23d", f"submitting pipeline={pipeline} steps={steps} nodes={len(workflow)}")
    try:
        pid = client.submit(workflow)
        entry = client.wait(pid, timeout=args.timeout)
    except ComfyError as exc:
        fail(str(exc), cmd="img23d")
    raw_dir = Path(args.out).parent / "_raw"
    if raw_dir.exists():
        shutil.rmtree(raw_dir, ignore_errors=True)
    raw_dir.mkdir(parents=True, exist_ok=True)
    files = client.collect_files(entry, str(raw_dir), None)
    wanted = (".glb", ".gltf", ".obj", ".ply", ".stl")
    meshes = [Path(f) for f in files if Path(f).suffix.lower() in wanted and Path(f).stat().st_size > 0]
    if not meshes:
        fail("ComfyUI finished but produced no 3D file", cmd="img23d", prompt_id=pid)
    # Ein Prompt liefert mehrere GLBs (Vorschau-Meshes, Zwischenstaende) - das groesste ist
    # das texturierte Endergebnis der Save-Nodes.
    best = max(meshes, key=lambda p: p.stat().st_size)
    final = Path(args.out).resolve()
    final.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(best, final)
    produced = len(files)
    shutil.rmtree(raw_dir, ignore_errors=True)
    emit({"ok": True, "files": [str(final)], "size_bytes": final.stat().st_size,
          "model": stack, "pipeline": pipeline, "steps": steps, "resolution": resolution,
          "outputs_total": produced, "picked": best.name,
          "prompt_id": pid, "elapsed_s": round(time.time() - started, 1)})


# --------------------------------------------------------------------------- #
# argparse
# --------------------------------------------------------------------------- #
def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="comfy.py",
        description="Talk to a local ComfyUI server over its HTTP API (images + 3D).",
        epilog="Every sub-command prints one JSON line as its last line of output; "
               "exit code is non-zero on failure.",
    )
    p.add_argument("--url", default=DEFAULT_URL, help=f"ComfyUI base URL (default {DEFAULT_URL})")
    sub = p.add_subparsers(dest="command", required=True)

    m = sub.add_parser("models", help="list model files per folder")
    m.add_argument("--folder", action="append", help="folder to list (repeatable)")
    m.set_defaults(func=cmd_models)

    t = sub.add_parser("t2i", help="text-to-image")
    t.add_argument("--prompt", required=True, help="positive prompt")
    t.add_argument("--out", required=True, help="absolute path of the PNG to write")
    t.add_argument("--negative", default="", help="negative prompt")
    t.add_argument("--w", type=int, default=1024, help="width (default 1024)")
    t.add_argument("--h", type=int, default=1024, help="height (default 1024)")
    t.add_argument("--steps", type=int, default=25, help="sampling steps (default 25)")
    t.add_argument("--seed", type=int, default=None, help="seed (default random)")
    t.add_argument("--cfg", type=float, default=None, help="CFG scale (default per model stack)")
    t.add_argument("--timeout", type=float, default=1800, help="seconds to wait (default 1800)")
    t.set_defaults(func=cmd_t2i)

    e = sub.add_parser("edit", help="instruction-based image edit / img2img")
    e.add_argument("--image", required=True, help="input image path")
    e.add_argument("--prompt", required=True, help="edit instruction")
    e.add_argument("--out", required=True, help="absolute path of the PNG to write")
    e.add_argument("--negative", default="", help="negative prompt")
    e.add_argument("--steps", type=int, default=20, help="sampling steps (default 20)")
    e.add_argument("--seed", type=int, default=None, help="seed (default random)")
    e.add_argument("--cfg", type=float, default=None, help="CFG scale")
    e.add_argument("--denoise", type=float, default=1.0, help="denoise strength (default 1.0)")
    e.add_argument("--timeout", type=float, default=1800, help="seconds to wait (default 1800)")
    e.set_defaults(func=cmd_edit)

    r = sub.add_parser("run", help="submit an API-format workflow JSON")
    r.add_argument("--workflow", required=True, help="path to API-format workflow .json")
    r.add_argument("--set", action="append", metavar="NODE.FIELD=VALUE",
                   help="override an input, e.g. --set 6.text=\"a cat\" (repeatable)")
    r.add_argument("--out", default=DEFAULT_OUTDIR, help=f"output directory (default {DEFAULT_OUTDIR})")
    r.add_argument("--timeout", type=float, default=1800, help="seconds to wait (default 1800)")
    r.set_defaults(func=cmd_run)

    i = sub.add_parser("img23d", help="image-to-3D mesh (Pixal3D+TRELLIS2 / Direct3D-V3)")
    i.add_argument("--image", required=True, help="input image path")
    i.add_argument("--out", required=True, help="absolute path of the .glb to write")
    i.add_argument("--pipeline", choices=sorted(IMG23D_WORKFLOWS) + ["trellis"], default="pixal3d",
                   help="pixal3d = Pixal3D+TRELLIS2 (texturiert), direct3d = Direct3D-V3+UltraTex, "
                        "trellis = alter handgebauter Graph")
    i.add_argument("--set", action="append", metavar="NODE.FIELD=VALUE",
                   help="Node-Input ueberschreiben, z.B. --set 3.steps=8 (wiederholbar)")
    i.add_argument("--quality", choices=["low", "medium", "high"], default="medium",
                   help="speed/quality preset (default medium)")
    i.add_argument("--steps", type=int, default=None, help="override sampling steps")
    i.add_argument("--seed", type=int, default=None, help="seed (default random)")
    i.add_argument("--timeout", type=float, default=2700, help="seconds to wait (default 2700)")
    i.set_defaults(func=cmd_img23d)
    return p


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    if getattr(args, "seed", None) is None and hasattr(args, "seed"):
        args.seed = secrets.randbelow(2 ** 31)
    try:
        args.func(args)
    except httpx.HTTPError as exc:
        fail(f"cannot reach ComfyUI at {args.url}: {exc}")
    except ComfyError as exc:
        fail(str(exc))
    except SystemExit:
        raise
    except Exception as exc:  # keep the JSON contract even on unexpected errors
        fail(f"{type(exc).__name__}: {exc}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
