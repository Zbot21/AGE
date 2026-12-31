# A bare conversation for testing @age/messages.star: a square, a den with a
# possible wiretap, and a lounge that opens to whoever takes the role ghost.
#
# config: hot_window  of every channel
#         limits      {channel_id: arguments of messages.channel}
#         mode        of the first phase

load("@age/messages.star", "messages")

def init(ctx, world):
    limits, window = config.get("limits", {}), config.get("hot_window", 50)

    def channel(id, **kw):
        return messages.channel(id, id, **dict(dict({"hot_window": window}, **kw), **limits.get(id, {})))

    folk = [a for a in world.actors() if a.role == "player"]
    return [
        channel("square"),
        channel("den"),
        channel("lounge", visibility_mode = "role", history_policy = "full_on_join", allowed_roles = ["ghost"]),
        [mut.create(a.entity_id, "character", tags = ["can_forge"] if a.actor_id == "ann" else []) for a in folk],
        [messages.join(world, a.entity_id, "square") for a in folk],
        [[mut.create(a.entity_id, "character"), messages.join(world, a.entity_id, "square")] for a in world.actors() if a.role == "host"],
        [messages.join(world, a.entity_id, "den") for a in folk[:2]],
        messages.phase(name = "day", mode = config.get("mode", "open_floor"), active_actor_ids = [a.actor_id for a in folk]),
    ]

def entity_of(world, actor_id):
    return [a.entity_id for a in world.actors() if a.actor_id == actor_id and a.active][0]

# ---- the referee ----

def close(ctx, world, args):
    return mut.delete(args["channel"])

def enroll(ctx, world, args):
    return messages.join(world, entity_of(world, args["who"]), args["channel"], can_write = not args["hidden"], hidden_member = args["hidden"])

def recast(ctx, world, args):
    body = entity_of(world, args["who"])
    return [mut.retire_actor(args["who"]), mut.spawn_actor(args["who"], args.get("role") or "ghost", body)]

def lock(ctx, world, args):
    return mut.set_prop(args["channel"], "locked", args["locked"])

def begin(ctx, world, args):
    return messages.begin_phase(
        world,
        name = args["name"],
        mode = args["mode"],
        active_actor_ids = args["actors"].split(","),
        active_channel_ids = args["channels"].split(",") if args.get("channels") else [],
        deadline_time = args.get("deadline") or 0,
        allowed_verbs = (args.get("verbs") or "post_message,pass").split(","),
    )

def dm(name, f, *params):
    return verb(name, f, roles = ["dm"], params = params, staleness = "revalidate")

REFEREE = [
    dm("enroll", enroll, param.string("who"), param.string("channel"), param.bool("hidden")),
    dm("kill", recast, param.string("who"), param.string("role", required = False)),
    dm("close", close, param.string("channel")),
    dm("lock", lock, param.string("channel"), param.bool("locked")),
    dm("begin", begin, param.string("name"), param.string("mode"), param.string("actors"), param.string("channels", required = False), param.string("verbs", required = False), param.int("deadline", required = False)),
]

def check_gate(world, pending, controls):
    edits = [r for r in pending if r.role in ("dm", "host")]
    if edits:
        return gate.run("dm", 0, requests = edits)
    may = {"dm": ["enroll", "kill", "close", "lock", "begin"], "host": ["post_message"]}
    referees = {a.actor_id: may[a.role] for a in world.actors() if a.role in may}
    return messages.phase_gate(world, pending, controls, step_kind = "talk", referees = referees)

def project_view(ctx, world):
    return lens.view(entities = messages.project_channels(ctx.actor_id, ctx.role, world, **config.get("window", {})))

registry = {
    "verbs": REFEREE,
    "on_step_end": [hook("messages.compact_channels", messages.compact_channels, step_kinds = ["talk", "dm"])],
}
messages.register_verbs(registry, roles = ["player", "ghost", "host"], forging = True, delays = True, referee_roles = ["host"])

cartridge(name = "parley", version = "1", init = init, check_gate = check_gate, project_view = project_view, **registry)
