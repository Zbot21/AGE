# What happens when: the gate, whose turn it is to speak, and the way from phase
# to phase.

load("@age/messages.star", "messages")
load("board.star", "ABSTAIN", "CONFIG", "DAY_TALK", "DAY_VOTE", "DEAD_TALK", "DEN", "LOUNGE", "NIGHT_ACTIONS", "NIGHT_TALK", "PHASE", "TALKS", "TOWN",
     "actor_ids", "awaited", "ended", "living", "night_actors", "player", "player_id", "speakers_left")
load("setup.star", "POSTS_PER_DAY")

NIGHT_VERBS = ["mafia_kill", "mafia_frame", "doctor_protect", "detective_investigate"]
TALK_VERBS = ["post_message", "pass"]

def check_gate(world, pending, controls):
    outcome = world.get_entity(CONFIG).get("outcome")
    if outcome:
        return gate.ended(outcome)
    phase = world.get_entity(PHASE)
    if phase.get("name") == DEAD_TALK:
        return _last_words(world, phase, pending, controls)
    if phase.get("name") == NIGHT_TALK and not speakers_left(world):
        # The mafia has no more to say. The steps it did not use still pass, and
        # look like the others, so that nobody can tell from their number.
        return gate.run(NIGHT_TALK, 0)
    if phase.get("name") in TALKS and [c for c in controls if c.kind == "advance"]:
        # Here an advance runs a step but leaves the clock alone, unlike in the
        # library: the time of the next event would tell everybody of it.
        floor = awaited(world)
        ready = [r for r in pending if r.actor_id in floor and r.verb in TALK_VERBS]
        return gate.run(phase.get("name"), 0, requests = ready[:1], awaited = dict(_referees(world), **{a: TALK_VERBS for a in floor}))
    return messages.phase_gate(world, pending, controls, referees = _referees(world))

def _referees(world):
    """A referee has no verbs, but may force a step."""
    return {a.actor_id: [] for a in world.actors() if a.role == "dm" and a.active}

def _last_words(world, phase, pending, controls):
    """All the dead act in one step, each once. They know the roles, so they must not
    be able to count out a message to the living, not even in steps with refused posts."""
    dead = phase.get("active_actor_ids")
    expected = dict(_referees(world), **{a: TALK_VERBS for a in dead})
    ready = [r for r in pending if r.actor_id in dead]
    if len(ready) < len(dead) and not [c for c in controls if c.kind in ("force_advance_step", "advance")]:
        return gate.wait(expected)
    return gate.run(DEAD_TALK, 0, requests = ready, awaited = expected)

def arbitrate(ctx, world, requests):
    """By actor, so that the order of events does not show who was quickest."""
    return sorted(requests, key = lambda r: r.actor_id)

# ---- event ids ----

def event_number(event_id):
    return int(event_id.split("_")[1])

def use_up_ids(ctx, last):
    """Takes event ids up to and including number last. Players see the ids of the
    events they may see; without this the gaps would tell what else has happened."""
    n = 0
    while n != last:
        n = event_number(ctx.next_event_id())
        if n > last:
            fail("event %d is beyond the %d that were set aside" % (n, last))

# ---- who has the floor ----

