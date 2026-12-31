load("board.star", "ARENA", "active", "foe_of", "players", "team", "trainer_id")
load("data.star", "SPECIES")

def own_monster(m):
    return lens.entity(m.id, "monster", {
        "species": m.get("species"),
        "hp": m.get("hp"),
        "max_hp": m.get("max_hp"),
        "burned": m.get("burned", False),
        "guard": m.get("guard", False),
        "moves": SPECIES[m.get("species")]["moves"],
    })

def seen_monster(m):
    """Exact hp becomes a band: 0, 25, 50, 75 or 100 percent, rounded up."""
    quarter = fx.div(m.get("hp") * 4 + m.get("max_hp") - 1, m.get("max_hp"), 1)
    return lens.entity(m.id, "monster", {
        "species": m.get("species"),
        "hp_pct": quarter * 25,
        "burned": m.get("burned", False),
        "guard": m.get("guard", False),
    })

def player_view(world, me):
    foe = foe_of(world, me)
    seen = active(world, foe)
    entities = [world.get_entity(ARENA), world.get_entity(trainer_id(me)), world.get_entity(trainer_id(foe))]
    entities += [own_monster(m) for m in team(world, me)] + [seen_monster(seen)]
    relations = list(world.out_edges(trainer_id(me), "owns")) + list(world.out_edges(trainer_id(me), "active"))
    relations += [lens.relation(trainer_id(foe), "active", seen.id)]
    return lens.view(entities = entities, relations = relations)

def spectator_view(world):
    """What both players can see: the arena and the monsters in play."""
    ps = players(world)
    return lens.view(
        entities = [world.get_entity(ARENA)] + [world.get_entity(trainer_id(p)) for p in ps] + [seen_monster(active(world, p)) for p in ps],
        relations = [r for p in ps for r in world.out_edges(trainer_id(p), "active")],
    )

def dm_view(world):
    trainers = [trainer_id(p) for p in players(world)]
    return lens.view(
        entities = [world.get_entity(ARENA)] + list(world.entities_by_kind("trainer")) + list(world.entities_by_kind("monster")),
        relations = [r for t in trainers for rel in ("active", "owns") for r in world.out_edges(t, rel)],
        actors = world.actors(),
    )

def project_view(ctx, world):
    if ctx.role == "player":
        return player_view(world, ctx.actor_id)
    if ctx.role == "dm":
        return dm_view(world)
    if ctx.role == "spectator":
        return spectator_view(world)
    return lens.view()

# Resolvers read only what the actor's own view shows.

def view_active(view, actor_id):
    """The monster an actor has in play, as shown in the view."""
    for r in view.relations:
        if r.rel_type == "active" and r.from_id == trainer_id(actor_id):
            return view.get_entity(r.to_id)

def moves(ctx, view):
    me = view_active(view, ctx.actor_id)
    return [m for m in me.get("moves") if not (m == "shell_guard" and me.get("guard"))]

def bench(ctx, view):
    out = view_active(view, ctx.actor_id).id
    mine = [r.to_id for r in view.relations if r.rel_type == "owns" and r.from_id == trainer_id(ctx.actor_id)]
    return [id for id in mine if id != out and view.get_entity(id).get("hp") > 0]

def monsters(ctx, view):
    return [e.id for e in view.entities if e.kind == "monster"]
