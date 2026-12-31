# A minimal two-trainer battle: two species, four moves.
#
# config: weather  "clear" (default) or "storm"
#         teams    {actor_id: [{"species": ..., "hp": ..., "burned": ...}]}; the
#                  first monster starts in play, hp and burned are optional

load("board.star", "ARENA", "active", "foe_of", "players", "team", "trainer_id")
load("data.star", "BURN_SHARE", "SPECIES", "STORM_SHARE")
load("lens.star", "bench", "moves", "project_view")
load("moves.star", "guard_expires", "perform")

def init(ctx, world):
    ps = players(world)
    if len(ps) != 2:
        fail("monbattle needs exactly two actors with the role player")
    out = [mut.create(ARENA, "arena", {"weather": config.get("weather", "clear")})]
    for i, p in enumerate(ps):
        names = sorted(SPECIES)[i:] + sorted(SPECIES)[:i]
        roster = config.get("teams", {}).get(p, [{"species": s} for s in names])
        out.append(mut.create(trainer_id(p), "trainer", {"actor": p}))
        for n, m in enumerate(roster):
            id, full = ctx.alloc_id("mon"), SPECIES[m["species"]]["hp"]
            out += [
                mut.create(id, "monster", {"species": m["species"], "hp": m.get("hp", full), "max_hp": full, "burned": m.get("burned", False)}),
                mut.link(trainer_id(p), "owns", id),
                mut.link(trainer_id(p), "active", id) if n == 0 else None,
            ]
    return out

def check_gate(world, pending, controls):
    winner = world.get_entity(ARENA).get("winner")
    if winner:
        return gate.ended(winner)
    ps = players(world)
    fainted = [p for p in ps if active(world, p).get("hp") == 0]
    if fainted:
        awaited, kind, delta = {p: ["switch_monster"] for p in fainted}, "replacement", 0
    else:
        awaited, kind, delta = {p: ["use_move", "switch_monster"] for p in ps}, "turn", 1
    ready = [r for r in pending if r.actor_id in awaited]
    if len(ready) < len(awaited):
        return gate.wait(awaited)
    return gate.run(kind, delta, requests = ready, awaited = awaited)

def arbitrate(ctx, world, requests):
    """Switches come first, then faster monsters."""
    def order(r):
        speed = SPECIES[active(world, r.actor_id).get("species")]["speed"]
        return (0 if r.verb == "switch_monster" else 1, -speed, r.actor_id)

    return sorted(requests, key = order)

def can_move(ctx, world):
    return active(world, ctx.actor_id).get("hp") > 0

def use_move(ctx, world, args):
    foe = foe_of(world, ctx.actor_id)
    user = active(world, ctx.actor_id)
    result = perform(ctx, args["move"], user, active(world, foe), foe)
    if type(result) != "list":
        return result
    return [evt.public("used_move", {"trainer": ctx.actor_id, "monster": user.id, "move": args["move"]})] + result

def switch_monster(ctx, world, args):
    trainer, old, new = trainer_id(ctx.actor_id), active(world, ctx.actor_id), world.get_entity(args["monster"])
    if new.id == old.id or new.get("hp") == 0:
        return reject("that monster cannot take over")
    return [
        mut.unlink(trainer, "active", old),
        mut.link(trainer, "active", new),
        evt.public("switched", {"trainer": ctx.actor_id, "monster": new.id, "species": new.get("species")}, salience = 50),
    ]

def wear_down(ctx, world, share, cause, applies):
    """Every active monster that applies() loses 1/share of its max hp, never going below 0."""
    out = []
    for p in players(world):
        m = active(world, p)
        if m.get("hp") == 0 or not applies(m):
            continue
        hit = ctx.next_event_id()
        hp = max(0, m.get("hp") - fx.div(m.get("max_hp"), share, 1))
        out += [
            mut.set_prop(m, "hp", hp),
            mut.set_prop(m, "last_hit", hit),
            evt.scoped("damaged", {"monster": m.id, "amount": m.get("hp") - hp, "hp": hp, "by": cause}, actors = [p], roles = ["dm"], event_id = hit),
        ]
    return out

def status_burn(ctx, world):
    return wear_down(ctx, world, BURN_SHARE, "burn", lambda m: m.get("burned"))

def arena_weather(ctx, world):
    if world.get_entity(ARENA).get("weather") == "storm":
        return wear_down(ctx, world, STORM_SHARE, "storm", lambda m: True)

def faint_check(ctx, world):
    return [
        evt.public("fainted", {"trainer": p, "monster": active(world, p).id}, salience = 75, caused_by = [active(world, p).get("last_hit")])
        for p in players(world)
        if active(world, p).get("hp") == 0
    ]

def win_check(ctx, world):
    standing = [p for p in players(world) if any([m.get("hp") > 0 for m in team(world, p)])]
    if len(standing) == 2:
        return None
    winner = standing[0] if standing else "draw"
    return [mut.set_prop(ARENA, "winner", winner), evt.public("match_over", {"winner": winner}, salience = 100)]

def validate(world, dirty):
    for id in dirty.entity_ids:
        e = world.get_entity(id)
        if e and e.kind == "monster" and (e.get("hp") < 0 or e.get("hp") > e.get("max_hp")):
            return "%s has %d hp" % (id, e.get("hp"))

cartridge(
    name = "monbattle",
    version = "0.1.0",
    entity_kinds = ["arena", "trainer", "monster"],
    init = init,
    check_gate = check_gate,
    arbitrate = arbitrate,
    validate = validate,
    project_view = project_view,
    resolvers = {"moves": moves, "bench": bench},
    verbs = [
        verb("use_move", use_move, roles = ["player"], can_use = can_move, params = [param.dynamic_enum("move", "moves")]),
        verb("switch_monster", switch_monster, roles = ["player"], params = [param.dynamic_enum("monster", "bench")]),
    ],
    hooks = [hook("guard_expires", guard_expires)],
    on_step_end = [
        hook("status_burn", status_burn, step_kinds = ["turn"]),
        hook("arena_weather", arena_weather, step_kinds = ["turn"]),
        hook("faint_check", faint_check, step_kinds = ["turn"]),
        hook("win_check", win_check, step_kinds = ["turn"]),
    ],
)
