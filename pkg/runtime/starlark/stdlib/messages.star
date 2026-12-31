# @age/messages.star: channels, messages and discussion phases as ordinary
# entities and relations. The engine knows nothing of them.
#
#   load("@age/messages.star", "messages")
#
#   registry = {"verbs": [...], "on_step_end": [..., hook("messages.compact_channels", messages.compact_channels, step_kinds = [...])]}
#   messages.register_verbs(registry, roles = ["player"])
#   cartridge(name = ..., check_gate = ..., project_view = ..., **registry)
#
# A message is readable by whoever could read its channel when it arrived. That
# audience is fixed once: as the visibility of its chronicle event, and as the
# "readers" of the message entity. The lens reads the one and the archive the
# other, so compaction never changes what anybody can read.

PHASE = "phase:current"
ALL_SEEING = ["dm", "observer"]  # roles that see every channel, true senders and messages in transit
LEDGER = ["role:" + r for r in ALL_SEEING]
RESOLVER = "messages.writable_channels"
DELIVER = "messages.deliver"
ACTIVE, IN_TRANSIT = "msg:active", "msg:in_transit"
MAX_NOTE_BYTES = 200
MESSAGE_FRAME_BYTES = 64  # what project_channels counts per message on top of its text

# ---- schemas ----

def channel(id, name, visibility_mode = "members", history_policy = "join_forward", allowed_roles = [], locked = False,
            max_msgs_per_actor_per_phase = 0, max_msgs_per_phase = 0, max_body_bytes = 1000, hot_window = 50):
    """Creates a channel. A maximum of 0 means no limit."""
    if visibility_mode not in ("public", "members", "role"):
        fail("channel %s: unknown visibility_mode %s" % (id, visibility_mode))
    if history_policy not in ("join_forward", "full_on_join"):
        fail("channel %s: unknown history_policy %s" % (id, history_policy))
    if history_policy == "full_on_join" and visibility_mode == "members":
        fail("channel %s: full_on_join needs visibility_mode role or public, because archived events cannot be reopened to a new member" % id)
    if min(max_msgs_per_actor_per_phase, max_msgs_per_phase, max_body_bytes, hot_window) < 0:
        fail("channel %s: limits must not be negative" % id)
    return mut.create(id, "channel", {
        "name": name,
        "visibility_mode": visibility_mode,
        "history_policy": history_policy,
        "allowed_roles": allowed_roles,
        "locked": locked,
        "max_msgs_per_actor_per_phase": max_msgs_per_actor_per_phase,
        "max_msgs_per_phase": max_msgs_per_phase,
        "max_body_bytes": max_body_bytes,
        "seq_counter": 0,
        "phase_msg_count": 0,
        "hot_window": hot_window,
        "archived_before_seq": 0,
    })

def join(world, entity_id, channel_id, can_read = True, can_write = True, hidden_member = False):
    """Makes an actor's entity a member from now on. Call it again whenever reading is granted anew."""
    ch = world.get_entity(channel_id)  # None while the channel is being created in the same batch
    seq = ch.get("seq_counter") if ch else 0
    whole = ch and ch.get("history_policy") == "full_on_join"
    return mut.link(entity_id, "MEMBER_OF", channel_id, {
        "can_read": can_read,
        "can_write": can_write,
        "hidden_member": hidden_member,
        "joined_at_seq": seq + 1,
        "last_seen_seq": 0 if whole else seq,
        "phase_sent": 0,
    })

PHASE_PROPS = {
    "name": "",
    "round": 0,
    "mode": "open_floor",
    "exec_mode": "sequential",
    "active_actor_ids": [],
    "allowed_verbs": ["post_message", "pass"],
    "speaker_index": 0,
    "passed_actor_ids": [],
    "active_channel_ids": [],  # where one may post; empty means anywhere
    "deadline_time": 0,  # 0 means none
}
MODES = ("talking_stick", "open_floor", "subset_simultaneous", "all_simultaneous")

def _check_phase(props):
    for k in props:
        if k not in PHASE_PROPS:
            fail("phase: unknown property %s" % k)
    if props.get("mode", "open_floor") not in MODES:
        fail("phase: unknown mode %s" % props["mode"])

