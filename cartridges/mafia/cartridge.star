# Mafia for seven: debates, sealed votes, secret orders at night, and evidence that
# may be false. The rules for players are in rules.md.
#
# config: see DEFAULTS in setup.star
#
# A match goes round day_discussion, day_vote, night_mafia_chat, night_actions and
# dead_react. Players see step numbers and event ids, so a night always takes the
# same number of both, whatever happened in it.

load("@age/messages.star", "messages")
load("board.star", "CONFIG", "DAY_TALK", "DAY_VOTE", "NIGHT_ACTIONS", "NIGHT_TALK", "PHASES")
load("bots/heuristic.star", "heuristic")
load("day.star", "can_vote", "cast_vote", "tally_votes")
load("flow.star", "arbitrate", "check_gate", "default_action", "next_phase", "pass_the_floor")
load("lens.star", "ballot", "outsiders", "patients", "project_view", "suspects")
load("night.star", "can_frame", "can_investigate", "can_kill", "can_protect", "detective_investigate", "doctor_protect", "mafia_frame", "mafia_kill", "resolve_night")
load("setup.star", "init")

def validate(world, dirty):
    rules = world.get_entity(CONFIG)
    if rules.get("night_chat_steps_taken") > rules.get("fixed_night_chat_steps"):
        return "the mafia has talked for too long"
    for a in world.actors():
        if a.active and a.role in ("player", "dead") and world.get_entity(a.entity_id).get("alive") != (a.role == "player"):
            return "%s is not where the living or the dead belong" % a.actor_id
    return None

def targeted(name, run, can_use, resolver, description):
    return verb(name, run, roles = ["player"], can_use = can_use, params = [param.dynamic_enum("target_id", resolver)], description = description)

# Every player is offered the same list of verbs: a list of one's own would show
# the role to whoever sees which tools a player has.
registry = {
    "verbs": [
        targeted("cast_vote", cast_vote, can_vote, "ballot", "Day vote: name who should leave the town, or abstain."),
        targeted("mafia_kill", mafia_kill, can_kill, "outsiders", "Night, mafia lead: choose who dies."),
        targeted("mafia_frame", mafia_frame, can_frame, "outsiders", "Night, framer: make somebody look like mafia to tonight's investigation."),
        targeted("doctor_protect", doctor_protect, can_protect, "patients", "Night, doctor: save somebody from tonight's kill, but not the same person as last night."),
        targeted("detective_investigate", detective_investigate, can_investigate, "suspects", "Night, detective: find out which side somebody is on."),
    ],
    "resolvers": {"ballot": ballot, "outsiders": outsiders, "patients": patients, "suspects": suspects},
}
messages.register_verbs(registry, roles = ["player", "dead"])

cartridge(
    name = "mafia",
    version = "1.0.0",
    entity_kinds = ["player", "phase", "game_config", "day_votes", "night_intents", "channel", "message"],
    init = init,
    check_gate = check_gate,
    arbitrate = arbitrate,
    validate = validate,
    project_view = project_view,
    default_action = default_action,
    bots = {"heuristic": heuristic},
    on_step_end = [
        # Each sees what the ones before it have changed.
        hook("pass_the_floor", pass_the_floor, step_kinds = [DAY_TALK, NIGHT_TALK]),
        hook("tally_votes", tally_votes, step_kinds = [DAY_VOTE]),
        hook("resolve_night", resolve_night, step_kinds = [NIGHT_ACTIONS]),
        hook("next_phase", next_phase, step_kinds = PHASES),
        hook("compact_channels", messages.compact_channels, step_kinds = [NIGHT_ACTIONS]),
    ],
    **registry
)
