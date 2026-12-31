# A torus of config.tiles tiles grazed by config.foragers foragers. The world
# can grow without a step, a view or a validation getting any slower.
#
# With exec_mode "sequential", the default, one hook moves all of them. With
# "simultaneous" every forager is an actor who acts at the same time as the others,
# and four of them contest each tile they come to. conflict_policy says who wins.

SIMULTANEOUS = config.get("exec_mode", "sequential") == "simultaneous"
TILES = config.get("tiles", 1000)
FORAGERS = config.get("foragers", 200 if SIMULTANEOUS else 100)
MAX_STEPS = config.get("max_steps", 5000000) # Starlark steps one call may take
FOOD, BITE, REGROW_TIME = 20, 3, 5

def tile_id(i):
    return "tile_%d" % (i % TILES)

def route(i, time):
    """Four go from tile to tile together, whether or not they get to eat."""
    return i // 4 * (4 * TILES // FORAGERS) + time

def init(ctx, world):
    width = 1
    while width * width < TILES:
        width += 1
    out = [mut.create(tile_id(i), "tile", {"food": FOOD}) for i in range(TILES)]
    for i in range(TILES):
        out += [mut.link(tile_id(i), "adjacent", tile_id(i + d)) for d in (1, -1, width, -width)]
    for i in range(FORAGERS):
        id = "forager_%d" % i
        out += [
            mut.create(id, "forager", {"eaten": 0}, tags = ["active"]),
            mut.spawn_actor(id, "forager", id),
            mut.link(id, "located_at", tile_id(route(i, 0) if SIMULTANEOUS else i * (TILES // FORAGERS))),
        ]
    return out

def check_gate(world, pending, controls):
    if not SIMULTANEOUS:
        return gate.run("turn", 1)
    if len(pending) < FORAGERS:
        return gate.wait(AWAITED)
    return gate.run("turn", 1, requests = pending)

def forage(ctx, world):
    out, bitten = [], {}
    for f in world.entities_by_tag("active"):
        here = world.out_edges(f.id, "located_at")[0].to_id
        dest = rng.choice(world.out_edges(here, "adjacent")).to_id
        out += [mut.unlink(f, "located_at", here), mut.link(f, "located_at", dest)]
        food = world.get_entity(dest).get("food") - bitten.get(dest, 0)
        bite = min(BITE, food)
        if bite > 0:
            bitten[dest] = bitten.get(dest, 0) + bite
            out += [
                mut.add(dest, "food", -bite),
                mut.add(f, "eaten", bite),
                mut.schedule_event("regrow", ctx.time + REGROW_TIME, target_id = dest, payload = {"food": bite}),
            ]
    return out

# ---- simultaneous mode: everybody goes one tile on, and eats ----

def number(actor_id):
    return int(actor_id[len("forager_"):])

def eat(ctx, world, bite = BITE, fence = False, more = lambda tile: None):
    here = world.out_edges(ctx.actor_id, "located_at")[0].to_id
    dest = tile_id(route(number(ctx.actor_id), ctx.time))
    bite = min(bite, world.get_entity(dest).get("food"))
    return [
        mut.unlink(ctx.actor_id, "located_at", here),
        mut.link(ctx.actor_id, "located_at", dest),
        mut.add(dest, "food", -bite, lock_key = "fence:" + dest if fence else None),
        mut.add(ctx.actor_id, "eaten", bite),
        mut.schedule_event("regrow", ctx.time + REGROW_TIME, target_id = dest, payload = {"food": bite}),
        more(dest),
    ]

def graze(ctx, world, args):
    """Two bites from one tile add up."""
    return eat(ctx, world)

def mark(ctx, world, args):
    """Two marks on one tile are a write_write conflict."""
    return eat(ctx, world, more = lambda tile: mut.set_prop(tile, "marked_by", ctx.actor_id))

def fence(ctx, world, args):
    """Two fences around one tile are a lock_contention."""
    return eat(ctx, world, fence = True)

def gorge(ctx, world, args):
    """All the food of a tile, so that one more bite overgrazes it: validate then rolls back."""
    return eat(ctx, world, bite = FOOD)

VERBS = [verb(name, f, roles = ["forager"]) for name, f in [("graze", graze), ("mark", mark), ("fence", fence), ("gorge", gorge)]]
AWAITED = {"forager_%d" % i: ["graze", "mark", "fence", "gorge"] for i in range(FORAGERS)} if SIMULTANEOUS else {}

def contest(ctx, view):
    """Of the four at a tile two graze, and the other two both mark or both fence it."""
    i = number(ctx.actor_id)
    return action("graze" if i % 4 < 2 else "mark" if i % 8 < 4 else "fence")

def regrow(ctx, world):
    return mut.add(ctx.event.target_id, "food", ctx.event.payload["food"])

def validate(world, dirty):
    for id in dirty.entity_ids:
        e = world.get_entity(id)
        if e and e.kind == "tile" and e.get("food") < 0:
            return id + " is overgrazed"

def project_view(ctx, world):
    """A forager sees itself and every tile within two hops."""
    located = list(world.out_edges(ctx.actor_id, "located_at"))
    seen, paths, frontier = {located[0].to_id: True}, [], [located[0].to_id]
    for _ in range(2):
        reached = [r for id in frontier for r in world.out_edges(id, "adjacent")]
        frontier = [r.to_id for r in reached if r.to_id not in seen]
        seen.update([(id, True) for id in frontier])
        paths += reached
    return lens.view(entities = [world.get_entity(id) for id in [ctx.actor_id] + list(seen)], relations = located + paths)

cartridge(
    name = "scale_grid",
    version = "0.2.0",
    entity_kinds = ["tile", "forager"],
    init = init,
    check_gate = check_gate,
    project_view = project_view,
    validate = validate,
    hooks = [hook("regrow", regrow)],
    max_steps = MAX_STEPS,
    exec_mode = "simultaneous" if SIMULTANEOUS else "sequential",
    conflict_policy = config.get("conflict_policy", "builtin:first_wins"),
    verbs = VERBS if SIMULTANEOUS else [],
    bots = {"contest": contest} if SIMULTANEOUS else {},
    on_step_end = [] if SIMULTANEOUS else [hook("forage", forage, step_kinds = ["turn"])],
)
