# A two-trainer battle with a referee and spectators. Trainers choose in secret;
# their choices run together as one turn.
#
# config: weather  one of WEATHERS, "clear" by default
#         teams    {actor_id: [{"species": ..., "hp": ..., "burned": ...}]}; the first
#                  monster starts in play, hp and burned are optional. By default
#                  each trainer draws TEAM_SIZE species, none of them twice.

load("board.star", "ARENA", "active", "foe_of", "players", "team", "trainer_id")
load("bots/greedy.star", "greedy")
load("data.star", "BURN_WEAR", "HAZARDS", "MOVES", "SPECIES", "TEAM_SIZE", "WEATHERS")
load("dm.star", "DM_VERBS", "hazard_expires")
load("lens.star", "bench", "monsters", "moves", "project_view")
load("moves.star", "guard_expires", "perform", "wear_down", "wear_of")

DM_ACTIONS = ["set_arena_weather", "override_prop", "inject_hazard"]

def init(ctx, world):
    ps = players(world)
    if len(ps) != 2:
        fail("monbattle needs exactly two actors with the role player")
    out = [mut.create(ARENA, "arena", {"weather": config.get("weather", "clear"), "hazards": {}})]
    drawn = rng.shuffle(sorted(SPECIES))
    for i, p in enumerate(ps):
        roster = config.get("teams", {}).get(p, [{"species": s} for s in drawn[i * TEAM_SIZE:(i + 1) * TEAM_SIZE]])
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
        needed, kind, delta = {p: ["switch_monster"] for p in fainted}, "replacement", 0
    else:
        needed, kind, delta = {p: ["use_move", "switch_monster"] for p in ps}, "turn", 1

    # A referee may act at any time and is never waited for.
    awaited = dict(needed, **{a.actor_id: DM_ACTIONS for a in world.actors() if a.role == "dm" and a.active})
    edits = [r for r in pending if r.role == "dm"]
    if edits:
        return gate.run("dm", 0, requests = edits, awaited = awaited)
    ready = [r for r in pending if r.actor_id in needed]
    if len(ready) < len(needed):
        return gate.wait(awaited)
    return gate.run(kind, delta, requests = ready, awaited = awaited)

def arbitrate(ctx, world, requests):
    """Switches first, then by the move's priority, then by speed. The seed settles ties."""
    def order(r):
        if r.verb == "switch_monster":
            return (0, 0, 0)
        if r.verb != "use_move":
            return (1, 0, 0)
        return (1, -MOVES[r.args["move"]].get("priority", 0), -SPECIES[active(world, r.actor_id).get("species")]["speed"])

    # Sorting by actor first keeps the order of arrival from mattering.
    return sorted(rng.shuffle(sorted(requests, key = lambda r: r.actor_id)), key = order)

def can_move(ctx, world):
    return active(world, ctx.actor_id).get("hp") > 0

def use_move(ctx, world, args):
    foe = foe_of(world, ctx.actor_id)
    user = active(world, ctx.actor_id)
    return [
        evt.public("used_move", {"trainer": ctx.actor_id, "monster": user.id, "move": args["move"]}),
        perform(ctx, world, args["move"], user, active(world, foe), foe),
    ]

def can_switch(ctx, world):
    out = active(world, ctx.actor_id).id
    return any([m.id != out and m.get("hp") > 0 for m in team(world, ctx.actor_id)])

def switch_monster(ctx, world, args):
    trainer, old, new = trainer_id(ctx.actor_id), active(world, ctx.actor_id), world.get_entity(args["monster"])
    if new.id == old.id or new.get("hp") == 0:
        return reject("that monster cannot take over")
    kind = SPECIES[new.get("species")]["type"]
    traps = [(h, wear_of(HAZARDS[h], kind)) for h in world.get_entity(ARENA).get("hazards") if HAZARDS[h]["on"] == "entry"]
    return [
        mut.unlink(trainer, "active", old),
        mut.link(trainer, "active", new),
        evt.public("switched", {"trainer": ctx.actor_id, "monster": new.id, "species": new.get("species")}, salience = 50),
        wear_down(ctx, ctx.actor_id, new, traps, floor = 1),  # knocking out is left to turns, which check for it
    ]

def default_action(ctx, world):
    """What an absent trainer does when the referee forces the step."""
    if ctx.role != "player":
        return None
    m = active(world, ctx.actor_id)
    if m.get("hp") > 0:
        return action("use_move", {"move": SPECIES[m.get("species")]["moves"][0]})
    return action("switch_monster", {"monster": [m.id for m in team(world, ctx.actor_id) if m.get("hp") > 0][0]})

def in_play(world):
    return [(p, m) for p, m in [(p, active(world, p)) for p in players(world)] if m.get("hp") > 0]

def status_burn(ctx, world):
    return [wear_down(ctx, p, m, [("burn", BURN_WEAR)]) for p, m in in_play(world) if m.get("burned")]

def arena_weather(ctx, world):
    arena = world.get_entity(ARENA)
    rules = [(arena.get("weather"), WEATHERS[arena.get("weather")])]
    rules += [(h, HAZARDS[h]) for h in arena.get("hazards") if HAZARDS[h]["on"] == "turn"]
    return [wear_down(ctx, p, m, [(name, wear_of(rule, SPECIES[m.get("species")]["type"])) for name, rule in rules]) for p, m in in_play(world)]

def faint_check(ctx, world):
    down = [(p, m) for p, m in [(p, active(world, p)) for p in players(world)] if m.get("hp") == 0]
    return [evt.public("fainted", {"trainer": p, "monster": m.id}, salience = 75, caused_by = [m.get("last_hit")] if m.get("last_hit") else []) for p, m in down]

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
    version = "1.0.0",
    entity_kinds = ["arena", "trainer", "monster"],
    init = init,
    check_gate = check_gate,
    arbitrate = arbitrate,
    validate = validate,
    project_view = project_view,
    default_action = default_action,
    bots = {"greedy": greedy},
    resolvers = {"moves": moves, "bench": bench, "monsters": monsters},
    verbs = [
        verb("use_move", use_move, roles = ["player"], can_use = can_move, params = [param.dynamic_enum("move", "moves")], description = "Attack, guard or change the weather."),
        verb("switch_monster", switch_monster, roles = ["player"], can_use = can_switch, params = [param.dynamic_enum("monster", "bench")], description = "Send another monster in."),
    ] + DM_VERBS,
    hooks = [hook("guard_expires", guard_expires), hook("hazard_expires", hazard_expires)],
    on_step_end = [
        hook("status_burn", status_burn, step_kinds = ["turn"]),
        hook("arena_weather", arena_weather, step_kinds = ["turn"]),
        hook("faint_check", faint_check, step_kinds = ["turn"]),
        hook("win_check", win_check, step_kinds = ["turn"]),
    ],
)