def phase(id = PHASE, **props):
    """Creates the phase entity."""
    _check_phase(props)
    return mut.create(id, "phase", dict(PHASE_PROPS, **props))

def begin_phase(world, phase_entity_id = PHASE, **props):
    """Moves to the next phase: changes the given properties and starts speakers, passes and message counts afresh."""
    _check_phase(props)
    fresh = dict({"speaker_index": 0, "passed_actor_ids": []}, **props)
    out = [mut.set_prop(phase_entity_id, k, v) for k, v in fresh.items()]
    for ch in world.entities_by_kind("channel"):
        if ch.get("phase_msg_count"):
            out.append(mut.set_prop(ch, "phase_msg_count", 0))
        for r in world.in_edges(ch.id, "MEMBER_OF"):
            meta = r.meta
            if meta.get("phase_sent"):
                out.append(mut.set_rel_meta(r.from_id, "MEMBER_OF", ch.id, dict(meta, phase_sent = 0)))
    return out

# ---- permissions ----

def _find_actor(world, actor_id):
    for a in world.actors():
        if a.actor_id == actor_id and a.active:
            return a
    return None

def _members(world, ch):
    return {r.from_id: r.meta for r in world.in_edges(ch.id, "MEMBER_OF")}

def _has_role(ch, role):
    return ch.get("visibility_mode") == "role" and role in ch.get("allowed_roles", [])

def _can_read(ch, role, meta):
    return role in ALL_SEEING or ch.get("visibility_mode") == "public" or _has_role(ch, role) or bool(meta and meta.get("can_read"))

def _reads_all(ch, role):
    """Whether the role alone opens the whole transcript, from seq 1."""
    return role in ALL_SEEING or (ch.get("history_policy") == "full_on_join" and (ch.get("visibility_mode") == "public" or _has_role(ch, role)))

def _can_write(ch, role, meta, phase):
    """Writing needs a membership that allows it, or one of the channel's roles. A lock is checked apart."""
    if phase and phase.get("active_channel_ids") and ch.id not in phase.get("active_channel_ids"):
        return False
    by_role = _has_role(ch, role)
    if meta == None:
        return by_role
    return bool(meta.get("can_write")) and (ch.get("visibility_mode") != "role" or by_role or bool(meta.get("can_read")))

def _readers(world, ch, members, seq):
    """The actors who may read message seq by name, not through a role or because the channel is open."""
    out = []
    for a in world.actors():
        meta = members.get(a.entity_id)
        if a.active and _can_read(ch, a.role, meta) and not _reads_all(ch, a.role) and _reads_from(meta) <= seq:
            out.append(a.actor_id)
    return out

def _reads_from(meta):
    """The first seq a membership opens. One that grants no reading sets no limit
    to what a role or an open channel shows."""
    return meta["joined_at_seq"] if meta and meta.get("can_read") else 1

def _roster(world, ch, members, truth):
    """The entities listed as members: on a role channel whoever has the role now
    or may read by membership. Hidden ones are for ALL_SEEING only."""
    ids = {id: True for id, m in members.items() if ch.get("visibility_mode") != "role" or m.get("can_read")}
    for a in world.actors():
        if a.active and a.entity_id and _has_role(ch, a.role) and a.role not in ALL_SEEING:
            ids[a.entity_id] = True
    return [id for id in ids if truth or not members.get(id, {}).get("hidden_member")]

def _scope(ch, readers):
    vis = ["actor:" + id for id in readers] + LEDGER
    if ch.get("history_policy") == "full_on_join":
        vis += ["public"] if ch.get("visibility_mode") == "public" else ["role:" + r for r in ch.get("allowed_roles", []) if r not in ALL_SEEING]
    return vis

# ---- verbs ----