def pass_the_floor(ctx, world):
    """After every step of a discussion: gives the floor to the next who may speak,
    if whoever had it has posted or passed. A refused post leaves it with them."""
    phase, rules = world.get_entity(PHASE), world.get_entity(CONFIG)
    ch = world.get_entity(phase.get("active_channel_ids")[0])
    order, holder = phase.get("active_actor_ids"), rules.get("last_speaker_id")
    left, passed = speakers_left(world), phase.get("passed_actor_ids")

    new = [world.get_entity(r.from_id) for r in world.in_edges(ch.id, "POSTED_IN") if r.meta["seq"] == ch.get("seq_counter")]
    poster = new[0].get("true_sender_id") if new and new[0].get("posted_step") == ctx.step + 1 else None

    out = []
    if poster and ch.id == TOWN:
        out.append(mut.add(player_id(poster), "town_messages_sent", 1))
    if phase.get("name") == NIGHT_TALK:
        out.append(mut.add(CONFIG, "night_chat_steps_taken", 1))
    if phase.get("mode") == "open_floor":
        if poster and poster not in left and poster not in passed:  # the gate waits for all who have not passed
            out.append(mut.set_prop(PHASE, "passed_actor_ids", passed + [poster]))
        return out

    at = order.index(holder)
    if not poster and phase.get("speaker_index") == at:  # the library moves it on for a pass
        return out
    after = [a for a in order[at + 1:] + order[:at + 1] if a in left]
    to = after[0] if after else holder
    return out + [mut.set_prop(PHASE, "speaker_index", order.index(to)), mut.set_prop(CONFIG, "last_speaker_id", to)]

# ---- from phase to phase ----

def next_phase(ctx, world):
    """After every step: moves on if the phase is over."""
    phase, rules = world.get_entity(PHASE), world.get_entity(CONFIG)
    name, round = phase.get("name"), phase.get("round")
    if ended(world):
        return None
    if name == NIGHT_TALK:
        steps = rules.get("fixed_night_chat_steps")
        if rules.get("night_chat_steps_taken") < steps:
            return None
        use_up_ids(ctx, rules.get("night_start_event_id") + steps + 1)
        return begin(ctx, world, NIGHT_ACTIONS, round)
    if name == DEAD_TALK:
        # After the night's ids came the change of phase, then at most one for each of the dead, and one to spare.
        base = rules.get("night_start_event_id") + rules.get("fixed_night_event_id_budget") + 1
        use_up_ids(ctx, base + len(phase.get("active_actor_ids")) + 1)
        return begin(ctx, world, DAY_TALK, round + 1)
    if name == DAY_TALK and speakers_left(world):
        return None
    if name == DAY_TALK:
        return begin(ctx, world, DAY_VOTE, round)
    if name == DAY_VOTE:
        out = begin(ctx, world, NIGHT_TALK, round)
        start = event_number(ctx.next_event_id())
        return out + [mut.set_prop(CONFIG, "night_start_event_id", start), mut.set_prop(CONFIG, "night_chat_steps_taken", 0)]
    if name == NIGHT_ACTIONS and rules.get("dead_chat_enabled") and _dead(world):
        return begin(ctx, world, DEAD_TALK, round)
    return begin(ctx, world, DAY_TALK, round + 1)

def _dead(world):
    return [p for p in world.entities_by_kind("player") if not p.get("alive")]

def begin(ctx, world, name, round):
    alive, mode = living(world), "talking_stick"
    if name == DAY_TALK:
        who, room, mode = actor_ids(alive), TOWN, world.get_entity(CONFIG).get("day_discussion_mode")
    elif name == NIGHT_TALK:
        who, room = actor_ids([p for p in alive if p.get("faction") == "mafia"]), DEN
    elif name == DEAD_TALK:
        # Open floor, in that nobody has to wait for a turn; _last_words runs them all in one step.
        who, room, mode = actor_ids(_dead(world)), LOUNGE, "open_floor"
    elif name == DAY_VOTE:
        who, room, mode, verbs = actor_ids(alive), None, "all_simultaneous", ["cast_vote"]
    else:
        acting = {a: True for a in night_actors(world).values()}
        who, room, mode, verbs = [a for a in actor_ids(alive) if a in acting], None, "subset_simultaneous", NIGHT_VERBS
    changed = ctx.next_event_id()
    return [
        messages.begin_phase(
            world,
            name = name,
            round = round,
            mode = mode,
            exec_mode = "sequential" if room else "simultaneous",
            active_actor_ids = who,
            active_channel_ids = [room] if room else [],
            allowed_verbs = TALK_VERBS if room else verbs,
        ),
        [mut.set_prop(id, "locked", id != room) for id in (TOWN, DEN, LOUNGE)],
        mut.set_prop(TOWN, "max_msgs_per_phase", POSTS_PER_DAY * len(alive)) if name == DAY_TALK else None,
        mut.set_prop(CONFIG, "last_speaker_id", who[0]) if room else None,
        evt.public("phase_changed", {"name": name, "round": round}, salience = 15, event_id = changed),
    ]

