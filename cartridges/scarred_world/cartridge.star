# Two polities dig one deposit of ore at the same time until nothing is left. The
# land collapses, and 200 years later a successor finds the ruin.
#
# config: ore  what the deposit holds, 120 by default

ORE = config.get("ore", 120)
CAPACITY = 10     # ore that a polity of size 1 can dig in a turn
GROWTH_COST = 15  # ore for one more size
SILENCE = 200     # years from the collapse to the successors
RELICS = 3        # what there is to find in the ruin
SCALE = 1000000   # of fixed-point fractions

WORLD, DEPOSIT = "world", "deposit"
HIGHLANDS, LOWLANDS = "highlands", "lowlands"

def polity_id(actor_id):
    return "polity_" + actor_id

def init(ctx, world):
    founders = [a.actor_id for a in world.actors() if a.role == "polity"]
    if len(founders) != 2:
        fail("scarred_world needs exactly two actors with the role polity")
    out = [
        mut.create(WORLD, "world", {"era": "rise"}),
        mut.create(HIGHLANDS, "region", {"fertile": True}),
        mut.create(LOWLANDS, "region", {"fertile": True}),
        mut.link(HIGHLANDS, "borders", LOWLANDS),
        mut.create(DEPOSIT, "deposit", {"ore": ORE}),
        mut.link(DEPOSIT, "lies_in", HIGHLANDS),
    ]
    for actor, home in zip(founders, [HIGHLANDS, LOWLANDS]):
        out += [mut.create(polity_id(actor), "polity", {"ore": 0, "size": 1}), mut.link(polity_id(actor), "settled", home)]
    return out

def check_gate(world, pending, controls):
    w = world.get_entity(WORLD)
    era = w.get("era")
    if era == "rise":
        verbs = {a.actor_id: ["mine", "grow", "rest"] for a in world.actors() if a.role == "polity"}
        if len(pending) < len(verbs):
            return gate.wait(verbs)
        return gate.run("turn", 1, requests = pending)
    if era == "silence":
        return gate.jump("silence") # nobody lives to see it
    heir = w.get("heir")
    if era == "ruin":
        # Nothing happens until somebody is there to play the successor.
        if heir not in world.connected_actors():
            return gate.wait({heir: []})
        return gate.run("arrival", 0)
    if w.get("relics") == RELICS:
        return gate.ended("the successors know what happened here")
    if not pending:
        return gate.wait({heir: ["excavate"]})
    return gate.run("turn", 1, requests = pending)

# ---- the rise ----

def mine(ctx, world, args):
    me = world.get_entity(polity_id(ctx.actor_id))
    if args["amount"] > CAPACITY * me.get("size"):
        return reject("you can dig %d at most" % (CAPACITY * me.get("size")))
    n = min(args["amount"], world.get_entity(DEPOSIT).get("ore"))
    # The lock puts everybody who digs into one conflict, for ration to settle.
    return [
        mut.add(DEPOSIT, "ore", -n, lock_key = DEPOSIT),
        mut.add(me, "ore", n),
        evt.public("dug", {"polity": me.id, "asked": n}),
    ]

def grow(ctx, world, args):
    me = world.get_entity(polity_id(ctx.actor_id))
    return [
        mut.add(me, "ore", -GROWTH_COST),
        mut.add(me, "size", 1),
        evt.public("grew", {"polity": me.id, "size": me.get("size") + 1}),
    ]

def can_grow(ctx, world):
    return world.get_entity(polity_id(ctx.actor_id)).get("ore") >= GROWTH_COST

def rest(ctx, world, args):
    return None

def ration(ctx, world, batches, conflicts):
    """Whoever digs gets the same share of what they asked for, if there is too little."""
    digs = [b for b in batches if b.batch_id in conflicts[0].batch_ids]
    asked = [-[m for m in b.mutations if m.entity_id == DEPOSIT][0].delta for b in digs]
    ore, total = world.get_entity(DEPOSIT).get("ore"), 0
    for n in asked:
        total += n
    if total <= ore:
        return resolve(accept = digs)
    share = fx.div(ore, total, SCALE)
    got = [fx.mul(n, share, SCALE) for n in asked]
    rest = ore
    for n in got:
        rest -= n
    out, shares = [], {}
    for i, b in enumerate(digs):
        more = min(rest, asked[i] - got[i]) # what rounding left goes to whoever was first
        rest -= more
        cut, me = asked[i] - got[i] - more, polity_id(b.actor_id)
        shares[me] = got[i] + more
        out += [mut.add(DEPOSIT, "ore", cut), mut.add(me, "ore", -cut)]
    causes = [e.event_id for b in digs for e in b.events]
    return resolve(accept = digs, mutations = out, events = evt.public("rationed", {"ore": ore, "asked": total, "shares": shares}, salience = 50, caused_by = causes))

# ---- the fall ----

