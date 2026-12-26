"""
Schnelle Vorschau eines GLB/GLTF/FBX/OBJ: importieren, Kamera automatisch setzen, rendern.

  python tools/blender.py --script tools/preview_mesh.py ^
      --arg in=C:/AI/Studio/generated/demo/mesh.glb --arg out=C:/AI/Studio/generated/demo/preview.png
"""
import json
import math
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
out = os.path.abspath(args.get("out") or os.path.splitext(src)[0] + "_preview.png")
size = int(args.get("size", 800))
os.makedirs(os.path.dirname(out), exist_ok=True)

bpy.ops.wm.read_factory_settings(use_empty=True)
ext = os.path.splitext(src)[1].lower()
if ext in (".glb", ".gltf"):
    bpy.ops.import_scene.gltf(filepath=src)
elif ext == ".fbx":
    bpy.ops.import_scene.fbx(filepath=src)
elif ext == ".obj":
    bpy.ops.wm.obj_import(filepath=src)
elif ext == ".stl":
    bpy.ops.wm.stl_import(filepath=src)
else:
    raise SystemExit(f"unbekanntes Format: {ext}")

objs = [o for o in bpy.context.scene.objects if o.type == "MESH"]
if not objs:
    raise SystemExit("keine Meshes importiert")

# Bounding-Box in Weltkoordinaten
xs, ys, zs = [], [], []
for o in objs:
    for c in o.bound_box:
        w = o.matrix_world @ __import__("mathutils").Vector(c)
        xs.append(w.x); ys.append(w.y); zs.append(w.z)
cx, cy, cz = (min(xs) + max(xs)) / 2, (min(ys) + max(ys)) / 2, (min(zs) + max(zs)) / 2
span = max(max(xs) - min(xs), max(ys) - min(ys), max(zs) - min(zs), 0.001)

bpy.ops.object.camera_add(location=(cx + span * 1.5, cy - span * 1.9, cz + span * 0.9))
cam = bpy.context.object
cam.data.lens = 45
tgt = bpy.data.objects.new("tgt", None)
bpy.context.collection.objects.link(tgt)
tgt.location = (cx, cy, cz)
con = cam.constraints.new("TRACK_TO")
con.target = tgt
con.track_axis = "TRACK_NEGATIVE_Z"
con.up_axis = "UP_Y"
bpy.context.scene.camera = cam

bpy.ops.object.light_add(type="AREA", location=(cx + span, cy - span, cz + span * 1.4))
l = bpy.context.object
l.data.energy = 800 * max(span, 1)
l.data.size = span * 2
bpy.ops.object.light_add(type="SUN", location=(cx - span, cy + span, cz + span))
s = bpy.context.object
s.data.energy = 3.0
s.rotation_euler = (math.radians(55), 0, math.radians(-35))

w = bpy.data.worlds.new("w")
bpy.context.scene.world = w
w.use_nodes = True
w.node_tree.nodes["Background"].inputs[0].default_value = (0.05, 0.06, 0.09, 1)
w.node_tree.nodes["Background"].inputs[1].default_value = 1.0

sc = bpy.context.scene
sc.render.engine = "BLENDER_EEVEE"
sc.render.resolution_x = size
sc.render.resolution_y = size
sc.render.filepath = out
bpy.ops.render.render(write_still=True)
print("PREVIEW_OK", out, os.path.getsize(out))