# ---- the end ----

def finish(world, dead, round_over, causes, event_id = ""):
    """The end of the game, if it ends with the deaths of these actors."""
    rules, round = world.get_entity(CONFIG), world.get_entity(PHASE).get("round")
    left = [p for p in living(world) if p.get("actor_id") not in dead]
    mafia = len([p for p in left if p.get("faction") == "mafia"])
    if mafia == 0:
        outcome, reason = "town", "all_mafia_eliminated"
    elif mafia * 2 >= len(left):
        outcome, reason = "mafia", "mafia_parity"
    elif round_over and round >= rules.get("max_rounds"):
        outcome, reason = "draw", "max_rounds"
    else:
        return None
    payload = {"outcome": outcome, "reason": reason, "round": round, "survivors": actor_ids(left)}
    return [
        mut.set_prop(CONFIG, "outcome", outcome),
        evt.public("game_end", payload, salience = 100, caused_by = causes, event_id = event_id),
    ]

def eliminate(world, actor_id, reason):
    """Takes a player out of the game. What they know stays with them, but they hear no more in the den."""
    p, rules = player(world, actor_id), world.get_entity(CONFIG)
    out = [
        mut.set_prop(p, "alive", False),
        mut.set_prop(p, "eliminated_round", world.get_entity(PHASE).get("round")),
        mut.set_prop(p, "eliminated_reason", reason),
        mut.retire_actor(actor_id),
        mut.spawn_actor(actor_id, role = "dead", entity_id = p),
    ]
    if rules.get("reveal_role_on_death"):
        out.append(mut.set_prop(p, "revealed_role", p.get("role_secret")))
    for r in world.out_edges(p.id, "MEMBER_OF"):
        if r.to_id == TOWN:
            out.append(mut.set_rel_meta(p, "MEMBER_OF", TOWN, dict(r.meta, can_write = False)))
        elif r.to_id == DEN:
            out.append(mut.set_rel_meta(p, "MEMBER_OF", DEN, dict(r.meta, can_write = False, can_read = False)))
    return out

def obituary(world, actor_id):
    """What everybody learns of a dead player."""
    out = {"actor_id": actor_id, "round": world.get_entity(PHASE).get("round")}
    if world.get_entity(CONFIG).get("reveal_role_on_death"):
        out["revealed_role"] = player(world, actor_id).get("role_secret")
    return out

# ---- absent players ----

def default_action(ctx, world):
    phase = world.get_entity(PHASE).get("name")
    if ctx.role not in ("player", "dead"):
        return None
    if phase in TALKS:
        return action("pass")
    if phase == DAY_VOTE:
        return action("cast_vote", {"target_id": ABSTAIN})
    me = player(world, ctx.actor_id)
    others = [p for p in living(world) if p.id != me.id]
    mine = [verb for verb, a in night_actors(world).items() if a == ctx.actor_id]
    if not mine:
        return None
    if mine[0] == "doctor_protect":
        targets = [p for p in [me] + others if p.get("actor_id") != me.get("last_protected_id")]
    elif mine[0] == "detective_investigate":
        known = [entry["target_id"] for entry in me.get("investigation_log")]
        targets = [p for p in others if p.get("actor_id") not in known] or others
    else:
        targets = [p for p in others if p.get("faction") != "mafia"]
    return action(mine[0], {"target_id": targets[0].get("actor_id")})