def register_verbs(registry, roles = ["player"], forging = False, forge_roles = [], delays = False, phase_entity_id = PHASE, referee_roles = ALL_SEEING):
    """Adds post_message and pass, with the resolver and the hook they need, to
    a dict of cartridge() arguments, and returns it.

    forging adds the parameter claimed_sender_id, for actors whose entity has the
    tag can_forge or whose role is in forge_roles. delays adds deliver_delay_time.
    referee_roles may use both verbs although no phase waits for them."""
    params = [
        param.dynamic_enum("channel_id", RESOLVER, description = "where to post"),
        param.string("body", description = "the text of the message"),
    ]
    if forging:
        params.append(param.string("claimed_sender_id", required = False, description = "the sender others will see, if you can forge one"))
    if delays:
        params.append(param.int("deliver_delay_time", min = 0, max = 1 << 40, required = False, description = "game time the message spends in transit"))
    registry.setdefault("verbs", []).extend([
        verb(
            "post_message",
            lambda ctx, world, args: _post_message(ctx, world, args, phase_entity_id, forge_roles),
            roles = roles,
            params = params,
            can_use = lambda ctx, world: _may_speak(world, ctx, "post_message", phase_entity_id, referee_roles),
            description = "Post a message to a channel.",
        ),
        verb(
            "pass",
            lambda ctx, world, args: _pass(ctx, world, args, phase_entity_id),
            roles = roles,
            params = [param.string("note", required = False, description = "a brief cue for the others, such as: yields the floor")],
            can_use = lambda ctx, world: _may_speak(world, ctx, "pass", phase_entity_id, referee_roles),
            description = "Say nothing more in this phase.",
        ),
    ])
    registry.setdefault("resolvers", {})[RESOLVER] = writable_channels
    registry.setdefault("hooks", []).append(hook(DELIVER, deliver))
    return registry

def _may_speak(world, ctx, verb, phase_entity_id, referee_roles):
    """Stops what was submitted in an earlier phase: the engine checks who may act when a request arrives, not when it runs."""
    now = world.get_entity(phase_entity_id)
    return not now or ctx.role in referee_roles or (ctx.actor_id in _expected(now) and verb in now.get("allowed_verbs"))

def writable_channels(ctx, view):
    return [e.id for e in view.entities if e.kind == "channel" and e.get("can_post")]

def _payload(ch, m):
    return {
        "channel_id": ch.id,
        "seq": m["seq"],
        "claimed_sender_id": m["claimed_sender_id"],
        "body": m["body"],
        "phase_name": m["phase_name"],
        "posted_step": m["posted_step"],
        "posted_time": m["posted_time"],
    }

def _post_message(ctx, world, args, phase_entity_id, forge_roles):
    me, ch, now = _find_actor(world, ctx.actor_id), world.get_entity(args["channel_id"]), world.get_entity(phase_entity_id)
    if not me.entity_id:
        fail("actor %s has no entity to author messages with" % me.actor_id)
    members = _members(world, ch) if ch and ch.kind == "channel" else {}
    meta, body = members.get(me.entity_id), args["body"]
    if not ch or ch.kind != "channel" or not _can_write(ch, me.role, meta, now):
        return reject("you cannot post in this channel")
    if ch.get("locked"):
        return reject("the channel is locked")
    if not body:
        return reject("the message is empty")
    limit = ch.get("max_body_bytes", 0)
    if limit and len(body) > limit:  # len of a string counts its UTF-8 bytes
        return reject("the message has %d bytes, the channel allows %d" % (len(body), limit))
    limit, sent = ch.get("max_msgs_per_actor_per_phase", 0), (meta or {}).get("phase_sent", 0)
    if limit and sent >= limit:
        return reject("you have posted all %d messages you may in this phase" % limit)
    limit = ch.get("max_msgs_per_phase", 0)
    if limit and ch.get("phase_msg_count", 0) >= limit:
        return reject("the channel has reached its %d messages for this phase" % limit)
    claimed = args.get("claimed_sender_id") or me.actor_id
    if claimed != me.actor_id and me.role not in forge_roles and not world.get_entity(me.entity_id).has_tag("can_forge"):
        return reject("you cannot post under another name")

    seq, id, posted = ch.get("seq_counter", 0) + 1, ctx.alloc_id("msg"), ctx.next_event_id()
    due = ctx.time + (args.get("deliver_delay_time") or 0)
    now_readable = due == ctx.time
    readers = _readers(world, ch, members, seq) if now_readable else []
    m = {
        "seq": seq,
        "body": body,
        "true_sender_id": me.actor_id,
        "claimed_sender_id": claimed,
        "phase_name": now.get("name") if now else "",
        "posted_step": ctx.step + 1,  # the step this action commits
        "posted_time": ctx.time,
        "deliver_at_time": due,
        "delivered": now_readable,
        "readers": readers,
    }

    # Someone who writes by role gets an edge to count on. It grants no reading,
    # so nothing is left of it when the role goes.
    mine = meta or {"can_read": False, "can_write": True, "hidden_member": False, "joined_at_seq": 1 if ch.get("history_policy") == "full_on_join" else seq}
    out = [
        mut.create(id, "message", m, tags = [ACTIVE if now_readable else IN_TRANSIT]),
        mut.link(id, "POSTED_IN", ch, {"seq": seq}),
        mut.link(me.entity_id, "AUTHORED", id),
        mut.link(me.entity_id, "MEMBER_OF", ch, dict(mine, last_seen_seq = seq, phase_sent = sent + 1)),
        mut.set_prop(ch, "seq_counter", seq),
        mut.add(ch, "phase_msg_count", 1),
    ]
    if now_readable:
        out.append(evt.emit("message_posted", _payload(ch, m), visibility = _scope(ch, readers), salience = 20, event_id = posted))
    else:
        out += [
            evt.emit("message_posted", dict(_payload(ch, m), deliver_at_time = due), visibility = ["actor:" + me.actor_id] + LEDGER, salience = 20, event_id = posted),
            mut.schedule_event(DELIVER, due, target_id = id, caused_by = [posted]),
        ]
    if claimed != me.actor_id:
        truth = {"channel_id": ch.id, "seq": seq, "claimed_sender_id": claimed, "true_sender_id": me.actor_id}
        out.append(evt.emit("message_forged", truth, visibility = LEDGER, salience = 50, caused_by = [posted]))
    return out

