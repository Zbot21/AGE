package starlark

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// quarry is a cartridge in which p1 to p3 dig ore out of one deposit at once. It
// is completed by a function named resolver and the cartridge call's arguments.
const quarry = `
def init(ctx, world):
    return [mut.create("deposit", "deposit", {"ore": 100})] + [mut.create(p, "digger", {"ore": 0}) for p in ("p1", "p2", "p3")]
def gate_(world, pending, controls):
    ids = [a.actor_id for a in world.actors()]
    if len(pending) == len(ids):
        return gate.run("turn", 1, requests = pending)
    return gate.wait({id: ["dig", "loop", "crash"] for id in ids})
def dig(ctx, world, args):
    id, n = ctx.next_event_id(), args["n"]
    return [mut.add("deposit", "ore", -n, lock_key = "deposit"), mut.add(ctx.actor_id, "ore", n), evt.public("dug", {"n": n}, event_id = id)]
def loop(ctx, world, args):
    while True:
        pass
def crash(ctx, world, args):
    return [mut.add("deposit", "ore", -1), 1 // 0]
def validate(world, dirty):
    if world.get_entity("deposit").get("ore") < 0:
        return "the deposit is overdrawn"
def view(ctx, world):
    return lens.view(entities = [world.get_entity("deposit")])
VERBS = [verb("dig", dig, roles = ["player"], params = [param.int("n")])] + [verb(n, f, roles = ["player"]) for n, f in [("loop", loop), ("crash", crash)]]
def declare(**kw):
    cartridge(name = "quarry", version = "1", check_gate = gate_, project_view = view, verbs = VERBS, init = init, validate = validate, max_steps = 20000, **kw)

def ration(ctx, world, batches, conflicts):
    """Everybody gets the same share of what they asked for."""
    left = world.get_entity("deposit").get("ore")
    digs = [b for b in batches if b.batch_id in conflicts[0].batch_ids]
    asked = {b.actor_id: -b.mutations[0].delta for b in digs}
    total = 0
    for n in asked.values():
        total += n
    if total <= left:
        return resolve(accept = digs)
    out = []
    for b in digs:
        got = fx.mul(asked[b.actor_id], fx.div(left, total, 1000000), 1000000)
        cut = asked[b.actor_id] - got
        out += [mut.add("deposit", "ore", cut), mut.add(b.actor_id, "ore", -cut)]
    return resolve(accept = digs, mutations = out,
        events = evt.public("rationed", {"left": left, "asked": total}, caused_by = [e.event_id for b in digs for e in b.events]))
`

func dig(actor string, n int64) abi.ActionRequest {
	a := action(actor, "r", "dig", 0)
	a.Args = obj{"n": abi.Int(n)}
	return a
}

// left returns how much ore is in the deposit.
func left(t *testing.T, e *engine.Engine) int64 {
	t.Helper()
	v, err := e.Peek("p1")
	if err != nil {
		t.Fatal(err)
	}
	return v.Entities[0].Props["ore"].Int64
}

