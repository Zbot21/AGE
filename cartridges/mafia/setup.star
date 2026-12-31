# The match before it starts: what the config may say, the cast and the channels.

load("@age/messages.star", "messages")
load("board.star", "CONFIG", "DAY_TALK", "DEN", "INTENTS", "LOUNGE", "TOWN", "VOTES", "player_id")

SEATS = 7
CAST = ["mafia", "mafia", "doctor", "detective", "villager", "villager", "villager"]
FACTIONS = {"mafia": "mafia", "framer": "mafia", "doctor": "town", "detective": "town", "villager": "town"}
WATCHERS = ["dm", "observer", "spectator"]
POSTS_PER_DAY = 2

DEFAULTS = {
    "reveal_role_on_death": False,
    "detective_sanity": "sane",
    "enable_framer": False,
    "day_discussion_mode": "talking_stick",
    "dead_chat_enabled": True,
    "dead_reveal_roles": True,
    "fixed_night_chat_steps": 4,
    "fixed_night_event_id_budget": 32,
    "max_rounds": 12,
    "fixed_roles": {},
}
CHOICES = {
    "detective_sanity": ["sane", "insane"],
    "day_discussion_mode": ["talking_stick", "open_floor"],
}

# A night's event ids: one for each step in the den and one spare, the change of
# phase, at most four orders and an audit. SLOTS_FROM_END before the budget is used
# up, the events that players can see begin.
SLOTS_FROM_END = 12
MOST_BEFORE_SLOTS = 8
MOST_IDS = 10000

def settings():
    """The config with its defaults filled in. Anything it does not know is a mistake."""
    for k, v in config.items():
        if k not in DEFAULTS:
            fail("mafia: unknown config %s" % k)
        if type(v) != type(DEFAULTS[k]):
            fail("mafia: config %s must be of type %s" % (k, type(DEFAULTS[k])))
        if k in CHOICES and v not in CHOICES[k]:
            fail("mafia: config %s must be one of %s" % (k, ", ".join(CHOICES[k])))
    out = dict(DEFAULTS, **config)
    steps, budget = out["fixed_night_chat_steps"], out["fixed_night_event_id_budget"]
    if steps < 1 or out["max_rounds"] < 1:
        fail("mafia: fixed_night_chat_steps and max_rounds must be at least 1")
    if budget < steps + MOST_BEFORE_SLOTS + SLOTS_FROM_END:
        fail("mafia: fixed_night_event_id_budget must be at least %d" % (steps + MOST_BEFORE_SLOTS + SLOTS_FROM_END))
    if budget > MOST_IDS:
        fail("mafia: fixed_night_event_id_budget must be at most %d" % MOST_IDS)
    return out

def cast_roles(rules, seats):
    """The secret role of every actor."""
    fixed = rules["fixed_roles"]
    if fixed:
        if [r for r in fixed.values() if r not in FACTIONS]:
            fail("mafia: fixed_roles may only name the roles %s" % ", ".join(sorted(FACTIONS)))
        given = ["mafia" if r == "framer" else r for r in fixed.values()]
        if sorted(fixed) != sorted(seats) or sorted(given) != sorted(CAST):
            fail("mafia: fixed_roles must give %s to the actors %s" % (", ".join(CAST), ", ".join(seats)))
        roles = dict(fixed)
    else:
        roles = dict(zip(seats, rng.shuffle(CAST)))
    framers = [a for a in seats if roles[a] == "framer"]
    if len(framers) > (1 if rules["enable_framer"] else 0):
        fail("mafia: a framer needs enable_framer, and there is only one")
    if rules["enable_framer"] and not framers:
        roles[[a for a in seats if roles[a] == "mafia"][1]] = "framer"
    return roles

def init(ctx, world):
    rules = settings()
    seats = [a.actor_id for a in world.actors() if a.role == "player"]
    strays = [a.actor_id for a in world.actors() if a.role != "player" and a.role not in WATCHERS]
    if len(seats) != SEATS:
        fail("mafia needs exactly %d actors with the role player" % SEATS)
    if strays:
        fail("mafia: %s must be a player, dm, observer or spectator" % ", ".join(strays))
    if [a for a in seats if "." in a or a.startswith("evt_") or a == "abstain"]:
        fail("mafia: the id of a player must not be abstain, start with evt_ or contain a dot")  # see game:day_votes
    roles, steps = cast_roles(rules, seats), rules["fixed_night_chat_steps"]

    out = [
        mut.create(CONFIG, "game_config", dict(
            rules,
            night_chat_steps_taken = 0,
            night_start_event_id = 0,
            last_speaker_id = seats[0],
            outcome = "",
        )),
        mut.create(VOTES, "day_votes", {k + a: "" for a in seats for k in ("vote_", "vote_evt_")}),
        mut.create(INTENTS, "night_intents", {}),
        messages.channel(TOWN, "Town square", visibility_mode = "public", hot_window = 28, max_body_bytes = 1000,
                         max_msgs_per_actor_per_phase = POSTS_PER_DAY, max_msgs_per_phase = POSTS_PER_DAY * SEATS),
        messages.channel(DEN, "Mafia den", hot_window = 8, max_body_bytes = 800, locked = True,
                         max_msgs_per_actor_per_phase = 2, max_msgs_per_phase = steps),
        messages.channel(LOUNGE, "Dead lounge", visibility_mode = "role", history_policy = "full_on_join",
                         allowed_roles = ["dead", "dm", "observer"], hot_window = SEATS, max_body_bytes = 800, locked = True,
                         max_msgs_per_actor_per_phase = 1, max_msgs_per_phase = SEATS),
        messages.phase(name = DAY_TALK, round = 1, mode = rules["day_discussion_mode"], active_actor_ids = seats, active_channel_ids = [TOWN]),
    ]
    for i, a in enumerate(seats):
        id, role = player_id(a), roles[a]
        out += [
            mut.create(id, "player", {
                "actor_id": a,
                "display_name": "Player %d" % (i + 1),
                "seat": i,
                "alive": True,
                "eliminated_round": 0,
                "eliminated_reason": "",
                "revealed_role": "",
                "town_messages_sent": 0,
                "votes_received_total": 0,
                "role_secret": role,
                "faction": FACTIONS[role],
                "sanity": rules["detective_sanity"] if role == "detective" else "",
                "last_protected_id": "",
                "framed_on_round": 0,
                "investigation_log": [],
            }),
            mut.retire_actor(a),
            mut.spawn_actor(a, role = "player", entity_id = id),
            messages.join(world, id, TOWN),
            messages.join(world, id, DEN) if FACTIONS[role] == "mafia" else None,
        ]
    return out
