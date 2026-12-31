# greedy hits as hard as it can. It is told nothing but its own view: the species
# in play are public, and what a species can do is in the rulebook.

load("../board.star", "ARENA", "trainer_id")
load("../data.star", "MOVES", "SPECIES", "boost", "effectiveness")
load("../lens.star", "view_active")

def foe_in_play(ctx, view):
    for r in view.relations:
        if r.rel_type == "active" and r.from_id != trainer_id(ctx.actor_id):
            return view.get_entity(r.to_id)

def expected_damage(move, me, foe, weather):
    spec, you, them = MOVES[move], SPECIES[me.get("species")], SPECIES[foe.get("species")]
    power = spec.get("estimate", spec.get("power", 0))
    if move == "last_stand":
        power += fx.mul(me.get("max_hp") - me.get("hp"), 50, me.get("max_hp"))
    out = fx.mul(power * spec.get("accuracy", 100), you["attack"], them["defense"])
    return fx.mul(fx.mul(out, effectiveness(spec["type"], them["type"]), 100), boost(spec["type"], weather), 100)

def best(options):
    """The option with the highest score; equal ones are settled by the seed."""
    top = max([score for score, _ in options])
    return rng.choice([o for o in options if o[0] == top])

def greedy(ctx, view):
    choices = {a.verb: a.choices for a in view.affordances}
    me, foe, weather = view_active(view, ctx.actor_id), foe_in_play(ctx, view), view.get_entity(ARENA).get("weather")

    if "use_move" not in choices:
        score, pick = best([
            (max([expected_damage(m, view.get_entity(id), foe, weather) for m in view.get_entity(id).get("moves")]), id)
            for id in choices["switch_monster"]["monster"]
        ])
        why = "replace: %s hits %s hardest, score %d" % (view.get_entity(pick).get("species"), foe.get("species"), score)
        return action("switch_monster", {"monster": pick}, rationale = why)

    legal = choices["use_move"]["move"]
    if "shell_guard" in legal and me.get("hp") * 2 <= me.get("max_hp") and foe.get("hp_pct") > 50:
        return action("use_move", {"move": "shell_guard"}, rationale = "guard: at most half of my hp left against a healthy %s" % foe.get("species"))
    score, move = best([(expected_damage(m, me, foe, weather), m) for m in legal])
    why = "max_damage: %s against %s, score %d, type %d%%" % (move, foe.get("species"), score, effectiveness(MOVES[move]["type"], SPECIES[foe.get("species")]["type"]))
    return action("use_move", {"move": move}, rationale = why)
