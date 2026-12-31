load("data.star", "GUARD_TIME", "MOVES", "SPECIES")

def strike(ctx, user, target, foe, power, burns = False):
    """Hits target, owned by the actor foe. Exact numbers go to foe and the DM only."""
    atk, dfn = SPECIES[user.get("species")]["attack"], SPECIES[target.get("species")]["defense"]
    damage = fx.mul(fx.mul(power, atk, dfn), rng.int(90, 100), 100)
    if target.get("guard"):
        damage = fx.div(damage, 2, 1)
    damage = max(1, damage)
    hp = max(0, target.get("hp") - damage)
    hit = ctx.next_event_id()
    out = [
        mut.set_prop(target, "hp", hp),
        mut.set_prop(target, "last_hit", hit),
        evt.scoped("damaged", {"monster": target.id, "amount": damage, "hp": hp, "by": "move"}, actors = [foe], roles = ["dm"], event_id = hit),
    ]
    if burns and hp > 0 and not target.get("burned"):
        out += [mut.set_prop(target, "burned", True), evt.public("burned", {"monster": target.id}, caused_by = [hit])]
    return out

def shell_guard(ctx, user, target, foe):
    if user.get("guard"):
        return reject("the guard is already up")
    raised = ctx.next_event_id()
    return [
        mut.set_prop(user, "guard", True),
        evt.public("guard_up", {"monster": user.id}, event_id = raised),
        mut.schedule_event("guard_expires", ctx.time + GUARD_TIME, target_id = user, caused_by = [raised]),
    ]

def last_stand(ctx, user, target, foe):
    """Hits harder the more hp its user has lost."""
    missing = user.get("max_hp") - user.get("hp")
    return strike(ctx, user, target, foe, 10 + fx.mul(missing, 50, user.get("max_hp")))

SCRIPTS = {"shell_guard": shell_guard, "last_stand": last_stand}

def perform(ctx, move, user, target, foe):
    spec = MOVES[move]
    if "script" in spec:
        return SCRIPTS[spec["script"]](ctx, user, target, foe)
    return strike(ctx, user, target, foe, spec["power"], spec.get("burns", False))

def guard_expires(ctx, world):
    return [
        mut.del_prop(ctx.event.target_id, "guard"),
        evt.public("guard_down", {"monster": ctx.event.target_id}),
    ]
