# Names, and questions about the world that rules and lenses share.

PHASE, CONFIG, VOTES, INTENTS = "phase:current", "game:config", "game:day_votes", "game:night_intents"
TOWN, DEN, LOUNGE = "chan:town_square", "chan:mafia_den", "chan:dead_lounge"

DAY_TALK, DAY_VOTE = "day_discussion", "day_vote"
NIGHT_TALK, NIGHT_ACTIONS = "night_mafia_chat", "night_actions"
DEAD_TALK = "dead_react"
TALKS = [DAY_TALK, NIGHT_TALK, DEAD_TALK]
PHASES = [DAY_TALK, DAY_VOTE, NIGHT_TALK, NIGHT_ACTIONS, DEAD_TALK]

ABSTAIN = "abstain"
HIDDEN = ["role:dm", "role:observer"]  # who sees what no player may

def player_id(actor_id):
    return "player:" + actor_id

def player(world, actor_id):
    return world.get_entity(player_id(actor_id))

def by_seat(players):
    return sorted(players, key = lambda p: p.get("seat"))

def living(world):
    return by_seat([p for p in world.entities_by_kind("player") if p.get("alive")])

def actor_ids(players):
    return [p.get("actor_id") for p in players]

def holder_of(world, role):
    """The living player with a secret role, or None. Of several, the most senior."""
    found = [p for p in living(world) if p.get("role_secret") == role]
    return found[0] if found else None

def triggerman(world):
    """Who kills tonight: the lead while they live, and after them whoever is left."""
    return holder_of(world, "mafia") or holder_of(world, "framer")

def night_actors(world):
    """Who acts at night, by verb. A framer who has to kill cannot also frame."""
    killer, framer = triggerman(world), holder_of(world, "framer")
    acting = {
        "mafia_kill": killer,
        "mafia_frame": framer if framer and framer.id != killer.id else None,
        "doctor_protect": holder_of(world, "doctor"),
        "detective_investigate": holder_of(world, "detective"),
    }
    return {verb: p.get("actor_id") for verb, p in acting.items() if p}

def ended(world):
    return bool(world.get_entity(CONFIG).get("outcome"))

# ---- the floor of a discussion ----

def _may_go_on(world, phase, ch, actor_id):
    sent = [r.meta["phase_sent"] for r in world.out_edges(player_id(actor_id), "MEMBER_OF") if r.to_id == ch.id]
    return actor_id not in phase.get("passed_actor_ids") and (sent[0] if sent else 0) < ch.get("max_msgs_per_actor_per_phase")

def speakers_left(world):
    """Who may still speak in this discussion, in the order of its speakers."""
    phase = world.get_entity(PHASE)
    ch = world.get_entity(phase.get("active_channel_ids")[0])
    if ch.get("phase_msg_count") >= ch.get("max_msgs_per_phase"):
        return []
    return [a for a in phase.get("active_actor_ids") if _may_go_on(world, phase, ch, a)]

def awaited(world):
    """The actors who may act now, as the phase has it."""
    phase = world.get_entity(PHASE)
    active = phase.get("active_actor_ids")
    if phase.get("mode") == "talking_stick":
        return [active[phase.get("speaker_index")]] if speakers_left(world) else []
    return [a for a in active if a not in phase.get("passed_actor_ids")]
