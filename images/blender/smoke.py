"""Render a small test scene with Cycles on the CPU.

    blender -b --factory-startup -P smoke.py -- OUTPUT.png [WIDTH HEIGHT SAMPLES]

Prints one line "RENDER_SECONDS=<seconds> THREADS=<threads>" when it is done.
"""

import sys
import time

import bpy

args = sys.argv[sys.argv.index("--") + 1:] if "--" in sys.argv else []
output = args[0] if args else "/workspace/blender-smoke.png"
width, height, samples = (int(a) for a in (args[1:4] + ["640", "360", "16"][len(args[1:4]):]))

bpy.ops.wm.read_factory_settings(use_empty=True)
scene = bpy.context.scene

bpy.ops.mesh.primitive_plane_add(size=20)
bpy.ops.mesh.primitive_monkey_add(location=(0, 0, 1))
monkey = bpy.context.object
bpy.ops.object.shade_smooth()
material = bpy.data.materials.new("orange")
material.use_nodes = True
shader = material.node_tree.nodes.get("Principled BSDF")
if shader:
    shader.inputs["Base Color"].default_value = (0.9, 0.35, 0.05, 1)
monkey.data.materials.append(material)

bpy.ops.object.light_add(type="AREA", location=(3, -3, 5))
bpy.context.object.data.energy = 800
bpy.context.object.data.size = 4
bpy.ops.object.camera_add(location=(4.6, -4.6, 3.4))
scene.camera = bpy.context.object
target = bpy.data.objects.new("target", None)
target.location = (0, 0, 0.9)
scene.collection.objects.link(target)
aim = scene.camera.constraints.new("TRACK_TO")
aim.target = target
aim.track_axis = "TRACK_NEGATIVE_Z"
aim.up_axis = "UP_Y"

scene.world = bpy.data.worlds.new("world")
scene.world.color = (0.05, 0.07, 0.1)

scene.render.engine = "CYCLES"
scene.cycles.device = "CPU"
scene.cycles.samples = samples
scene.cycles.use_denoising = False
scene.render.resolution_x = width
scene.render.resolution_y = height
scene.render.resolution_percentage = 100
scene.render.image_settings.file_format = "PNG"
scene.render.filepath = output

begin = time.time()
bpy.ops.render.render(write_still=True)
print("RENDER_SECONDS=%.2f THREADS=%d" % (time.time() - begin, scene.render.threads))