def _pass(ctx, world, args, phase_entity_id):
    now = world.get_entity(phase_entity_id)
    if not now:
        return reject("there is no discussion to pass in")
    note = args.get("note") or ""
    if len(note) > MAX_NOTE_BYTES:
        return reject("the note has %d bytes, %d are allowed" % (len(note), MAX_NOTE_BYTES))
    me, out, vis = _find_actor(world, ctx.actor_id), [], {v: True for v in ["actor:" + ctx.actor_id] + LEDGER}
    for id in now.get("active_channel_ids", []):
        ch = world.get_entity(id)
        members = _members(world, ch) if ch else {}
        mine = members.get(me.entity_id)
        # Only rooms where the actor is known to be hear of it, so not one they listen in on.
        if not ch or not (_can_write(ch, me.role, mine, now) or (_can_read(ch, me.role, mine) and not (mine or {}).get("hidden_member"))):
            continue
        for v in _scope(ch, _readers(world, ch, members, ch.get("seq_counter", 0) + 1)):
            vis[v] = True
        if mine and _can_read(ch, me.role, mine) and mine.get("last_seen_seq", 0) < ch.get("seq_counter", 0):
            out.append(mut.set_rel_meta(me.entity_id, "MEMBER_OF", ch, dict(mine, last_seen_seq = ch.get("seq_counter"))))
    if not now.get("active_channel_ids"):  # no channel says who is listening: tell those who take part
        for id in now.get("active_actor_ids", []):
            vis["actor:" + id] = True
    passed = now.get("passed_actor_ids", [])
    if me.actor_id not in passed:
        out.append(mut.set_prop(now, "passed_actor_ids", passed + [me.actor_id]))
    if now.get("mode") == "talking_stick":
        out.append(mut.add(now, "speaker_index", 1))
    return out + [evt.emit("passed", {"actor_id": me.actor_id, "note": note}, visibility = list(vis), salience = 10)]

def deliver(ctx, world):
    """Scheduled hook: a message in transit arrives."""
    e = world.get_entity(ctx.event.target_id)
    where = world.out_edges(ctx.event.target_id, "POSTED_IN")
    if not e or not where or e.get("delivered"):  # the cartridge removed it, or its channel
        return None
    ch = world.get_entity(where[0].to_id)
    members, seq = _members(world, ch), e.get("seq")
    readers = _readers(world, ch, members, seq)
    out = [
        mut.set_prop(e, "delivered", True),
        mut.set_prop(e, "readers", readers),
        mut.del_tag(e, IN_TRANSIT),
        mut.add_tag(e, ACTIVE),
        evt.emit("message_delivered", _payload(ch, e.props), visibility = _scope(ch, readers), salience = 20, caused_by = ctx.event.caused_by),
    ]
    # It is news to its readers, even if they have seen later messages. Nobody else
    # may notice that anything came.
    told = {a.entity_id: True for a in world.actors() if a.active and (a.actor_id in readers or _reads_all(ch, a.role))}
    for entity_id, meta in members.items():
        if entity_id in told and meta.get("last_seen_seq", 0) >= seq:
            out.append(mut.set_rel_meta(entity_id, "MEMBER_OF", ch, dict(meta, last_seen_seq = seq - 1)))
    return out

