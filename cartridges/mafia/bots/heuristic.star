# heuristic plays any seat from its own view alone. It leans on a few fixed
# phrases, which it also understands when others use them:
#
#   "I suspect <actor>"                       an accusation
#   "I investigated <actor>: mafia"           a detective's claim
#   "Let us take out <actor>"                 a plan in the den

load("../board.star", "ABSTAIN", "DAY_TALK", "DAY_VOTE", "DEAD_TALK", "DEN", "LOUNGE", "NIGHT_TALK", "PHASE", "TOWN")

def claim(actor_id):
    return "I investigated %s: mafia" % actor_id

def read_table(ctx, view):
    """Sorts what the view shows into what the choices below ask for."""
    players = [e for e in view.entities if e.kind == "player"]
    alive = [p.get("actor_id") for p in players if p.get("alive")]
    me = view.get_entity("player:" + ctx.actor_id)
    said = _messages(view, TOWN)
    now = view.time
    if view.get_entity(PHASE).get("name") not in (DAY_TALK, DAY_VOTE):  # the day's talk is over, but not forgotten
        now = max([m["posted_time"] for m in said] + [0])
    today = [m for m in said if m["posted_time"] == now]
    named = {}  # living actor to whoever claims to have found them out
    for m in said:
        for a in alive:
            if claim(a) in m["body"] and m["sender"] in alive and m["sender"] != a:
                named[a] = m["sender"]
    accused = {}
    for m in today:
        for a in alive:
            if "I suspect %s." % a in m["body"] and m["sender"] != a:
                accused[a] = accused.get(a, 0) + 1
    log = me.get("investigation_log", [])
    return {
        "me": me,
        "today": today,
        "named": named,
        "accused": accused,
        "friends": [p.get("actor_id") for p in players if me.get("faction") == "mafia" and p.get("faction") == "mafia"] + [ctx.actor_id],
        "guilty": [e["target_id"] for e in log if e["result"] == "mafia" and e["target_id"] in alive],
        "cleared": [e["target_id"] for e in log if e["result"] == "town"],
        "alive": alive,
        "votes": {p.get("actor_id"): p.get("votes_received_total") for p in players},
    }

def _messages(view, channel_id):
    ch = view.get_entity(channel_id)
    return ch.get("messages") if ch else []

def most_accused(t, candidates):
    top = max([t["accused"].get(a, 0) for a in candidates] + [0])
    return [a for a in candidates if t["accused"].get(a, 0) == top] if top else []

def suspicion(ctx, t):
    """Whom to speak or vote against, and why."""
    others = [a for a in t["alive"] if a not in t["friends"] and a not in t["cleared"]]
    if t["guilty"]:
        return t["guilty"][0], "my own investigation says mafia"
    named = [a for a in sorted(t["named"]) if a in others]
    if named:
        return named[0], "%s says they investigated them" % t["named"][named[0]]
    if t["me"].get("faction") == "mafia" and t["named"]:
        accusers = [a for a in sorted(t["named"].values()) if a in others]
        if accusers:
            return accusers[0], "they point at people without proof"
    accused = most_accused(t, others)
    if accused:
        return accused[0], "accusations today: %d" % t["accused"][accused[0]]
    if not others:
        return None, ""
    top = max([t["votes"][a] for a in others])
    who = rng.choice([a for a in others if t["votes"][a] == top])
    return who, "%d votes against them so far" % top if top else "a hunch, nobody has said much yet"

def talk(ctx, view, t):
    mine = [m for m in t["today"] if m["sender"] == ctx.actor_id]
    if not mine:
        who, why = suspicion(ctx, t)
        if t["guilty"]:
            return say(TOWN, claim(who) + ".", "Shares what the investigation of %s showed." % who)
        # Now and then somebody has an idea of their own.
        others = [a for a in t["alive"] if a not in t["friends"] and a not in t["cleared"]]
        if not t["named"] and others and rng.int(1, 3) == 1:
            who, why = rng.choice(others), "they have been hard to read"
        if who:
            return say(TOWN, "I suspect %s. Reason: %s." % (who, why), "Wants the town to look at %s." % who)
    against = [m["sender"] for m in t["today"] if "I suspect %s." % ctx.actor_id in m["body"] or claim(ctx.actor_id) in m["body"]]
    if against and len(mine) < 2:
        return say(TOWN, "I am with the town, %s. Look at how the others voted before you decide." % against[-1], "Answers the accusation of %s." % against[-1])
    return action("pass", rationale = "Has nothing to add today.")

def say(channel_id, body, why):
    return action("post_message", {"channel_id": channel_id, "body": body}, rationale = why)

def planned(view, choices):
    """The first plan made in the den tonight."""
    for m in _messages(view, DEN):
        for a in choices:
            if m["posted_time"] == view.time and "Let us take out %s." % a in m["body"]:
                return a
    return None

def prey(t, choices):
    seers = [a for a in sorted(t["named"].values()) if a in choices]
    return seers[0] if seers else rng.choice(choices)

def heuristic(ctx, view):
    can = {a.verb: a.choices for a in view.affordances}
    phase, t = view.get_entity(PHASE).get("name"), read_table(ctx, view)

    if phase == DAY_TALK:
        return talk(ctx, view, t)
    if phase == NIGHT_TALK:
        targets = [a for a in t["alive"] if a not in t["friends"]]
        if planned(view, targets):
            return action("pass", rationale = "The plan for tonight is made.")
        who = prey(t, targets)
        return say(DEN, "Let us take out %s." % who, "Proposes %s as tonight's target." % who)
    if phase == DEAD_TALK:
        if t["me"].get("eliminated_round") == view.get_entity(PHASE).get("round"):
            return say(LOUNGE, "So this is where one ends up. Good luck to the living.", "Greets the others who are out.")
        return action("pass", rationale = "Watches the living go on.")

    if "cast_vote" in can:
        choices = can["cast_vote"]["target_id"]
        who, why = suspicion(ctx, t)
        if who not in choices or (not t["guilty"] and not t["named"] and not t["accused"]):
            who, why = ABSTAIN, "nobody stands out"
        return action("cast_vote", {"target_id": who}, rationale = "Votes for %s: %s." % (who, why))
    if "mafia_kill" in can:
        choices = can["mafia_kill"]["target_id"]
        who = planned(view, choices) or prey(t, choices)
        return action("mafia_kill", {"target_id": who}, rationale = "Takes out %s tonight." % who)
    if "mafia_frame" in can:
        who = rng.choice(can["mafia_frame"]["target_id"])
        return action("mafia_frame", {"target_id": who}, rationale = "Makes %s look guilty tonight." % who)
    if "doctor_protect" in can:
        choices = can["doctor_protect"]["target_id"]
        seers = [a for a in sorted(t["named"].values()) if a in choices]
        who = seers[0] if seers else rng.choice(choices)
        return action("doctor_protect", {"target_id": who}, rationale = "Guards %s tonight." % who)
    choices = can["detective_investigate"]["target_id"]
    unknown = [a for a in choices if a not in t["cleared"] and a not in t["guilty"]] or choices
    likely = most_accused(t, unknown) or unknown
    who = rng.choice(likely)
    return action("detective_investigate", {"target_id": who}, rationale = "Wants to know which side %s is on." % who)
