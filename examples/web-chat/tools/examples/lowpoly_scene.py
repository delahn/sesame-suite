"""
Beispiel: Low-Poly-Insel mit Palme, Wasser und Sonnenuntergang, gerendert mit EEVEE.

Aufruf:
  <ARBEITSORDNER>\\venv\\Scripts\\python.exe <ARBEITSORDNER>\\tools\\blender.py ^
      --script <ARBEITSORDNER>\\tools\\examples\\lowpoly_scene.py ^
      --arg out=C:/AI/Studio/generated/demo/insel.png

Alle Ausgaben landen dort, wo --arg out hinzeigt (PNG) plus eine .blend daneben.
"""
import json
import math
import os
import sys

import bpy

# --- Argumente (alles nach "--") ---------------------------------------------
args = {}
if "--" in sys.argv:
    try:
        args = json.loads(sys.argv[sys.argv.index("--") + 1])
    except Exception:
        args = {}
out_png = args.get("out", r"<ARBEITSORDNER>\generated\demo\insel.png")
out_png = os.path.abspath(out_png)
os.makedirs(os.path.dirname(out_png), exist_ok=True)


def reset():
    bpy.ops.wm.read_factory_settings(use_empty=True)


def mat(name, color, rough=0.6, metal=0.0, emit=None):
    m = bpy.data.materials.new(name)
    m.use_nodes = True
    bsdf = m.node_tree.nodes["Principled BSDF"]
    bsdf.inputs["Base Color"].default_value = (*color, 1)
    bsdf.inputs["Roughness"].default_value = rough
    bsdf.inputs["Metallic"].default_value = metal
    if emit:
        bsdf.inputs["Emission Color"].default_value = (*emit, 1)
        bsdf.inputs["Emission Strength"].default_value = 2.0
    return m


def cube(loc, scale, material, rot=(0, 0, 0), name="Cube"):
    bpy.ops.mesh.primitive_cube_add(size=1, location=loc, rotation=rot)
    o = bpy.context.object
    o.name = name
    o.scale = scale
    o.data.materials.append(material)
    return o


def sphere(loc, r, material, name="Sph"):
    bpy.ops.mesh.primitive_uv_sphere_add(segments=24, ring_count=12, radius=r, location=loc)
    o = bpy.context.object
    o.name = name
    o.data.materials.append(material)
    bpy.ops.object.shade_smooth()
    return o


def cyl(loc, r, depth, material, name="Cyl", rot=(0, 0, 0)):
    bpy.ops.mesh.primitive_cylinder_add(vertices=8, radius=r, depth=depth, location=loc, rotation=rot)
    o = bpy.context.object
    o.name = name
    o.data.materials.append(material)
    return o


reset()

# --- Farben ------------------------------------------------------------------
sand = mat("Sand", (0.86, 0.74, 0.52))
grass = mat("Gras", (0.24, 0.55, 0.30))
trunk = mat("Stamm", (0.36, 0.24, 0.14))
leaf = mat("Blatt", (0.18, 0.62, 0.34))
water = mat("Wasser", (0.02, 0.13, 0.24), rough=0.12, metal=0.15)
rock = mat("Fels", (0.42, 0.42, 0.46), rough=0.9)

# --- Insel -------------------------------------------------------------------
cyl((0, 0, -0.35), 6.0, 0.7, sand, "Insel", rot=(0, 0, 0))
bpy.context.object.scale = (1, 0.92, 1)
cyl((0, 0, 0.02), 5.4, 0.12, grass, "Rasen")

# --- Wasser ------------------------------------------------------------------
bpy.ops.mesh.primitive_plane_add(size=60, location=(0, 0, -0.78))
sea = bpy.context.object
sea.name = "Meer"
sea.data.materials.append(water)

# --- Palme -------------------------------------------------------------------
cyl((1.4, -0.6, 1.9), 0.16, 3.6, trunk, "Palmenstamm", rot=(math.radians(6), 0, 0))
for i in range(7):
    ang = i * (2 * math.pi / 7)
    bpy.ops.mesh.primitive_plane_add(size=1.9, location=(1.4 + math.cos(ang) * 0.85, -0.6 + math.sin(ang) * 0.85, 3.75),
                                     rotation=(math.radians(-18), 0, ang))
    f = bpy.context.object
    f.name = f"Blatt{i}"
    f.scale = (1, 0.32, 1)
    f.data.materials.append(leaf)

# --- Felsen ------------------------------------------------------------------
for loc, s in [((-2.6, 1.2, 0.25), (1.0, 0.9, 0.7)), ((-1.8, 2.0, 0.12), (0.6, 0.5, 0.4)), ((3.2, 1.6, 0.2), (0.8, 0.7, 0.5))]:
    cube(loc, s, rock, rot=(0.1 * loc[0], 0.05 * loc[1], 0.4), name="Fels")

# --- Sonne (Emissionskugel) ---------------------------------------------------
sun = sphere((-30, 22, 20), 1.8, mat("Sonne", (1.0, 0.62, 0.28), emit=(1.0, 0.55, 0.22)), "Sonnenscheibe")

# --- Licht & Kamera -----------------------------------------------------------
bpy.ops.object.light_add(type="SUN", location=(-6, 8, 14))
key = bpy.context.object
key.data.energy = 4.0
key.data.angle = math.radians(3)
key.data.color = (1.0, 0.78, 0.55)
key.rotation_euler = (math.radians(62), 0, math.radians(-40))

fill = bpy.ops.object.light_add(type="AREA", location=(9, -6, 4))
fl = bpy.context.object
fl.data.energy = 260
fl.data.size = 12
fl.data.color = (0.55, 0.68, 1.0)

world = bpy.data.worlds.new("Himmel")
bpy.context.scene.world = world
world.use_nodes = True
nt = world.node_tree
bg = nt.nodes["Background"]
bg.inputs[0].default_value = (0.075, 0.115, 0.22, 1.0)
bg.inputs[1].default_value = 1.0

bpy.ops.object.camera_add(location=(13, -16, 4.6))
cam = bpy.context.object
cam.data.lens = 38
target = bpy.data.objects.new("Ziel", None)
bpy.context.collection.objects.link(target)
target.location = (0, 0, 2.1)
con = cam.constraints.new("TRACK_TO")
con.target = target
con.track_axis = "TRACK_NEGATIVE_Z"
con.up_axis = "UP_Y"
bpy.context.scene.camera = cam

# --- Render ------------------------------------------------------------------
scene = bpy.context.scene
scene.render.engine = "BLENDER_EEVEE"
scene.render.resolution_x = int(args.get("width", 1280))
scene.render.resolution_y = int(args.get("height", 720))
scene.render.film_transparent = False
scene.render.image_settings.file_format = "PNG"
scene.render.filepath = out_png
scene.view_settings.view_transform = "Standard"
scene.view_settings.look = "None"
scene.view_settings.exposure = 0.15

bpy.ops.wm.save_as_mainfile(filepath=os.path.splitext(out_png)[0] + ".blend")
bpy.ops.render.render(write_still=True)
print("RENDER_OK", out_png, os.path.getsize(out_png))