func TestSimultaneousQuarry(t *testing.T) {
	for _, tc := range []struct {
		declare string
		acts    []abi.ActionRequest
		want    string
		left    int64
	}{
		{`declare(exec_mode = "simultaneous")`, []abi.ActionRequest{dig("p1", 60), dig("p2", 60), dig("p3", 1)}, "committed action_conflict action_conflict", 40},
		{`declare(exec_mode = "simultaneous", conflict_policy = "builtin:reject_all")`, []abi.ActionRequest{dig("p1", 60), dig("p2", 60), dig("p3", 1)},
			"action_conflict action_conflict action_conflict", 100},
		{`declare(exec_mode = "simultaneous", conflict_policy = "script:ration")`, []abi.ActionRequest{dig("p1", 50), dig("p2", 100), dig("p3", 50)}, "committed committed committed", 0},
		{`declare(exec_mode = "simultaneous", conflict_policy = ration)`, []abi.ActionRequest{dig("p1", 5), dig("p2", 10), dig("p3", 5)}, "committed committed committed", 80},
		{`declare(exec_mode = "simultaneous")`, []abi.ActionRequest{dig("p1", 7), action("p2", "r", "loop", 0), action("p3", "r", "crash", 0)}, "committed script_error script_error", 93},
		{`declare()`, []abi.ActionRequest{dig("p1", 60), dig("p2", 60), dig("p3", 1)}, "committed invariant_violation committed", 39}, // one after the other
	} {
		e, b, err := startRun(t, quarry+tc.declare, "p1", "p2", "p3")
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.SubmitAndRun(tc.acts...)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range res {
			if r.Status == "committed" {
				r.Code = r.Status
			}
			got = append(got, r.Code)
		}
		if strings.Join(got, " ") != tc.want || left(t, e) != tc.left {
			t.Errorf("%s: %v with %d left, want %s with %d", tc.declare, got, left(t, e), tc.want, tc.left)
		}
		if _, err := engine.Verify(b, Load, engine.VerifyOptions{StarlarkVersion: Version}); err != nil {
			t.Errorf("%s: %v", tc.declare, err)
		}
	}
}

func TestRationing(t *testing.T) {
	e, b, err := startRun(t, quarry+`declare(exec_mode = "simultaneous", conflict_policy = "script:ration")`, "p1", "p2", "p3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SubmitAndRun(dig("p1", 60), dig("p2", 90), dig("p3", 30)); err != nil { // 180 asked, 100 there
		t.Fatal(err)
	}
	evs, _ := b.Events(1, 1)
	if len(evs) != 4 || evs[3].Event.Type != "rationed" || !slices.Equal(evs[3].Event.CausedBy, []string{evs[0].Event.EventID, evs[1].Event.EventID, evs[2].Event.EventID}) {
		t.Errorf("events %+v", evs)
	}
	rows, _ := b.Audit(1, 1)
	net := map[string]int64{}
	for _, r := range rows {
		for _, m := range r.Mutations {
			net[m.EntityID] += m.AddDelta
		}
	}
	// 0.555555 of each request, rounded down; 1 of the 100 cannot be shared
	if want := map[string]int64{"deposit": -98, "p1": 33, "p2": 49, "p3": 16}; !reflect.DeepEqual(net, want) {
		t.Errorf("%v, want %v", net, want)
	}
}

// What a resolver may read, and mistakes it may make.
func TestResolverInterface(t *testing.T) {
	const tail = "\ndeclare(exec_mode = 'simultaneous', conflict_policy = 'script:f')"
	run := func(body string) (engine.Result, error) {
		e, _, err := startRun(t, quarry+"def f(ctx, world, batches, conflicts):\n    "+strings.ReplaceAll(body, "\n", "\n    ")+tail, "p1", "p2")
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.SubmitAndRun(dig("p1", 1), dig("p2", 2))
		if err != nil {
			return engine.Result{}, err
		}
		return res[1], nil
	}
	res, err := run(`
b, c, m = batches[1], conflicts[0], batches[1].mutations[0]
want = [("r", "verb", "p2", "dig", 1, 2, {}), ("lock:deposit", "lock_contention", 2), ("add", "deposit", "ore", -2, "deposit", None, None, None, None),
    ("dug", ["public"], 25, {"n": 2}), ("turn", None, 0, 1)]
got = [(b.batch_id[-1], b.source, b.actor_id, b.verb, b.priority, len(b.mutations), b.meta), (c.conflict_key, c.kind, len(c.batch_ids)),
    (m.op, m.entity_id, m.path, m.delta, m.lock_key, m.tag, m.from_id, m.actor, m.scheduled),
    (b.events[0].kind, list(b.events[0].visibility), b.events[0].salience, b.events[0].payload), (ctx.step_kind, ctx.actor_id, ctx.step, ctx.time)]
if got != want or b.batch_id != c.batch_ids[1] or world.get_entity("deposit").get("ore") != 100 or rng.int(1, 1) != 1:
    fail("got %s" % got)
id = ctx.next_event_id()
return resolve(accept = [batches[0]], drop = [b.batch_id], mutations = [None, [mut.create(ctx.alloc_id("x"), "x", tags = ["t"])]], events = [evt.public("e", event_id = id)])`)
	if err != nil || res.Code != "action_conflict" {
		t.Errorf("%+v, %v", res, err)
	}
	for body, want := range map[string]string{
		"return None":      "want resolve(...)",
		"return resolve()": "neither accepted nor dropped",
		"return resolve(accept = batches, drop = [batches[0]])":               "decided twice",
		"return resolve(accept = batches, mutations = evt.public('x'))":       "holds an event",
		"return resolve(accept = batches, events = mut.delete('p1'))":         "holds a mutation",
		"return resolve(accept = [1])":                                        "want batch",
		"return resolve(accept = batches, mutations = mut.add('zz', 'n', 1))": "does not exist",
		"while True:\n    pass":                                               "too many steps",
	} {
		if _, err := run(body); err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "halted") {
			t.Errorf("%s: %v, want %q", body, err, want)
		}
	}
	for args, want := range map[string]string{
		`exec_mode = "parallel"`:             "unknown exec_mode",
		`conflict_policy = "script:nothing"`: `defines no function "nothing"`,
		`conflict_policy = "script:VERBS"`:   "defines no function",
		`conflict_policy = "last_wins"`:      "is not builtin:first_wins",
		`conflict_policy = 3`:                "want string or function",
	} {
		if _, err := LoadFS(files(map[string]string{"cartridge.star": quarry + "declare(" + args + ")"}), nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", args, err, want)
		}
	}
}