# ---- gate ----

def _expected(p):
    """The actors a phase is waiting for."""
    mode, active = p.get("mode"), p.get("active_actor_ids")
    if mode == "talking_stick":
        return [active[p.get("speaker_index") % len(active)]] if active else []
    if mode == "open_floor":
        return [a for a in active if a not in p.get("passed_actor_ids")]
    return active

def phase_gate(world, pending, controls, phase_entity_id = PHASE, step_kind = None, time_delta = None, referees = {}):
    """Decides from the phase entity alone who may act and what runs next.

    Leaving a phase is up to an on_step_end hook, which changes the phase entity.
    An "advance" control moves time by 1; it and force_advance_step also run a
    simultaneous phase with whoever has submitted, as does its deadline. step_kind
    defaults to the phase's name; time_delta to 0 for talk and 1 for simultaneous phases.
    referees maps actors to verbs they may use although nobody waits for them (their
    roles belong in referee_roles of register_verbs if they post); the
    cartridge runs their requests itself before it asks phase_gate.

    A post_message or pass left over from an earlier phase, by someone who may not
    use it now, is run in a step of kind "stale" and comes to nothing. Other verbs
    of the cartridge stay queued until a phase allows them."""
    p = world.get_entity(phase_entity_id)
    ids, verbs = _expected(p), p.get("allowed_verbs")
    kinds = [c.kind for c in controls]
    ticked = "advance" in kinds
    pushed = ticked or "force_advance_step" in kinds
    kind = step_kind or p.get("name")

    awaited = dict(referees, **{a: verbs for a in ids})
    ready = [r for r in pending if r.actor_id in ids and r.verb in verbs]
    stale = [r for r in pending if r not in ready and r.actor_id not in referees and r.verb in ("post_message", "pass")]
    if stale and not pushed:  # a control belongs to the step it was meant for
        return gate.run("stale", 0, requests = stale, awaited = awaited)

    if p.get("mode") in ("talking_stick", "open_floor"):
        if not ready and not pushed:
            return gate.wait(awaited)
        ready, delta = ready[:1], 0
    else:
        late = p.get("deadline_time") > 0 and world.time() >= p.get("deadline_time")
        if len(ready) < len(ids) and not pushed and not late:
            return gate.wait(awaited)
        delta = 1
    if time_delta != None:
        delta = time_delta
    return gate.run(kind, max(delta, 1 if ticked else 0), requests = ready, awaited = awaited, exec_mode = p.get("exec_mode"))

# ---- lens ----

def project_channels(actor_id, role, world, window_mode = "unread_or_last_k", k = 20, max_bytes = 16384, overlap = 3, phase_entity_id = PHASE):
    """Returns one entity for each channel the actor may read or write, with a
    window of its messages: the last k, or under unread_or_last_k everything unread
    and overlap messages before it when that reaches further back. The oldest are cut until
    a channel's window fits in max_bytes."""
    if window_mode not in ("unread_or_last_k", "last_k"):
        fail("project_channels: unknown window_mode %s" % window_mode)
    me = _find_actor(world, actor_id)
    if not me:
        return []
    now, out = world.get_entity(phase_entity_id), []
    names = {a.entity_id: a.actor_id for a in world.actors() if a.entity_id}
    for ch in world.entities_by_kind("channel"):
        members = _members(world, ch)
        meta = members.get(me.entity_id)
        can_read, can_write = _can_read(ch, role, meta), _can_write(ch, role, meta, now)
        if can_read or can_write:
            out.append(_project_channel(world, ch, me, role, members, meta, can_read, can_write, names, window_mode, k, max_bytes, overlap))
    return out

