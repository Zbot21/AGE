package transport_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

func tackle() args { return args{"move": "tackle"} }

func setHP(monster string, hp int) args {
	return args{"monster": monster, "prop": "hp", "value": hp}
}

// Both transports keep the same contract: p1 plays over one and p2 over the other.
func TestActionContract(t *testing.T) {
	for _, first := range []string{"mcp", "http"} {
		t.Run(first, func(t *testing.T) {
			r := serve(t, setup{cart: duel(t), actors: trainers, host: host.Options{ActionTimeout: 300 * time.Millisecond}})
			var p1, p2 playtest.Actor = r.mcp("p1"), r.http("p2")
			if first == "http" {
				p1, p2 = r.http("p1"), r.mcp("p2")
			}
			ref := r.http("ref")

			// The opponent is thinking: the action times out, and a retry is the same action.
			start := time.Now()
			got := r.want(p1.Act("a", 0, "use_move", tackle()), "pending")
			if took := time.Since(start); took < 250*time.Millisecond || got.Failed || got.Step != 0 || got.State.Step != 0 || got.RequestID != "a" {
				t.Errorf("after %s: %s", took, got.Raw)
			}
			r.want(p1.Act("a", 0, "use_move", args{"move": "splash_jet"}), "pending")
			if row := r.input("p1", "a"); row.Args["move"].String != "tackle" || row.Status != "pending" {
				t.Errorf("logged %+v", row)
			}
			r.refused(p1.Act("a2", 0, "use_move", tackle()), "action_already_pending")

			// A step without time leaves the prompt of step 0 valid; nobody waits for the referee.
			edit := r.want(ref.Act("e", 0, "override_prop", setHP("mon_4", 70)), "committed")
			if edit.Step != 1 || edit.State.Step != 1 || edit.State.Time != 0 || len(edit.Chronicle) != 1 || edit.Chronicle[0].Type != "overridden" || edit.Can("override_prop") == nil {
				t.Errorf("the edit: %s", edit.Raw)
			}
			done := r.want(p2.Act("b", 0, "use_move", tackle()), "committed")
			if done.Step != 2 || done.State.Step != 2 || done.State.Time != 1 || done.Can("use_move") == nil || len(done.Chronicle) < 4 {
				t.Errorf("the turn: %s", done.Raw)
			}
			for i, ev := range done.Chronicle {
				if ev.Seq != uint64(i+1) || ev.Step == 0 {
					t.Errorf("event %d of p2: %+v", i, ev)
				}
			}

			// The retry gets the original outcome although its basis is stale by now.
			again := r.want(p1.Act("a", 0, "use_move", tackle()), "committed")
			if again.Step != 2 || again.State.Step != 2 {
				t.Errorf("the retry: %s", again.Raw)
			}
			rejected := r.refused(p1.Act("late", 0, "use_move", tackle()), "stale_basis")
			if rejected.Status != "rejected" || rejected.Can("use_move") == nil {
				t.Errorf("the stale action: %s", rejected.Raw)
			}
			r.refused(p1.Act("late", 2, "use_move", tackle()), "stale_basis") // cached, whatever comes with it
			r.refused(p1.Act("early", 9, "use_move", tackle()), "future_basis")
			r.want(ref.Act("e2", 0, "override_prop", setHP("mon_4", 71)), "committed") // revalidate

			// Requests that cannot be logged leave no trace.
			before := len(r.inputs())
			r.refused(p1.Act("", 2, "use_move", tackle()), "malformed_request")
			r.refused(p1.Act("engine:x", 2, "use_move", tackle()), "malformed_request")
			r.refused(p1.Act("p2\x00a", 2, "use_move", tackle()), "malformed_request") // would read as p2's request a
			r.refused(p1.Act("f", 2, "use_move", args{"move": 1.5}), "malformed_request")
			if n := len(r.inputs()); n != before {
				t.Errorf("%d inputs came from nowhere", n-before)
			}
			for _, row := range r.inputs() {
				if row.ActorID == "p1" && row.Kind == store.KindAction && !slices.Contains([]string{"a", "a2", "late", "early"}, row.RequestID) {
					t.Errorf("logged %+v", row)
				}
			}
			r.verify()
		})
	}
}

