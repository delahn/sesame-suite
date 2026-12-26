"""
FBX/BVH -> Blender-Szene, .blend + .glb + Vorschau-PNG.

  blender -b --python fbx_to_glb.py -- {"in": "C:/.../anim.fbx", "out": "C:/AI/Studio/generated/<sid>/anim"}
"""
import json
import math
import os
import sys

import bpy
from mathutils import Vector

args = {}
if "--" in sys.argv:
    try:
        args = json.loads(sys.argv[sys.argv.index("--") + 1])
    except Exception:
        args = {}

src = os.path.abspath(args["in"])
out_dir = os.path.abspath(args.get("out") or os.path.dirname(src))
os.makedirs(out_dir, exist_ok=True)
base = os.path.splitext(os.path.basename(src))[0]

bpy.ops.wm.read_factory_settings(use_empty=True)

ext = os.path.splitext(src)[1].lower()
if ext == ".fbx":
    bpy.ops.import_scene.fbx(filepath=src)
elif ext == ".bvh":
    bpy.ops.import_anim.bvh(filepath=src)
elif ext in (".glb", ".gltf"):
    bpy.ops.import_scene.gltf(filepath=src)
else:
    raise SystemExit(f"nicht unterstützt: {ext}")

meshes = [o for o in bpy.context.scene.objects if o.type == "MESH"]
arms = [o for o in bpy.context.scene.objects if o.type == "ARMATURE"]

# Nur Skelett importiert (Motion-Capture-FBX ohne Mesh): Stabfigur aus den Knochen bauen,
# damit die Vorschau etwas zeigt.
if not meshes and arms:
    arm = arms[0]
    scene = bpy.context.scene
    scene.frame_set(int(scene.frame_start) + max(0, (int(scene.frame_end) - int(scene.frame_start)) // 2))
    deps = bpy.context.evaluated_depsgraph_get()
    arm_eval = arm.evaluated_get(deps)
    verts: list[tuple[float, float, float]] = []
    faces: list[tuple[int, int, int, int]] = []
    import mathutils

    def add_capsule(p0, p1, radius=0.025):
        p0 = mathutils.Vector(p0)
        p1 = mathutils.Vector(p1)
        axis = p1 - p0
        length = axis.length
        if length < 1e-6:
            return
        # einfacher Quader zwischen den Punkten (8 Ecken, 6 Flächen)
        side = axis.normalized().cross(mathutils.Vector((0, 1, 0)))
        if side.length < 1e-4:
            side = axis.normalized().cross(mathutils.Vector((1, 0, 0)))
        side.normalize()
        up = axis.normalized().cross(side).normalized()
        base = len(verts)
        for p in (p0, p1):
            for sy, sz in ((-1, -1), (1, -1), (1, 1), (-1, 1)):
                q = p + side * (radius * sy) + up * (radius * sz)
                verts.append((q.x, q.y, q.z))
        faces.extend([(base, base + 1, base + 2, base + 3),
                      (base + 4, base + 7, base + 6, base + 5),
                      (base, base + 4, base + 5, base + 1),
                      (base + 1, base + 5, base + 6, base + 2),
                      (base + 2, base + 6, base + 7, base + 3),
                      (base + 3, base + 7, base + 4, base)])

    for pb in arm_eval.pose.bones:
        mw = arm_eval.matrix_world
        add_capsule(mw @ pb.head, mw @ pb.tail, radius=0.03 if pb.parent else 0.045)
    mesh = bpy.data.meshes.new("SkeletonMesh")
    mesh.from_pydata(verts, [], faces)
    mesh.update()
    obj = bpy.data.objects.new("Skeleton", mesh)
    bpy.context.collection.objects.link(obj)
    mat = bpy.data.materials.new("SkeletonMat")
    mat.use_nodes = True
    bsdf = mat.node_tree.nodes["Principled BSDF"]
    bsdf.inputs["Base Color"].default_value = (0.85, 0.55, 0.25, 1)
    bsdf.inputs["Roughness"].default_value = 0.45
    obj.data.materials.append(mat)
    meshes = [obj]
    print("HINWEIS: nur Skelett im FBX - Vorschau zeigt eine Stabfigur")


blend_path = os.path.join(out_dir, base + ".blend")
bpy.ops.wm.save_as_mainfile(filepath=blend_path)

glb_path = os.path.join(out_dir, base + ".glb")
bpy.ops.object.select_all(action="SELECT")
bpy.ops.export_scene.gltf(filepath=glb_path, export_format="GLB", use_selection=True,
                          export_apply=False, export_animations=True, export_yup=True)

# Vorschau rendern
objs = [o for o in bpy.context.scene.objects if o.type in ("MESH", "ARMATURE")]
if objs:
    xs, ys, zs = [], [], []
    for o in objs:
        for c in o.bound_box:
            w = o.matrix_world @ Vector(c)
            xs.append(w.x); ys.append(w.y); zs.append(w.z)
    cx, cy, cz = (min(xs) + max(xs)) / 2, (min(ys) + max(ys)) / 2, (min(zs) + max(zs)) / 2
    span = max(max(xs) - min(xs), max(ys) - min(ys), max(zs) - min(zs), 0.5)
    bpy.ops.object.camera_add(location=(cx + span * 1.6, cy - span * 2.0, cz + span * 0.8))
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
    light = bpy.context.object
    light.data.energy = 700 * max(span, 1.0)
    light.data.size = span * 2

    world = bpy.data.worlds.new("w")
    bpy.context.scene.world = world
    world.use_nodes = True
    world.node_tree.nodes["Background"].inputs[0].default_value = (0.06, 0.07, 0.1, 1)

    sc = bpy.context.scene
    sc.render.engine = "BLENDER_EEVEE"
    sc.render.resolution_x = 800
    sc.render.resolution_y = 800
    sc.render.filepath = os.path.join(out_dir, base + "_preview.png")
    bpy.ops.render.render(write_still=True)

print("FBX2GLB_OK", glb_path, os.path.getsize(glb_path))
