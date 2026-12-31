# Many motes of which few move in each step. For testing long runs of large worlds.

MOTES = config.get("motes", 100)
MOVED = 5

def init(ctx, world):
    return [mut.create("mote_%d" % i, "mote", {"at": i, "moves": 0}) for i in range(MOTES)]

def check_gate(world, pending, controls):
    return gate.run("tick", 1)

def drift(ctx, world):
    ids = ["mote_%d" % (ctx.step * 7919 * MOVED % MOTES + i) for i in range(MOVED)]
    out = [mut.add(id, "moves", 1) for id in ids if world.get_entity(id)]
    out.append(evt.public("drifted", {"first": ids[0]}, salience = 90 if ctx.step % 100 == 0 else 60 if ctx.step % 10 == 0 else 10))
    return out

def project_view(ctx, world):
    return lens.view()

cartridge(
    name = "drift",
    version = "1",
    init = init,
    check_gate = check_gate,
    project_view = project_view,
    on_step_end = [hook("drift", drift, step_kinds = ["tick"])],
)