// Every mut.* takes a lock_key.
func TestLockKeys(t *testing.T) {
	w := newWorld(t)
	for _, src := range []string{`create("e", "k", tags = ["t"], `, `delete("e", `, `del_prop("e", "p", `, `add("e", "p", 1, `, `add_tag("e", "t", `, `del_tag("e", "t", `, `set_owner("e", "r", `,
		`set_prop("e", "p", 1, `, `link("e", "r", "f", `, `unlink("e", "r", "f", `, `set_rel_meta("e", "r", "f", {}, `, `spawn_actor("a", "r", `, `retire_actor("a", `, `schedule_event("f", 1, `, `cancel_event("x", `} {
		v, err := eval(t, w, "return mut."+src+`lock_key = "k")`)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		out, err := output(v)
		if err != nil || out.Mutations[0].LockKey != "k" || out.Mutations[0].Op != src[:strings.Index(src, "(")] {
			t.Errorf("%s: %+v, %v", src, out, err)
		}
	}
	for _, bad := range []string{`""`, "3"} {
		if _, err := eval(t, w, fmt.Sprintf(`return mut.delete("e", lock_key = %s)`, bad)); err == nil {
			t.Errorf("lock_key = %s was accepted", bad)
		}
	}
	if _, err := eval(t, w, `return mut.delete("e", lock_key = None)`); err != nil {
		t.Error(err)
	}
	if _, err := eval(t, w, `return mut.delete("e", lock = "k")`); err == nil {
		t.Error("an unknown keyword was accepted")
	}
}

// A budget that runs out is told apart from other failures in the audit log.
func TestSimultaneousBudget(t *testing.T) {
	e, b, err := startRun(t, quarry+`declare(exec_mode = "simultaneous")`, "p1", "p2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SubmitAndRun(action("p1", "r", "loop", 0), dig("p2", 1)); err != nil {
		t.Fatal(err)
	}
	rows, _ := b.Audit(1, 1)
	if !slices.ContainsFunc(rows, func(r store.AuditRow) bool {
		return r.Kind == "script_error" && r.ActorID == "p1" && strings.Contains(r.Detail, "step budget")
	}) {
		t.Errorf("audit log: %+v", rows)
	}
	if evs, _ := e.Chronicle("p2", 0, 9); len(evs) != 1 || evs[0].Type != "dug" {
		t.Errorf("p2 sees %+v", evs)
	}
}
