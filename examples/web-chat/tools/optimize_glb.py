"""
GLB/GLTF optimieren: importieren, optional dezimieren, neu exportieren.

Aufruf:
  python tools/blender.py --script tools/optimize_glb.py ^
      --arg in=C:/AI/Studio/generated/demo/mesh.glb ^
      --arg out=C:/AI/Studio/generated/demo/mesh_small.glb ^
      --arg ratio=0.25
"""
import json
import os
import sys

import bpy

args = {}
if "--" in sys.argv:
    try:
        args = json.loads(sys.argv[sys.argv.index("--") + 1])
    except Exception:
        args = {}

src = os.path.abspath(args["in"])
dst = os.path.abspath(args.get("out") or os.path.splitext(src)[0] + "_opt.glb")
ratio = float(args.get("ratio", "0.25"))
os.makedirs(os.path.dirname(dst), exist_ok=True)

bpy.ops.wm.read_factory_settings(use_empty=True)
bpy.ops.import_scene.gltf(filepath=src)

meshes = [o for o in bpy.context.scene.objects if o.type == "MESH"]
tris_before = 0
for o in meshes:
    o.select_set(True)
    tris_before += len(o.data.loop_triangles) if o.data.loop_triangles else len(o.data.polygons)
    o.data.calc_loop_triangles()
    tris_before = sum(len(m.data.loop_triangles) for m in meshes)

if ratio < 1.0:
    for o in meshes:
        bpy.context.view_layer.objects.active = o
        m = o.modifiers.new("Decimate", "DECIMATE")
        m.ratio = ratio
        bpy.ops.object.modifier_apply(modifier=m.name)

tris_after = sum(len(o.data.loop_triangles) for o in meshes if (o.data.calc_loop_triangles() or True))
bpy.ops.object.select_all(action="SELECT")
bpy.ops.export_scene.gltf(
    filepath=dst,
    export_format="GLB",
    use_selection=True,
    export_apply=True,
    export_yup=True,
)
print("GLB_OK", dst, os.path.getsize(dst), "tris", tris_before, "->", tris_after)
