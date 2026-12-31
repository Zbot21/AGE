load("board.star", "ABSTAIN", "DAY_VOTE", "HIDDEN", "PHASE", "VOTES", "actor_ids", "living", "player", "player_id")
load("flow.star", "eliminate", "finish", "obituary")

def can_vote(ctx, world):
    return world.get_entity(PHASE).get("name") == DAY_VOTE

def cast_vote(ctx, world, args):
    cast = ctx.next_event_id()
    return [
        mut.set_prop(VOTES, "vote_" + ctx.actor_id, args["target_id"]),  # a property of one's own: all vote at once
        mut.set_prop(VOTES, "vote_evt_" + ctx.actor_id, cast),
        evt.public("vote_cast", {"actor_id": ctx.actor_id, "target_id": args["target_id"]}, salience = 30, event_id = cast),
    ]

def tally_votes(ctx, world):
    """Whoever has more votes than anybody else, and than there are abstentions, is out."""
    votes, voters = world.get_entity(VOTES), actor_ids(living(world))
    ballots = {a: votes.get("vote_" + a) for a in voters if votes.get("vote_" + a)}
    cast = {a: votes.get("vote_evt_" + a) for a in ballots}
    counts = {}
    for target in ballots.values():
        counts[target] = counts.get(target, 0) + 1
    abstained = counts.pop(ABSTAIN, 0) + len(voters) - len(ballots)  # a referee may cut the vote short
    top = max(list(counts.values()) + [0])
    leaders = [t for t, n in counts.items() if n == top]

    # The second id is taken whether or not there is a betrayal to tell of, or the
    # gap would show one to everybody.
    result, bus = ctx.next_event_id(), ctx.next_event_id()
    payload = {"ballots": ballots, "abstained": abstained}
    out = [mut.set_prop(VOTES, k + a, "") for a in voters for k in ("vote_", "vote_evt_")]
    out += [mut.add(player_id(t), "votes_received_total", n) for t, n in counts.items()]
    if top == 0 or abstained > top:
        return out + [evt.public("no_elimination", payload, salience = 60, caused_by = list(cast.values()), event_id = result)]
    if len(leaders) > 1 or abstained == top:
        tied = sorted(leaders) + ([ABSTAIN] if abstained == top else [])
        return out + [evt.public("vote_tie", dict(payload, tied = tied), salience = 60, caused_by = list(cast.values()), event_id = result)]

    victim = leaders[0]
    out += [
        eliminate(world, victim, "voted_out"),
        evt.public("day_elimination", dict(payload, votes = top, **obituary(world, victim)), salience = 85,
                   caused_by = [cast[a] for a, t in ballots.items() if t == victim], event_id = result),
    ]
    if player(world, victim).get("faction") == "mafia":
        traitors = [a for a, t in ballots.items() if t == victim and a != victim and player(world, a).get("faction") == "mafia"]
        if traitors:
            out.append(evt.emit("mafia_bus", {"victim_id": victim, "voter_ids": traitors}, visibility = HIDDEN, salience = 90, caused_by = [result], event_id = bus))
    return out + [finish(world, [victim], False, [result])]