def _project_channel(world, ch, me, role, members, meta, can_read, can_write, names, window_mode, k, max_bytes, overlap):
    truth, whole = role in ALL_SEEING, _reads_all(ch, role)
    first, seen = 1 if whole else _reads_from(meta), (meta or {}).get("last_seen_seq", 0)
    hot = sorted([(r.meta["seq"], r.from_id) for r in world.in_edges(ch.id, "POSTED_IN")])
    shown = []
    for seq, id in hot if can_read else []:
        m = world.get_entity(id)
        if truth or (m.get("delivered") and (whole or (seq >= first and me.actor_id in m.get("readers", [])))):
            shown.append(m)

    # Only a membership that grants reading says since when, so only it can count.
    counted = whole or bool(meta and meta.get("can_read"))
    fresh = [i for i, m in enumerate(shown) if m.get("seq") > seen] if counted else []
    start = max(0, len(shown) - k)
    if window_mode == "unread_or_last_k" and fresh and not truth:
        start = min(start, max(0, fresh[0] - overlap))
    window, room = [], max_bytes
    for m in reversed(shown[start:]):
        room -= len(m.get("body")) + len(m.get("claimed_sender_id")) + len(m.get("phase_name")) + MESSAGE_FRAME_BYTES
        if room < 0:
            break
        window.append(_project_message(m, truth))

    # What was compacted away is unread too. An archived seq is one that has no
    # entity left; before joining, or without a membership to count from, it is not theirs.
    archived, old = ch.get("archived_before_seq", 0), 0
    if archived < first or not counted or not can_read:
        archived = 0
    else:
        after = max(seen, first - 1)
        old = max(0, archived - after) - len([1 for seq, _ in hot if after < seq and seq <= archived])
    props = {
        "name": ch.get("name"),
        "visibility_mode": ch.get("visibility_mode"),
        "history_policy": ch.get("history_policy"),
        "locked": ch.get("locked", False),
        "can_post": can_write and not ch.get("locked"),
        "max_body_bytes": ch.get("max_body_bytes", 0),
        "messages": window[::-1],
        "truncated": len(window) < len(shown) - start,
        "unread_count": len(fresh) + old,
        "archived_before_seq": archived,
        "members": sorted([names.get(id, id) for id in _roster(world, ch, members, truth)]) if can_read else [],
    }
    if truth:
        props["hidden_members"] = sorted([names.get(id, id) for id, m in members.items() if m.get("hidden_member")])
    return lens.entity(ch.id, "channel", props)

def _project_message(m, truth):
    out = {k: m.get(k) for k in ("seq", "body", "phase_name", "posted_step", "posted_time")}
    if not truth:
        out["sender"] = m.get("claimed_sender_id")
        return out
    for k in ("claimed_sender_id", "true_sender_id", "delivered", "deliver_at_time"):
        out[k] = m.get(k)
    out["forged"] = m.get("claimed_sender_id") != m.get("true_sender_id")
    return out

# ---- compaction ----

def compact_channels(ctx, world):
    """on_step_end hook: drops delivered messages older than each channel's hot
    window. Their chronicle events remain. Rules cannot read a dropped message."""
    out = []
    for ch in world.entities_by_kind("channel"):
        cut, last = ch.get("seq_counter", 0) - ch.get("hot_window", 50), 0
        for r in world.in_edges(ch.id, "POSTED_IN") if cut > 0 else []:
            seq = r.meta["seq"]
            if seq > cut or not world.get_entity(r.from_id).get("delivered"):
                continue
            out.append(mut.unlink(r.from_id, "POSTED_IN", ch))
            out += [mut.unlink(a.from_id, "AUTHORED", r.from_id) for a in world.in_edges(r.from_id, "AUTHORED")]
            out.append(mut.delete(r.from_id))
            last = max(last, seq)
        if last > ch.get("archived_before_seq", 0):
            out.append(mut.set_prop(ch, "archived_before_seq", last))
    return out

messages = module(
    "messages",
    channel = channel,
    join = join,
    phase = phase,
    begin_phase = begin_phase,
    register_verbs = register_verbs,
    writable_channels = writable_channels,
    deliver = deliver,
    phase_gate = phase_gate,
    project_channels = project_channels,
    compact_channels = compact_channels,
)