func TestWaitForTurn(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers, host: host.Options{ActionTimeout: 300 * time.Millisecond}})
	p1, p2, ref := r.mcp("p1"), r.mcp("p2"), r.http("ref")
	wait := func(c *playtest.MCP, since int) reply { return c.Call("wait_for_turn", args{"since_step": since}) }

	if got := r.want(p1.Call("wait_for_turn", nil), "ready"); got.State.Step != 0 || got.Can("use_move") == nil || len(got.Chronicle) != 0 {
		t.Errorf("a look: %s", got.Raw)
	}
	r.want(p1.Act("a", 0, "use_move", tackle()), "pending")
	start := time.Now()
	r.want(wait(p1, 0), "pending")
	if took := time.Since(start); took < 250*time.Millisecond {
		t.Errorf("waited only %s", took)
	}

	// An edit that p1 may not know of does not wake p1.
	r.want(ref.Act("e", 0, "override_prop", setHP("mon_4", 70)), "committed")
	if got := r.want(wait(p1, 0), "pending"); len(got.Chronicle) != 0 {
		t.Errorf("p1 heard of the edit: %s", got.Raw)
	}
	if got := r.want(wait(p2, 0), "ready"); len(got.Chronicle) != 1 || got.Chronicle[0].Type != "overridden" {
		t.Errorf("p2 did not hear of the edit: %s", got.Raw)
	}

	woken := make(chan reply)
	go func() { woken <- wait(p1, 1) }()
	time.Sleep(50 * time.Millisecond)
	r.want(p2.Act("b", 1, "use_move", tackle()), "committed")
	if got := r.want(<-woken, "ready"); got.State.Step != 2 || got.State.Time != 1 || len(got.Chronicle) < 2 || got.Can("use_move") == nil {
		t.Errorf("the turn: %s", got.Raw)
	}
	r.want(wait(p1, 1), "ready") // at once, for who asks late
	r.want(wait(p1, 2), "pending")
}

// Everybody acts at once, and retries at once; no action runs twice.
func TestConcurrentRetries(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers, bots: map[string]string{"p2": "greedy"}})
	p1, ref := r.mcp("p1"), r.http("ref")
	for step := p1.State().Step; step < 6; step = p1.State().Step {
		v := p1.State()
		verb, choice := "use_move", args{}
		if can := playtest.Can(v.Affordances, "use_move"); can != nil {
			choice["move"] = can["move"][0]
		} else {
			verb, choice["monster"] = "switch_monster", playtest.Can(v.Affordances, "switch_monster")["monster"][0]
		}
		id := string(rune('a' + step))
		out := make(chan reply, 4)
		for range 3 {
			go func() { out <- p1.Act(id, v.Step, verb, choice) }()
		}
		go func() { out <- ref.Act(id, v.Step, "override_prop", setHP("mon_3", int(20+step))) }()
		var steps []uint64
		for range 4 {
			if got := <-out; got.Status != "committed" {
				t.Fatalf("got %s", got.Raw)
			} else {
				steps = append(steps, got.Step)
			}
		}
		if slices.Sort(steps); len(slices.Compact(steps)) != 2 { // the edit's and the turn's
			t.Errorf("settled at %v", steps)
		}
		r.input("p1", id)
	}
	r.verify()
}

func TestControls(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers, bots: map[string]string{"p2": "greedy"}})
	ref := r.http("ref")
	force := args{"control_id": "c1", "kind": "force_advance_step", "actor_id": "p1"}
	got := r.want(ref.Post("/v1/controls", force), "committed")
	if got.HTTP != 200 || got.Step != 1 || got.State.Time != 1 || len(got.Chronicle) == 0 {
		t.Errorf("the forced step: %s", got.Raw)
	}
	if again := r.want(ref.Post("/v1/controls", force), "committed"); again.Step != 1 || again.State.Step != 1 {
		t.Errorf("the repeated control: %s", again.Raw)
	}
	if row := r.inputs(); row[len(row)-1].ModelID == "" {
		t.Errorf("the referee's model is not logged: %+v", row[len(row)-1])
	}
	var forced, defaults int
	for _, row := range r.inputs() {
		if row.Verb == "force_advance_step" {
			forced++
			if row.ActorID != "ref" || row.Kind != store.KindControl {
				t.Errorf("logged %+v", row)
			}
		}
		if row.ModelID == "engine:default_action" {
			defaults++
		}
	}
	if forced != 1 || defaults != 1 {
		t.Errorf("%d controls and %d default actions", forced, defaults)
	}
	for _, kind := range []string{"", "connect", "cartridge_upgrade", "stop"} {
		if got := r.refused(ref.Post("/v1/controls", args{"kind": kind}), "unknown_control"); got.HTTP != 400 {
			t.Errorf("%q: %d", kind, got.HTTP)
		}
	}
	r.verify()
}

// A blocked call ends when the client gives up or the server stops, and the
// action stays valid.
func TestBlockedCallsEnd(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	got, err := r.h.Act(ctx, "p1", host.Action{RequestID: "a", Verb: "use_move", Args: obj{"move": abi.Str("tackle")}})
	if err != nil || got.Status != "pending" {
		t.Errorf("%+v %v", got, err)
	}
	p1 := r.http("p1")
	out := make(chan reply)
	go func() { out <- p1.Act("a", 0, "use_move", tackle()) }()
	time.Sleep(50 * time.Millisecond)
	r.h.Close()
	select {
	case got := <-out:
		r.want(got, "pending")
		r.refused(p1.Act("b", 0, "use_move", tackle()), "run_stopped")
		r.want(p1.Act("a", 0, "use_move", tackle()), "pending") // what was logged stays known
		r.refused(r.http("ref").Post("/v1/controls", args{"kind": "advance"}), "run_stopped")
		r.refused(r.mcp("p2").Call("wait_for_turn", nil), "run_stopped")
	case <-time.After(5 * time.Second):
		t.Error("the call still blocks")
	}
}