def ecology(ctx, world):
    w = world.get_entity(WORLD)
    if w.get("era") != "rise" or world.get_entity(DEPOSIT).get("ore") > 0:
        return None
    collapse = ctx.next_event_id()
    return [
        mut.set_prop(WORLD, "era", "silence"),
        [mut.set_prop(r, "fertile", False) for r in (HIGHLANDS, LOWLANDS)],
        evt.public("collapse", {"region": HIGHLANDS}, salience = 100, event_id = collapse),
        mut.schedule_event("recovery", ctx.time + SILENCE, target_id = HIGHLANDS, payload = {"collapse": collapse}, caused_by = [collapse]),
    ]

def recovery(ctx, world):
    causes = [ctx.event.payload["collapse"]]
    ruin, heir = ctx.alloc_id("ruin"), ctx.alloc_id("heir")
    out = [
        mut.create(ruin, "ruin", {"collapse": causes[0]}),
        mut.link(ruin, "lies_in", ctx.event.target_id),
        evt.public("ruin_formed", {"ruin": ruin}, salience = 60, caused_by = causes),
        mut.create(polity_id(heir), "polity", {"ore": 0, "size": 1}),
        mut.link(polity_id(heir), "settled", LOWLANDS),
        mut.set_prop(LOWLANDS, "fertile", True),
        mut.spawn_actor(heir, "successor", polity_id(heir)),
        evt.public("successor_arose", {"polity": polity_id(heir)}, salience = 80, caused_by = causes),
        mut.set_prop(WORLD, "era", "ruin"),
        mut.set_prop(WORLD, "heir", heir),
        mut.set_prop(WORLD, "ruin", ruin),
        mut.set_prop(WORLD, "relics", 0),
    ]
    for a in world.actors():
        if a.role == "polity" and a.active:
            out += [mut.retire_actor(a.actor_id), mut.delete(polity_id(a.actor_id))]
    return out

# ---- what comes after ----

def arrival(ctx, world):
    w = world.get_entity(WORLD)
    collapse = world.get_entity(w.get("ruin")).get("collapse")
    return [mut.set_prop(WORLD, "era", "after"), evt.public("resettled", {"polity": polity_id(w.get("heir"))}, caused_by = [collapse])]

def excavate(ctx, world, args):
    w = world.get_entity(WORLD)
    collapse = world.get_entity(w.get("ruin")).get("collapse")
    return [
        mut.add(WORLD, "relics", 1),
        evt.scoped("relic_found", {"ruin": w.get("ruin"), "number": w.get("relics") + 1}, actors = [ctx.actor_id], salience = 40, caused_by = [collapse]),
    ]

def validate(world, dirty):
    for id in dirty.entity_ids:
        e = world.get_entity(id)
        if e and e.kind in ("deposit", "polity") and e.get("ore") < 0:
            return "%s has %d ore" % (id, e.get("ore"))

def project_view(ctx, world):
    """Everything is in the open, except how much ore another polity has."""
    seen = []
    for kind in ("world", "region", "deposit", "ruin"):
        seen += world.entities_by_kind(kind)
    for p in world.entities_by_kind("polity"):
        mine = p.id == polity_id(ctx.actor_id)
        seen.append(p if mine else lens.entity(p.id, "polity", {"size": p.get("size")}))
    links = []
    for e in seen:
        links += [r for t in ("borders", "lies_in", "settled") for r in world.out_edges(e.id, t)]
    return lens.view(entities = seen, relations = links)

def default_action(ctx, world):
    return action("rest") if ctx.role == "polity" else None

def digger(ctx, view):
    """Grows once it can, and otherwise digs all it can."""
    if "grow" in [a.verb for a in view.affordances] and rng.int(1, 2) == 1:
        return action("grow", rationale = "more hands dig more")
    return action("mine", {"amount": CAPACITY * view.get_entity(polity_id(ctx.actor_id)).get("size")}, rationale = "what I leave, others take")

cartridge(
    name = "scarred_world",
    version = "1.0.0",
    entity_kinds = ["world", "region", "deposit", "polity", "ruin"],
    exec_mode = "simultaneous",
    conflict_policy = ration,
    init = init,
    check_gate = check_gate,
    validate = validate,
    project_view = project_view,
    default_action = default_action,
    bots = {"digger": digger},
    verbs = [
        verb("mine", mine, roles = ["polity"], params = [param.int("amount", min = 1)], description = "Dig ore. If all ask for more than there is, everybody gets the same share of what they asked for."),
        verb("grow", grow, roles = ["polity"], can_use = can_grow, description = "Spend %d ore to grow by one size, which lets you dig %d more." % (GROWTH_COST, CAPACITY)),
        verb("rest", rest, roles = ["polity"], description = "Do nothing."),
        verb("excavate", excavate, roles = ["successor"], description = "Search the ruin."),
    ],
    hooks = [hook("recovery", recovery)],
    on_step_end = [
        hook("ecology", ecology, step_kinds = ["turn"]),
        hook("arrival", arrival, step_kinds = ["arrival"]),
    ],
)
