# People keep a fire through the night, or sleep until it is out. For testing what
# pkg/story makes of jumps in time, timers and the closing game_end event.
#
# config: fuel  what the fire has at first, 3 by default

FIRE = "fire"
COST = 1  # fuel per turn

def init(ctx, world):
    return [
        mut.create(FIRE, "fire", {"fuel": config.get("fuel", 3), "asleep": False, "out": False}),
        mut.schedule_event("bell", 3),
    ]

def check_gate(world, pending, controls):
    fire = world.get_entity(FIRE)
    if fire.get("out"):
        return gate.ended("the fire is out")
    if fire.get("asleep"):
        return gate.jump("dream")
    verbs = {a.actor_id: ["tend", "sleep"] for a in world.actors()}
    if len(pending) < len(verbs):
        return gate.wait(verbs)
    return gate.run("turn", 1, requests = pending)

def tend(ctx, world, args):
    return [mut.add(FIRE, "fuel", 1), evt.public("tended", {"by": ctx.actor_id}, salience = 30)]

def sleep(ctx, world, args):
    slept = ctx.next_event_id()
    return [
        mut.set_prop(FIRE, "asleep", True),
        evt.public("slept", {"by": ctx.actor_id}, salience = 60, event_id = slept),
        mut.schedule_event("wake", ctx.time + args["hours"], caused_by = [slept]),
    ]

def wake(ctx, world):
    return [mut.set_prop(FIRE, "asleep", False), evt.public("woke", {}, salience = 70)]

def bell(ctx, world):
    return evt.public("bell", {}, salience = 55)

def burn(ctx, world):
    fuel = world.get_entity(FIRE).get("fuel") - COST
    out = [mut.set_prop(FIRE, "fuel", fuel)]
    if fuel <= 0:
        out += [
            mut.set_prop(FIRE, "out", True),
            evt.public("game_end", {"outcome": "dark", "reason": "nobody tended the fire"}, salience = 100),
        ]
    return out

def project_view(ctx, world):
    return lens.view(entities = world.entities_by_kind("fire"))

cartridge(
    name = "vigil",
    version = "1",
    init = init,
    check_gate = check_gate,
    project_view = project_view,
    verbs = [
        verb("tend", tend, roles = ["keeper"]),
        verb("sleep", sleep, roles = ["keeper"], params = [param.int("hours", min = 1)]),
    ],
    hooks = [hook("wake", wake), hook("bell", bell)],
    on_step_end = [hook("burn", burn, step_kinds = ["turn"])],
)
