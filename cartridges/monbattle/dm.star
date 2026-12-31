# What the referee may do between turns. The gate runs these at once, in steps
# that take no game time, so the players' prompts and pending moves stay valid.

load("board.star", "ARENA", "owner_of")
load("data.star", "HAZARDS", "WEATHERS")

def set_arena_weather(ctx, world, args):
    return [
        mut.set_prop(ARENA, "weather", args["weather"]),
        evt.public("weather_changed", {"weather": args["weather"]}, salience = 40),
    ]

def override_prop(ctx, world, args):
    """Sets hp, or burned to 0 or 1. Only a turn can knock a monster out."""
    m, prop, value = world.get_entity(args["monster"]), args["prop"], args["value"]
    if m.get("hp") == 0:
        return reject("that monster has fainted")
    if prop == "hp" and not (1 <= value and value <= m.get("max_hp")):
        return reject("hp must be 1 to %d" % m.get("max_hp"))
    if prop == "burned":
        if value not in (0, 1):
            return reject("burned must be 0 or 1")
        value = value == 1
    return [
        mut.set_prop(m, prop, value),
        evt.scoped("overridden", {"monster": m.id, "prop": prop, "value": value}, actors = [owner_of(world, m.id)], roles = ["dm"], salience = 40),
    ]

def inject_hazard(ctx, world, args):
    """Puts a hazard into the arena for the next duration turns."""
    name, appeared = args["hazard"], ctx.next_event_id()
    until = ctx.time + args["duration"] + 1  # scheduled events fire before the turn they are due in
    if name in world.get_entity(ARENA).get("hazards"):
        return reject("the arena already has that hazard")
    return [
        mut.set_prop(ARENA, "hazards." + name, until),
        evt.public("hazard_appeared", {"hazard": name}, salience = 40, event_id = appeared),
        mut.schedule_event("hazard_expires", until, payload = {"hazard": name}, caused_by = [appeared]),
    ]

def hazard_expires(ctx, world):
    name = ctx.event.payload["hazard"]
    return [mut.del_prop(ARENA, "hazards." + name), evt.public("hazard_gone", {"hazard": name})]

DM_VERBS = [
    verb("set_arena_weather", set_arena_weather, roles = ["dm"], staleness = "revalidate", description = "Change the weather.",
         params = [param.enum("weather", sorted(WEATHERS))]),
    verb("override_prop", override_prop, roles = ["dm"], staleness = "revalidate", description = "Correct a monster's hp or burn.",
         params = [param.dynamic_enum("monster", "monsters"), param.enum("prop", ["hp", "burned"]), param.int("value", min = 0)]),
    verb("inject_hazard", inject_hazard, roles = ["dm"], staleness = "revalidate", description = "Add a hazard to the arena.",
         params = [param.enum("hazard", sorted(HAZARDS)), param.int("duration", min = 1, max = 20, description = "in turns")]),
]
