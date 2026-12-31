load("board.star", "ARENA")
load("data.star", "GUARD_TIME", "MOVES", "SPECIES", "boost", "effectiveness")

# A script is f(ctx, world, spec, user, target, foe): spec is the move's entry in
# MOVES and foe the actor who owns target. It returns mutations and events.

def damage(world, spec, user, target, power, roll):
    you, them = SPECIES[user.get("species")], SPECIES[target.get("species")]
    out = fx.mul(fx.mul(power, you["attack"], them["defense"]), roll, 100)
    out = fx.mul(out, effectiveness(spec["type"], them["type"]), 100)
    out = fx.mul(out, boost(spec["type"], world.get_entity(ARENA).get("weather")), 100)
    if target.get("guard"):
        out = fx.div(out, 2, 1)
    return max(1, out)

def attempt(world, spec, user, target, power):
    """Rolls an attack: the hp it takes, or 0 for a miss."""
    if rng.int(1, 100) > spec.get("accuracy", 100):
        return 0
    return min(target.get("hp"), damage(world, spec, user, target, power, rng.int(90, 100)))

def wound(ctx, spec, user, target, foe, amount):
    """Takes amount from target. Exact numbers go to foe and the DM only."""
    if amount == 0:
        return [evt.public("missed", {"monster": user.id})]
    hp, hit = target.get("hp") - amount, ctx.next_event_id()
    out = [
        mut.set_prop(target, "hp", hp),
        mut.set_prop(target, "last_hit", hit),
        evt.scoped("damaged", {"monster": target.id, "amount": amount, "hp": hp, "by": "move"}, actors = [foe], roles = ["dm"], event_id = hit),
    ]
    if hp > 0 and not target.get("burned") and rng.int(1, 100) <= spec.get("burn_chance", 0):
        out += [mut.set_prop(target, "burned", True), evt.public("burned", {"monster": target.id}, caused_by = [hit])]
    return out

def strike(ctx, world, spec, user, target, foe):
    return wound(ctx, spec, user, target, foe, attempt(world, spec, user, target, spec["power"]))

def shell_guard(ctx, world, spec, user, target, foe):
    raised = ctx.next_event_id()
    return [
        mut.set_prop(user, "guard", True),
        evt.public("guard_up", {"monster": user.id}, event_id = raised),
        mut.schedule_event("guard_expires", ctx.time + GUARD_TIME, target_id = user, caused_by = [raised]),
    ]

def last_stand(ctx, world, spec, user, target, foe):
    """Hits harder the more hp its user has lost."""
    missing = user.get("max_hp") - user.get("hp")
    return wound(ctx, spec, user, target, foe, attempt(world, spec, user, target, 10 + fx.mul(missing, 50, user.get("max_hp"))))

def siphon(ctx, world, spec, user, target, foe):
    """Heals its user by half of the hp it takes."""
    amount = attempt(world, spec, user, target, spec["power"])
    heal = min(user.get("max_hp") - user.get("hp"), fx.div(amount, 2, 1))
    return [
        wound(ctx, spec, user, target, foe, amount),
        [mut.add(user, "hp", heal), evt.scoped("healed", {"monster": user.id, "amount": heal}, actors = [ctx.actor_id], roles = ["dm"])] if heal else None,
    ]

def call_weather(ctx, world, spec, user, target, foe):
    return [
        mut.set_prop(ARENA, "weather", spec["weather"]),
        evt.public("weather_changed", {"weather": spec["weather"]}, salience = 40),
    ]

SCRIPTS = {"shell_guard": shell_guard, "last_stand": last_stand, "siphon": siphon, "call_weather": call_weather}

def perform(ctx, world, move, user, target, foe):
    spec = MOVES[move]
    return SCRIPTS.get(spec.get("script"), strike)(ctx, world, spec, user, target, foe)

def guard_expires(ctx, world):
    return [
        mut.del_prop(ctx.event.target_id, "guard"),
        evt.public("guard_down", {"monster": ctx.event.target_id}),
    ]

def wear_of(rule, monster_type):
    """The share of max hp a weather or hazard costs a monster of this type, 0 for none."""
    return 0 if monster_type in rule.get("immune", []) else rule.get("wear", 0)

def wear_down(ctx, owner, m, causes, floor = 0):
    """m loses 1/wear of its max hp for each (cause, wear), never going below floor."""
    out, hp = [], m.get("hp")
    for cause, wear in causes:
        amount = min(hp - floor, fx.div(m.get("max_hp"), wear, 1)) if wear else 0
        if amount <= 0:
            continue
        hp -= amount
        hit = ctx.next_event_id()
        out += [
            mut.set_prop(m, "hp", hp),
            mut.set_prop(m, "last_hit", hit),
            evt.scoped("damaged", {"monster": m.id, "amount": amount, "hp": hp, "by": cause}, actors = [owner], roles = ["dm"], event_id = hit),
        ]
    return out
