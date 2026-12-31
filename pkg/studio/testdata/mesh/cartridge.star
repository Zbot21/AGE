# Many nodes with many links, of which few change in each step. For measuring how long
# it takes to look through a long run of a large world.
#
# config: nodes, links (of each node), events (of each step)

NODES, LINKS, EVENTS = config.get("nodes", 100), config.get("links", 0), config.get("events", 1)
MOVED = 5

def node(i):
    return "node_%d" % (i % NODES)

def init(ctx, world):
    side = 1
    while side * side < NODES:
        side += 1
    return [
        [mut.create(node(i), "node", {"x": i % side, "y": i // side, "moves": 0}) for i in range(NODES)],
        [mut.link(node(i), "near", node(i + d + 1), {"since": 0}) for i in range(NODES) for d in range(LINKS)],
    ]

def check_gate(world, pending, controls):
    return gate.run("tick" if world.step() % 50 else "tock", 1)

def drift(ctx, world):
    first = ctx.step * 7919 * MOVED
    out = [mut.add(node(first + i), "moves", 1) for i in range(MOVED)]
    if LINKS:
        out += [mut.set_rel_meta(node(first + i), "near", node(first + i + 1), {"since": ctx.step}) for i in range(MOVED)]
    return out + [evt.public("drifted", {"first": node(first + i)}, salience = 90 if ctx.step % 100 == 0 and i == 0 else 10) for i in range(EVENTS)]

def project_view(ctx, world):
    fail("nobody looks at this world")

cartridge(name = "mesh", version = "1", init = init, check_gate = check_gate, project_view = project_view, on_step_end = [hook("drift", drift, step_kinds = ["tick", "tock"])])