// quiet is a run whose last step concerns only a. A control waits until a acts.
const quiet = `
def g(world, pending, controls):
    if world.time() >= 1:
        return gate.ended("done")
    return gate.run("x", 1, requests = pending) if pending else gate.wait({"a": ["nod"]})
cartridge(name = "quiet", version = "1", check_gate = g, project_view = lambda ctx, w: lens.view(), verbs = [verb("nod", lambda ctx, w, args: None, roles = ["p"])])`

func TestEndIsKnownToAll(t *testing.T) {
	r := serve(t, setup{cart: inline(t, quiet), actors: []abi.ActorRecord{{ActorID: "a", Role: "p"}, {ActorID: "eve", Role: "spectator"}, {ActorID: "ref", Role: "dm"}}})
	ref := r.http("ref")
	c1 := args{"kind": "advance", "control_id": "c1"}
	r.want(ref.Post("/v1/controls", c1), "pending")
	r.want(ref.Post("/v1/controls", c1), "pending")
	eve, stream := r.mcp("eve"), r.http("eve").Events()
	out := make(chan reply)
	start := time.Now()
	go func() { out <- eve.Call("wait_for_turn", args{"since_step": 0}) }()
	time.Sleep(50 * time.Millisecond)
	r.want(r.http("a").Act("1", 0, "nod", nil), "committed")
	r.want(<-out, "ended")
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("eve learned of the end after %s", took)
	}
	select {
	case got := <-stream: // no wake: the step did not concern eve
		if _, open := <-stream; got != "{}" || open {
			t.Errorf("the stream of eve ends with %q, still open: %t", got, open)
		}
	case <-time.After(5 * time.Second):
		t.Error("the stream of eve did not end")
	}
	r.want(eve.Call("wait_for_turn", nil), "ended")

	// A repeated control tells what became of it, also when its result came later
	// and the run is over.
	if got := r.want(ref.Post("/v1/controls", c1), "committed"); got.Step != 1 {
		t.Errorf("the control: %s", got.Raw)
	}
	n := 0
	for _, row := range r.inputs() {
		if row.Verb == "advance" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the control is in the log %d times", n)
	}
	if got := ref.Post("/v1/controls", args{"kind": "advance", "control_id": "c2"}); got.HTTP != 409 {
		t.Errorf("a new control: %s", got.Raw)
	}
	r.verify()
	r.h.Close()
	r.want(eve.Call("wait_for_turn", nil), "ended")
}

// broken crashes in the gate after the first step.
const broken = `
def g(world, pending, controls):
    if world.time() >= 1:
        fail("a secret crash")
    return gate.run("x", 1, requests = pending) if pending or controls else gate.wait({"a": ["nod"]})
cartridge(name = "broken", version = "1", check_gate = g, project_view = lambda ctx, w: lens.view(), verbs = [verb("nod", lambda ctx, w, args: None, roles = ["p"])])`

// Whoever waits learns at once that the run crashed, whoever's call brought it
// about, and is not told to ask again.
func TestCrashIsKnownToAll(t *testing.T) {
	for name, crash := range map[string]func(r *rig){
		"an action": func(r *rig) { r.http("a").Act("1", 0, "nod", nil) },
		"a control": func(r *rig) {
			r.http("ref").Post("/v1/controls", args{"kind": "advance"})
			r.h.Control(t.Context(), "ref", abi.ControlInput{Kind: "advance"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := serve(t, setup{cart: inline(t, broken), actors: []abi.ActorRecord{{ActorID: "a", Role: "p"}, {ActorID: "eve", Role: "spectator"}, {ActorID: "ref", Role: "dm"}}})
			eve := r.mcp("eve")
			out := make(chan reply)
			start := time.Now()
			go func() { out <- eve.Call("wait_for_turn", args{"since_step": 9}) }()
			time.Sleep(50 * time.Millisecond)
			crash(r)
			got := r.refused(<-out, "run_stopped")
			if took := time.Since(start); took > 5*time.Second || !got.Failed || strings.Contains(got.Raw, "secret") {
				t.Errorf("after %s: %s", took, got.Raw)
			}
			r.refused(eve.Call("wait_for_turn", args{"since_step": 0}), "run_stopped")
			r.refused(eve.Call("wait_for_turn", nil), "run_stopped")
			if _, ok := <-r.http("eve").Events(); ok {
				t.Error("the event stream goes on")
			}
		})
	}
}

// Actors who do not act through the host are refused.
func TestNotRemote(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers, bots: map[string]string{"p2": "greedy", "ref": ""}})
	_, act := r.h.Act(t.Context(), "p2", host.Action{RequestID: "a", Verb: "use_move"})
	_, wait := r.h.Wait(t.Context(), "p2", nil)
	_, control := r.h.Control(t.Context(), "ref", abi.ControlInput{Kind: "advance"})
	for what, err := range map[string]error{"act": act, "wait": wait, "control": control} {
		if known, ok := err.(*host.Error); !ok || known.Code != "unknown_actor" {
			t.Errorf("%s: %v", what, err)
		}
	}
}
