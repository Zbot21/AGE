load("@age/messages.star", "messages")
load("board.star", "ABSTAIN", "CONFIG", "INTENTS", "PHASE", "VOTES", "by_seat", "ended", "player", "speakers_left")

PUBLIC = ["actor_id", "display_name", "seat", "alive", "eliminated_round", "eliminated_reason", "revealed_role", "town_messages_sent", "votes_received_total"]
CARD = ["role_secret", "faction"]

def project_view(ctx, world):
    if ctx.role in ("dm", "observer"):
        entities = [world.get_entity(id) for id in (PHASE, CONFIG, VOTES, INTENTS)] + list(world.entities_by_kind("player"))
    elif ctx.role in ("player", "dead", "spectator"):
        me = player(world, ctx.actor_id) if ctx.role != "spectator" else None
        entities = [_phase(world, me)] + [_seen(world, p, me) for p in world.entities_by_kind("player")]
    else:
        return lens.view()
    return lens.view(
        entities = entities + messages.project_channels(ctx.actor_id, ctx.role, world),
        actors = world.actors() if ctx.role in ("dm", "observer") else [],
    )

def _phase(world, me):
    """The phase as players see it. Whom else it waits for would tell who has a role."""
    p = world.get_entity(PHASE)
    props = {"name": p.get("name"), "round": p.get("round")}
    if me:
        props["is_your_turn"] = not ended(world) and me.get("actor_id") in _awaited(world, p)
    return lens.entity(PHASE, "phase", props)

def _awaited(world, p):
    active = p.get("active_actor_ids")
    if p.get("mode") == "talking_stick":
        return [active[p.get("speaker_index")]] if speakers_left(world) else []
    return [a for a in active if a not in p.get("passed_actor_ids")]

def _seen(world, p, me):
    show = list(PUBLIC)
    if me and p.id == me.id:
        show += CARD
        if me.get("role_secret") == "detective":
            show.append("investigation_log")
        if me.get("role_secret") == "doctor" and me.get("alive"):
            show.append("last_protected_id")
    elif me and me.get("alive") and me.get("faction") == "mafia" and p.get("faction") == "mafia":
        show += CARD
    elif me and not me.get("alive") and world.get_entity(CONFIG).get("dead_reveal_roles"):
        show += CARD
    return lens.entity(p.id, "player", {k: p.get(k) for k in show})

# Resolvers read only what the actor's own view shows.

def _targets(view, fits):
    return [p.get("actor_id") for p in by_seat([e for e in view.entities if e.kind == "player"]) if p.get("alive") and fits(p)]

def ballot(ctx, view):
    return _targets(view, lambda p: True) + [ABSTAIN]

def outsiders(ctx, view):
    return _targets(view, lambda p: p.get("faction") != "mafia")

def patients(ctx, view):
    last = view.get_entity("player:" + ctx.actor_id).get("last_protected_id")
    return _targets(view, lambda p: p.get("actor_id") != last)

def suspects(ctx, view):
    return _targets(view, lambda p: p.get("actor_id") != ctx.actor_id)
