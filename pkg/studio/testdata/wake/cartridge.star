# A wake for testing what an actor may look back at: whoever dies reads all that the
# dead have said before. The hero dies in step 40, whatever happens.

load("@age/messages.star", "messages")

SQUARE, LOUNGE = "chan:square", "chan:dead_lounge"

def init(ctx, world):
    folk = [a for a in world.actors() if a.role in ("player", "dead")]
    return [
        messages.channel(SQUARE, "Square"),
        messages.channel(LOUNGE, "Dead lounge", visibility_mode = "role", history_policy = "full_on_join", allowed_roles = ["dead"]),
        [mut.create(a.entity_id, "character", {"x": i * 10, "y": i, "secret": "secret of " + a.actor_id}, tags = ["can_forge"] if a.actor_id == "peer" else []) for i, a in enumerate(folk)],
        [messages.join(world, a.entity_id, SQUARE) for a in folk],
        # A channel made without the library, whose messages say less.
        mut.create("chan:wall", "channel", {"name": "Wall"}),
        mut.create("scrawl", "message", {"seq": 1, "sender": "nobody", "body": "was here"}),
        mut.link("scrawl", "POSTED_IN", "chan:wall", {"seq": 1}),
        mut.create("stone", "scenery", {"row": 3, "col": 4}),
    ]

def check_gate(world, pending, controls):
    return gate.run("turn", 1, requests = pending, awaited = {a.actor_id: ["post_message"] for a in world.actors() if a.active})

def fate(ctx, world):
    if ctx.step + 1 == 40:
        return [
            mut.retire_actor("hero"),
            mut.spawn_actor("hero", "dead", "body:hero"),
            evt.public("died", {"actor_id": "hero"}, salience = 85),
        ]

def project_view(ctx, world):
    me = [a for a in world.actors() if a.actor_id == ctx.actor_id][0]
    return lens.view(entities = [lens.entity(e.id, "character", {k: v for k, v in e.props.items() if k != "secret" or e.id == me.entity_id}) for e in world.entities_by_kind("character")]
                     + messages.project_channels(ctx.actor_id, ctx.role, world))

registry = {"on_step_end": [hook("fate", fate, step_kinds = ["turn"])]}
messages.register_verbs(registry, roles = ["player", "dead"], forging = True)
cartridge(name = "wake", version = "1", init = init, check_gate = check_gate, project_view = project_view, **registry)
