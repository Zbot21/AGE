# A torus of config.tiles tiles grazed by config.foragers foragers. The world
# can grow without a step, a view or a validation getting any slower.

TILES = config.get("tiles", 1000)
FORAGERS = config.get("foragers", 100)
MAX_STEPS = config.get("max_steps", 5000000) # Starlark steps one call may take
FOOD, BITE, REGROW_TIME = 20, 3, 5

def tile_id(i):
    return "tile_%d" % (i % TILES)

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
            mut.link(id, "located_at", tile_id(i * (TILES // FORAGERS))),
        ]
    return out

def check_gate(world, pending, controls):
    return gate.run("turn", 1)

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
    version = "0.1.0",
    entity_kinds = ["tile", "forager"],
    init = init,
    check_gate = check_gate,
    project_view = project_view,
    validate = validate,
    hooks = [hook("regrow", regrow)],
    max_steps = MAX_STEPS,
    on_step_end = [hook("forage", forage, step_kinds = ["turn"])],
)
