load("board.star", "CONFIG", "HIDDEN", "INTENTS", "NIGHT_ACTIONS", "PHASE", "night_actors", "player", "player_id")
load("flow.star", "eliminate", "event_number", "finish", "obituary", "use_up_ids")
load("setup.star", "SLOTS_FROM_END")

# ---- orders ----

def _order(verb, name):
    """The verb and its can_use for one kind of order. An order is only written
    down, each in fields of its own; resolve_night carries them all out."""

    def can_order(ctx, world):
        return world.get_entity(PHASE).get("name") == NIGHT_ACTIONS and night_actors(world).get(verb) == ctx.actor_id

    def order(ctx, world, args):
        given = ctx.next_event_id()
        return [
            mut.set_prop(INTENTS, name + "_target", args["target_id"]),
            mut.set_prop(INTENTS, name + "_actor", ctx.actor_id),
            mut.set_prop(INTENTS, name + "_evt_id", given),
            evt.emit("night_intent_" + name, {"actor_id": ctx.actor_id, "target_id": args["target_id"]}, visibility = HIDDEN, salience = 10, event_id = given),
        ]

    return order, can_order

mafia_kill, can_kill = _order("mafia_kill", "kill")
mafia_frame, can_frame = _order("mafia_frame", "frame")
doctor_protect, can_protect = _order("doctor_protect", "protect")
detective_investigate, can_investigate = _order("detective_investigate", "investigate")

# ---- the night ----

def _finding(world, target_id, framed, insane):
    """What is true of the target, what the detective is told, and why the two may differ."""
    true = player(world, target_id).get("faction")
    told = "mafia" if framed else true
    if insane:
        told = "town" if told == "mafia" else "mafia"
    reason = "insane_and_framed" if insane and framed else "insane" if insane else "framed" if framed else "none"
    return true, told, reason

def resolve_night(ctx, world):
    """Carries out the orders: frame, protect, kill, investigate.

    Every event that a player can see has a place of its own among the event ids
    of the night. The place is used up also when the event does not happen."""
    orders, rules, round = world.get_entity(INTENTS), world.get_entity(CONFIG), world.get_entity(PHASE).get("round")

    def order(name):  # (target, actor, event id), or Nones
        return [orders.get(name + suffix) for suffix in ("_target", "_actor", "_evt_id")]

    framed, _, frame_evt = order("frame")
    protected, doctor, protect_evt = order("protect")
    target, _, kill_evt = order("kill")
    suspect, detective, investigate_evt = order("investigate")

    out = [mut.del_prop(INTENTS, k) for k in orders.props]
    if framed:
        out.append(mut.set_prop(player_id(framed), "framed_on_round", round))
    for p in world.entities_by_kind("player"):
        if p.get("role_secret") == "doctor" and p.get("alive"):  # a night without protection frees the last one again
            out.append(mut.set_prop(p, "last_protected_id", protected or ""))
    if suspect:  # also when the detective dies this very night
        true, told, reason = _finding(world, suspect, suspect == framed, player(world, detective).get("sanity") == "insane")
        entry = {"round": round, "target_id": suspect, "result": told}
        audit = {"detective_id": detective, "target_id": suspect, "true_alignment": true, "delivered_alignment": told, "poisoned": true != told, "reason": reason}
        out += [
            mut.set_prop(player_id(detective), "investigation_log", list(player(world, detective).get("investigation_log")) + [entry]),
            evt.emit("investigation_audit", audit, visibility = HIDDEN, salience = 40, caused_by = [investigate_evt], event_id = ctx.next_event_id()),
        ]

    start, budget = rules.get("night_start_event_id"), rules.get("fixed_night_event_id_budget")
    use_up_ids(ctx, start + budget - SLOTS_FROM_END)
    save, dawn, result, end = [ctx.next_event_id() for _ in range(4)]

    saved = target and target == protected
    if saved:
        out.append(evt.emit("doctor_save", {"actor_id": target, "round": round}, visibility = HIDDEN + ["actor:" + doctor], salience = 90, caused_by = [kill_evt, protect_evt], event_id = save))
    if target and not saved:
        out += [
            eliminate(world, target, "night_kill"),
            evt.public("night_kill", obituary(world, target), salience = 85, caused_by = [kill_evt], event_id = dawn),
        ]
    else:
        out.append(evt.public("dawn_peaceful", {"round": round}, salience = 65, caused_by = [save] if saved else [], event_id = dawn))
    if suspect:
        causes = [investigate_evt] + ([frame_evt] if suspect == framed else [])
        out.append(evt.emit("investigation_result", entry, visibility = HIDDEN + ["actor:" + detective], salience = 75, caused_by = causes, event_id = result))
    out.append(finish(world, [target] if target and not saved else [], True, [dawn], event_id = end))
    use_up_ids(ctx, start + budget)
    return out
