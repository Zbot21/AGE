package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zbot21/AGE/internal/sqlprobe"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

func wantHalt(t *testing.T, err error, text string) {
	t.Helper()
	var h *HaltError
	if !errors.As(err, &h) || !strings.Contains(err.Error(), text) {
		t.Fatalf("got %v, want a halt mentioning %q", err, text)
	}
}

// always runs a step on every call.
func always(kind string, delta uint64) func(abi.WorldReadOnly, []abi.ActionRequest, []abi.ControlInput) (abi.GateDecision, error) {
	return func(abi.WorldReadOnly, []abi.ActionRequest, []abi.ControlInput) (abi.GateDecision, error) {
		return abi.GateDecision{Status: abi.GateRun, StepKind: kind, TimeDelta: delta}, nil
	}
}

// ---- step vs time, scheduled events, hooks ----

func TestDueEventsFireBeforeActions(t *testing.T) {
	var order []string
	m := &mock{gate: awaitAll(1, []string{"go"}, "p1"), verbs: []abi.VerbSpec{{Name: "go"}},
		manifest: abi.CartridgeManifest{InitHook: "init", Hooks: []string{"bell"}, OnStepEnd: []abi.HookSpec{{Name: "end"}}},
		verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
			order = append(order, fmt.Sprint("verb@", in.Time))
			return out(schedule("late", in.Time, "bell")) // residual: fires after the end hooks
		},
		hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			switch name {
			case "init":
				return out(schedule("b", 1, "bell"), schedule("a", 1, "bell"), schedule("later", 2, "bell"))
			case "bell":
				order = append(order, fmt.Sprint(in.ScheduledEvent.EventID, "@", in.Time))
			case "end":
				order = append(order, "end")
			}
			return out()
		}}
	e := start(t, m, trio, Options{})
	if _, err := e.SubmitAndRun(act("p1", "1", "go", 0, nil)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"b@1", "a@1", "verb@1", "end", "late@1"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
}

func TestGateRunCannotOvershoot(t *testing.T) {
	var fired []uint64
	m := &mock{gate: always("turn", 10), manifest: abi.CartridgeManifest{InitHook: "init", Hooks: []string{"bell"}},
		hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			if name == "init" {
				return out(schedule("", 7, "bell"), schedule("", 3, "bell"), schedule("", 11, "bell"))
			}
			fired = append(fired, in.Time)
			if in.Time == 3 {
				return out(schedule("", 5, "bell")) // scheduled on the way, still on time
			}
			return out()
		}}
	e := start(t, m, nil, Options{})
	if _, err := e.Step(); err != nil {
		t.Fatal(err)
	}
	if want := []uint64{3, 5, 7}; !reflect.DeepEqual(fired, want) || e.Last().Time != 10 || e.Last().Step != 1 {
		t.Fatalf("fired at %v, want %v; %+v", fired, want, e.Last())
	}
}

func TestSameStepTriggerCap(t *testing.T) {
	fired := 0
	loop := false
	m := &mock{gate: always("turn", 1), manifest: abi.CartridgeManifest{InitHook: "init", Hooks: []string{"bell", "loop"}},
		hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			switch name {
			case "init":
				var ms []abi.Mutation
				for range 3000 {
					ms = append(ms, schedule("", 1, "bell"))
				}
				return out(append(ms, schedule("", 2, "loop"))...)
			case "bell":
				fired++
			case "loop":
				fired++
				if loop || fired < 1001 { // first a chain of exactly 1,000 follow-ups, then endless
					return out(schedule("", in.Time, "loop"))
				}
				return out(schedule("", in.Time+1, "loop"))
			}
			return out()
		}}
	e := start(t, m, nil, Options{})
	if _, err := e.Step(); err != nil || fired != 3000 {
		t.Fatalf("3,000 queued events: fired %d, %v", fired, err)
	}
	fired = 0
	if _, err := e.Step(); err != nil || fired != 1001 {
		t.Fatalf("1,000 same-step triggers must be allowed: fired %d, %v", fired, err)
	}
	fired, loop = 0, true
	before := e.Last()
	_, err := e.Step()
	wantHalt(t, err, "1000 events")
	if fired != 1001 || e.Last() != before { // the queued event plus 1,000 same-step triggers
		t.Fatalf("fired %d before halting at %+v", fired, e.Last())
	}
	if _, again := e.Step(); !errors.Is(again, err) {
		t.Fatalf("a halted run continued: %v", again)
	}
}

// Residual events scheduled in Phases 3/4 share the same cap.
func TestResidualTriggerCap(t *testing.T) {
	m := &mock{gate: always("turn", 1), manifest: abi.CartridgeManifest{OnStepEnd: []abi.HookSpec{{Name: "loop"}}},
		hook: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) { return out(schedule("", in.Time, "loop")) }}
	_, err := start(t, m, nil, Options{}).Step()
	wantHalt(t, err, "1000 events")
}

func TestReplacementStepKeepsTimers(t *testing.T) {
	kinds := []string{"turn", "replacement", "turn", "turn"}
	expired := uint64(0)
	m := &mock{manifest: abi.CartridgeManifest{InitHook: "init", Hooks: []string{"expire"}, OnStepEnd: []abi.HookSpec{{Name: "tick", StepKinds: []string{"turn"}}}},
		gate: func(w abi.WorldReadOnly, _ []abi.ActionRequest, _ []abi.ControlInput) (abi.GateDecision, error) {
			if w.Step() >= uint64(len(kinds)) {
				return abi.GateDecision{Status: abi.GateEnded, EndReason: "done"}, nil
			}
			k := kinds[w.Step()]
			d := uint64(1)
			if k == "replacement" {
				d = 0
			}
			return abi.GateDecision{Status: abi.GateRun, StepKind: k, TimeDelta: d}, nil
		},
		hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			switch name {
			case "init":
				return out(create("c", "counter", nil, ""), schedule("guard", 2, "expire"))
			case "expire":
				expired = in.World.Step() + 1
			case "tick":
				return out(add("c", "turns", 1))
			}
			return out()
		}}
	e := start(t, m, nil, Options{})
	rep, n, err := e.RunUntilBlocked(0)
	if err != nil || n != 4 || rep.Status != abi.GateEnded || rep.EndReason != "done" {
		t.Fatalf("%+v %d %v", rep, n, err)
	}
	// turn(t=1), replacement(t=1), turn(t=2): the timer runs out in step 3, not 2.
	if expired != 3 || e.Last().Time != 3 || num(peek(e), "c", "turns") != 3 {
		t.Fatalf("expired in step %d at final time %d, %d turn ticks", expired, e.Last().Time, num(peek(e), "c", "turns"))
	}
}

func TestOrderedHooksToGateEnded(t *testing.T) {
	var log []string
	clampHit := func(in abi.ExecInput, d int64) (abi.ExecOutput, error) {
		hp := num(in.World, "mon", "hp")
		log = append(log, fmt.Sprint(hp))
		return out(set("mon", "hp", abi.Int(max(0, hp-d))))
	}
	m := &mock{manifest: abi.CartridgeManifest{InitHook: "init", OnStepEnd: []abi.HookSpec{{Name: "burn"}, {Name: "storm"}, {Name: "faint"}, {Name: "win"}}},
		gate: func(w abi.WorldReadOnly, _ []abi.ActionRequest, _ []abi.ControlInput) (abi.GateDecision, error) {
			if e, _ := w.GetEntity("mon"); e.Props["winner"].String != "" {
				return abi.GateDecision{Status: abi.GateEnded, EndReason: "p1 wins"}, nil
			}
			return abi.GateDecision{Status: abi.GateRun, StepKind: "turn", TimeDelta: 1}, nil
		},
		hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			switch name {
			case "init":
				return out(create("mon", "mon", props{"hp": abi.Int(10)}, ""))
			case "burn":
				return clampHit(in, 6)
			case "storm":
				return clampHit(in, 6)
			case "faint":
				if num(in.World, "mon", "hp") == 0 {
					return out(abi.Mutation{Op: "add_tag", EntityID: "mon", Tag: "fainted"})
				}
			case "win":
				if len(in.World.EntitiesByTag("fainted")) == 1 {
					return out(set("mon", "winner", abi.Str("p1")))
				}
			}
			return out()
		},
		validate: func(w abi.WorldReadOnly, _ abi.DirtySet) (bool, string, error) {
			return num(w, "mon", "hp") >= 0, "negative hp", nil
		}}
	e := start(t, m, nil, Options{})
	rep, n, err := e.RunUntilBlocked(0)
	if err != nil || n != 1 || rep.Status != abi.GateEnded || rep.EndReason != "p1 wins" {
		t.Fatalf("%+v %d %v", rep, n, err)
	}
	if !reflect.DeepEqual(log, []string{"10", "4"}) || num(peek(e), "mon", "hp") != 0 {
		t.Fatalf("hp seen %v, final %d", log, num(peek(e), "mon", "hp"))
	}
}

func TestGateJump(t *testing.T) {
	jump := func(abi.WorldReadOnly, []abi.ActionRequest, []abi.ControlInput) (abi.GateDecision, error) {
		return abi.GateDecision{Status: abi.GateJump}, nil
	}
	var cause []string
	m := &mock{gate: jump, manifest: abi.CartridgeManifest{InitHook: "init", Hooks: []string{"collapse", "ruin"}},
		hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			ctx := in.World.(abi.IDAllocator)
			switch name {
			case "init":
				return out(schedule("c", 5, "collapse"))
			case "collapse":
				id := ctx.NextEventID()
				s := schedule("r", in.Time+200, "ruin")
				s.Scheduled.CausedBy = []string{id}
				return abi.ExecOutput{Mutations: []abi.Mutation{s}, Events: []abi.Event{{EventID: id, Type: "collapse", Visibility: []string{"public"}}}}, nil
			}
			cause = in.ScheduledEvent.CausedBy
			return abi.ExecOutput{Events: []abi.Event{{Type: "ruin", Visibility: []string{"public"}}}}, nil
		}}
	e := start(t, m, trio, Options{})
	for _, want := range []uint64{5, 205} {
		if _, err := e.Step(); err != nil || e.Last().Time != want || e.Last().StepKind != "scheduled" {
			t.Fatalf("jumped to %+v, want time %d: %v", e.Last(), want, err)
		}
	}
	evs, err := e.Chronicle("p1", 0, 0)
	if err != nil || len(evs) != 2 || !reflect.DeepEqual(cause, []string{evs[0].EventID}) || !reflect.DeepEqual(evs[1].CausedBy, cause) || evs[1].Time != 205 {
		t.Fatalf("causes %q did not carry across time: %+v %v", cause, evs, err)
	}
	_, err = e.Step()
	wantHalt(t, err, "empty scheduled event queue")
}

// ---- rollback and seeds ----

func TestPerActionRollbackAndSeeds(t *testing.T) {
	seeds := map[string]uint64{}
	verb := func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
		seeds[in.ActorID] = in.Seed
		ctx := in.World.(abi.IDAllocator)
		id := ctx.AllocID("x")
		if name == "bad" {
			return abi.ExecOutput{Mutations: []abi.Mutation{create(id, "thing", nil, "t"), add("pot", "n", -999), schedule("", in.Time, "bell")},
				Events: []abi.Event{{Type: "never", Visibility: []string{"public"}}}}, nil
		}
		return out(create(id, "thing", nil, "t"), set("pot", "by", abi.Str(in.ActorID)), set("pot", "roll", abi.Int(int64(in.Seed>>1))), add("pot", "n", 1))
	}
	m := func() *mock {
		return &mock{gate: awaitAll(2, []string{"good", "bad", "crash"}, "p1", "p2"), verbs: []abi.VerbSpec{{Name: "good"}, {Name: "bad"}}, verb: verb,
			manifest: abi.CartridgeManifest{InitHook: "init", Hooks: []string{"bell"}},
			hook: func(name string, _ abi.ExecInput) (abi.ExecOutput, error) {
				if name == "bell" {
					t.Error("an event from a rolled-back action fired")
				}
				return out(create("pot", "pot", props{"n": abi.Int(0)}, ""))
			},
			validate: func(w abi.WorldReadOnly, d abi.DirtySet) (bool, string, error) {
				for _, id := range d.EntityIDs {
					if num(w, id, "n") < 0 {
						return false, "secret: pot is negative", nil
					}
				}
				return true, "", nil
			}}
	}
	// Run p2's good action after p1's bad one, and again after p1 fizzles.
	e := start(t, m(), trio, Options{})
	res, err := e.SubmitAndRun(act("p1", "r1", "bad", 0, nil), act("p2", "r2", "good", 0, nil))
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Status != "dropped" || res[0].Code != "invariant_violation" || strings.Contains(res[0].Message, "secret") || res[1].Status != "committed" {
		t.Fatalf("results %+v", res)
	}
	withBad, p2seed := peek(e), seeds["p2"]
	if things := withBad.EntitiesByTag("t"); len(things) != 1 || things[0].ID != "x_1" || num(withBad, "pot", "n") != 1 {
		t.Fatalf("rolled-back action left traces: %+v", things)
	}

	clean := m()
	clean.canUse = func(actor, _ string, w abi.WorldReadOnly) (bool, error) {
		return actor != "p1" || w.StepKind() != "turn", nil
	}
	e2 := start(t, clean, trio, Options{})
	res, err = e2.SubmitAndRun(act("p1", "other-id", "good", 0, nil), act("p2", "ground-lucky-id", "good", 0, nil))
	if err != nil || res[0].Status != "fizzled" || res[1].Status != "committed" {
		t.Fatalf("%+v %v", res, err)
	}
	a, _ := withBad.GetEntity("pot")
	b, _ := peek(e2).GetEntity("pot")
	if !reflect.DeepEqual(a, b) || seeds["p2"] != p2seed {
		t.Fatalf("action 2 depends on action 1 or on request_id:\n%+v\n%+v", a, b)
	}

	evs, _ := e.Chronicle("p1", 0, 0)
	if len(evs) != 1 || evs[0].Type != "invariant_violation" {
		t.Fatalf("p1 sees %+v", evs)
	}
	if evs, _ := e.Chronicle("p2", 0, 0); len(evs) != 0 {
		t.Fatalf("p2 sees p1's failure: %+v", evs)
	}
	if evs, _ := e.Chronicle("dm", 0, 0); len(evs) != 1 {
		t.Fatalf("dm sees %+v", evs)
	}
}

func TestHookInvariantFailureHalts(t *testing.T) {
	db, path := createDB(t, store.SQLiteOptions{})
	m := &mock{gate: awaitAll(1, []string{"go"}, "p1"), verbs: []abi.VerbSpec{{Name: "go"}},
		manifest: abi.CartridgeManifest{InitHook: "init", OnStepEnd: []abi.HookSpec{{Name: "break"}}},
		hook: func(name string, _ abi.ExecInput) (abi.ExecOutput, error) {
			if name == "init" {
				return out(create("pot", "pot", props{"n": abi.Int(0)}, ""))
			}
			return out(add("pot", "n", -1))
		},
		validate: func(w abi.WorldReadOnly, _ abi.DirtySet) (bool, string, error) {
			return num(w, "pot", "n") >= 0, "pot is negative", nil
		}}
	e, err := New(db, Cartridge{Runtime: m}, trio, Options{})
	if err != nil {
		t.Fatal(err)
	}
	before := e.Last()
	_, err = e.SubmitAndRun(act("p1", "1", "go", 0, nil))
	wantHalt(t, err, "pot is negative")
	if e.Last() != before || num(peek(e), "pot", "n") != 0 {
		t.Fatal("a halted step changed the world")
	}
	// The save file holds the last good step, the diagnostic, and the input as pending.
	re, err := Resume(openDB(t, path, store.SQLiteOptions{}), func([]byte) (Cartridge, error) { return Cartridge{Runtime: m}, nil }, nil, Options{})
	if err != nil || re.Last() != before || len(re.pending) != 1 {
		t.Fatalf("after halt: %v, %d pending", err, len(re.pending))
	}
	audit, _ := db.Audit(1, 1)
	if len(audit) != 1 || audit[0].Kind != "fatal" || !strings.Contains(audit[0].Detail, "pot is negative") {
		t.Fatalf("audit %+v", audit)
	}
}

func TestCrashPolicy(t *testing.T) {
	boom := func() (abi.ExecOutput, error) { panic("secret path /home/x") }
	m := &mock{gate: awaitAll(1, []string{"go"}, "p1"), verbs: []abi.VerbSpec{{Name: "go"}},
		verb: func(string, abi.ExecInput) (abi.ExecOutput, error) { return boom() }}
	mem := store.NewMem(store.Meta{})
	e, err := New(mem, Cartridge{Runtime: m}, trio, Options{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.SubmitAndRun(act("p1", "1", "go", 0, nil))
	if err != nil || res[0].Status != "dropped" || res[0].Code != "script_error" || strings.Contains(fmt.Sprint(res), "secret") {
		t.Fatalf("%+v %v", res, err)
	}
	evs, _ := e.Chronicle("p1", 0, 0)
	audit, _ := mem.Audit(1, 1)
	if strings.Contains(fmt.Sprint(evs), "secret") || !strings.Contains(fmt.Sprint(audit), "secret path") {
		t.Fatalf("raw error belongs in the audit log only: %+v %+v", evs, audit)
	}

	hook := &mock{gate: always("turn", 1), manifest: abi.CartridgeManifest{OnStepEnd: []abi.HookSpec{{Name: "h"}}},
		hook: func(string, abi.ExecInput) (abi.ExecOutput, error) { return boom() }}
	_, err = start(t, hook, nil, Options{}).Step()
	wantHalt(t, err, `hook "h" failed`)

	n := 0
	gate := &mock{gate: func(abi.WorldReadOnly, []abi.ActionRequest, []abi.ControlInput) (abi.GateDecision, error) {
		if n++; n > 1 {
			panic("gate")
		}
		return abi.GateDecision{Status: abi.GateRun}, nil
	}}
	_, err = start(t, gate, nil, Options{}).Step()
	wantHalt(t, err, "CheckGate failed")
}

// ---- admission ----

func TestAdmission(t *testing.T) {
	lo, hi := int64(1), int64(9)
	m := &mock{gate: func(w abi.WorldReadOnly, p []abi.ActionRequest, _ []abi.ControlInput) (abi.GateDecision, error) {
		return abi.GateDecision{Status: abi.GateWait, AwaitedActors: []abi.AwaitedActor{{ActorID: "p1", AllowedVerbs: []string{"go", "blocked", "ghost"}}}}, nil
	},
		verbs: []abi.VerbSpec{{Name: "blocked"}, {Name: "hidden"}, {Name: "go", Params: []abi.ParamSpec{
			{Name: "n", Type: "int", Required: true, Min: &lo, Max: &hi}, {Name: "e", Type: "enum", Enum: []string{"a"}},
			{Name: "d", Type: "dynamic_enum", ResolverName: "res"}, {Name: "b", Type: "bool"}}}},
		canUse: func(_, verb string, _ abi.WorldReadOnly) (bool, error) { return verb != "blocked", nil },
		enum:   func(_, _ string, _ abi.StateSnapshot) ([]string, error) { return []string{"m1"}, nil }}
	e := start(t, m, trio, Options{})
	ok := props{"n": abi.Int(5), "e": abi.Str("a"), "d": abi.Str("m1"), "b": abi.Bool(true)}
	with := func(k string, v abi.Value) props { p := abi.CloneMap(ok); p[k] = v; return p }
	wrongRole := act("p1", "x", "go", 0, ok)
	wrongRole.Role = "dm"
	for i, c := range []struct {
		req  abi.ActionRequest
		code string
	}{
		{act("nobody", "x", "go", 0, ok), "unknown_actor"},
		{wrongRole, "unknown_actor"},
		{act("p2", "x", "go", 0, ok), "not_awaited"},
		{act("p1", "x", "hidden", 0, nil), "verb_not_allowed"},
		{act("p1", "x", "ghost", 0, nil), "unknown_verb"},
		{act("p1", "x", "blocked", 0, nil), "cannot_use"},
		{act("p1", "x", "go", 1, ok), "future_basis"},
		{act("p1", "x", "go", 0, nil), "bad_args"},
		{act("p1", "x", "go", 0, with("n", abi.Int(10))), "bad_args"},
		{act("p1", "x", "go", 0, with("n", abi.Str("5"))), "bad_args"},
		{act("p1", "x", "go", 0, with("e", abi.Str("z"))), "bad_args"},
		{act("p1", "x", "go", 0, with("d", abi.Str("m2"))), "bad_args"},
		{act("p1", "x", "go", 0, with("q", abi.Int(1))), "bad_args"},
		{act("p1", "x", "go", 0, ok), ""},
		{act("p1", "x", "go", 0, ok), "action_already_pending"},
	} {
		c.req.RequestID = fmt.Sprint(i)
		res, err := e.Submit(c.req)
		if err != nil || res[0].Code != c.code {
			t.Errorf("case %d: got %+v %v, want %q", i, res, err, c.code)
		}
	}
	if _, err := e.Submit(act("p1", "", "go", 0, ok)); !errors.Is(err, ErrMalformed) {
		t.Errorf("missing request_id: %v", err)
	}
	if _, err := e.Submit(act("p1", RequestRef("p2", "f"), "go", 0, ok)); !errors.Is(err, ErrMalformed) {
		t.Errorf("a request_id that reads as another actor's: %v", err)
	}
	if _, err := e.Control(abi.ControlInput{Kind: "advance", ControlID: "a\x00b"}); !errors.Is(err, ErrMalformed) {
		t.Errorf("a control_id with NUL: %v", err)
	}
	if _, err := e.Submit(act("p1", "f", "go", 0, props{"n": abi.Str("\xff")})); !errors.Is(err, ErrMalformed) {
		t.Errorf("bad text: %v", err)
	}
}

func TestIdempotencyBeforeStaleness(t *testing.T) {
	calls := 0
	m := &mock{gate: awaitAll(1, []string{"go"}, "p1"), verbs: []abi.VerbSpec{{Name: "go"}},
		verb: func(string, abi.ExecInput) (abi.ExecOutput, error) { calls++; return out() }}
	db, path := createDB(t, store.SQLiteOptions{Driver: sqlprobe.Driver})
	load := func([]byte) (Cartridge, error) { return Cartridge{Runtime: m}, nil }
	e, err := New(db, Cartridge{Runtime: m}, trio, Options{RequestCache: 4})
	if err != nil {
		t.Fatal(err)
	}
	first, err := e.SubmitAndRun(act("p1", "r0", "go", 0, nil))
	if err != nil {
		t.Fatal(err)
	}
	for i := uint64(1); i <= 20; i++ {
		reads := sqlprobe.Reads.Load()
		if res, err := e.SubmitAndRun(act("p1", fmt.Sprint("r", i), "go", i, nil)); err != nil || res[0].Status != "committed" {
			t.Fatalf("%+v %v", res, err)
		}
		if sqlprobe.Reads.Load() != reads {
			t.Fatal("a fresh request_id read SQLite")
		}
	}
	if len(e.cache) > 4 || len(e.cacheKeys) > 4 {
		t.Fatalf("request cache grew to %d", len(e.cache))
	}
	retry := func(e *Engine) {
		t.Helper()
		res, err := e.SubmitAndRun(act("p1", "r0", "go", 0, nil)) // basis 0 is long stale, and evicted from RAM
		if err != nil || res[0] != first[0] || calls != 21 {
			t.Fatalf("retry got %+v %v after %d calls, want %+v", res, err, calls, first[0])
		}
	}
	retry(e)
	for i := range 20 { // lookups alone must not grow the cache either
		if _, err := e.Await(context.Background(), "p1", fmt.Sprint("r", i)); err != nil || len(e.cache) > 4 {
			t.Fatalf("cache holds %d results, %v", len(e.cache), err)
		}
	}
	if e, err = Resume(openDB(t, path, store.SQLiteOptions{}), load, nil, Options{}); err != nil {
		t.Fatal(err)
	}
	retry(e)
}

func TestReplacePending(t *testing.T) {
	m := &mock{gate: awaitAll(2, []string{"go"}, "p1", "p2"), verbs: []abi.VerbSpec{{Name: "go"}}, manifest: abi.CartridgeManifest{ReplacePending: true}}
	mem := store.NewMem(store.Meta{})
	e, err := New(mem, Cartridge{Runtime: m}, trio, Options{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.SubmitAndRun(act("p1", "a", "go", 0, nil), act("p1", "b", "go", 0, nil), act("p2", "a", "go", 0, nil))
	if err != nil || res[0].Code != "replaced" || res[1].Status != "committed" || res[2].Status != "committed" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := Verify(mem, func([]byte) (Cartridge, error) { return Cartridge{Runtime: m}, nil }, VerifyOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestArbitration(t *testing.T) {
	var ran []string
	m := &mock{gate: awaitAll(2, []string{"go"}, "p1", "p2"), verbs: []abi.VerbSpec{{Name: "go"}},
		verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) { ran = append(ran, in.ActorID); return out() },
		arbitrate: func(in abi.ArbitrateInput) (abi.ArbitrateOutput, error) {
			if in.Step == 0 {
				return abi.ArbitrateOutput{OrderedRequests: []abi.ActionRequest{in.Requests[1], in.Requests[0]}}, nil
			}
			return abi.ArbitrateOutput{OrderedRequests: in.Requests[1:], Cancelled: []string{in.Requests[0].RequestID},
				Events: []abi.Event{{Type: "clash", Visibility: []string{"public"}}}}, nil
		}}
	e := start(t, m, trio, Options{})
	if _, err := e.SubmitAndRun(act("p1", "1", "go", 0, nil), act("p2", "2", "go", 0, nil)); err != nil {
		t.Fatal(err)
	}
	res, err := e.SubmitAndRun(act("p1", "3", "go", 1, nil), act("p2", "4", "go", 1, nil))
	if err != nil || res[0].Code != "cancelled" || !reflect.DeepEqual(ran, []string{"p2", "p1", "p2"}) {
		t.Fatalf("%+v %v %v", res, ran, err)
	}
}

// ---- chronicle ----

func TestChronicleScoping(t *testing.T) {
	m := &mock{gate: always("turn", 1), manifest: abi.CartridgeManifest{OnStepEnd: []abi.HookSpec{{Name: "h"}}},
		hook: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
			ctx := in.World.(abi.IDAllocator)
			id, id2 := ctx.NextEventID(), ctx.NextEventID()
			return abi.ExecOutput{Events: []abi.Event{
				{EventID: id, Type: "plot", Visibility: []string{"actor:p1", "role:dm"}},
				{EventID: id2, Type: "spark", Visibility: []string{"public"}},
				{Type: "bang", Visibility: []string{"public"}, Salience: 85, CausedBy: []string{id, id2}},
				{Type: "note"}}}, nil // no visibility: DM only
		}}
	mem := store.Backend(store.NewMem(store.Meta{}))
	db, _ := createDB(t, store.SQLiteOptions{})
	for _, b := range []store.Backend{mem, db} {
		e, err := New(b, Cartridge{Runtime: m}, trio, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.RunUntilBlocked(5); err != nil {
			t.Fatal(err)
		}
		for actor, perStep := range map[string]int{"p1": 3, "p2": 2, "dm": 4} {
			evs, err := e.Chronicle(actor, 0, 0)
			if err != nil || len(evs) != 5*perStep {
				t.Fatalf("%s: %d events, %v", actor, len(evs), err)
			}
			for i, ev := range evs {
				if ev.Seq != uint64(i+1) {
					t.Errorf("%s: event %d has seq %d", actor, i, ev.Seq)
				}
				want := 2
				if actor == "p2" { // the plot is hidden, the spark is not
					want = 1
				}
				if ev.Type == "bang" && (len(ev.CausedBy) != want || ev.Salience != 85) {
					t.Errorf("%s: %+v", actor, ev)
				}
			}
			page, err := e.Chronicle(actor, 2, 2)
			if err != nil || !reflect.DeepEqual(page, evs[2:4]) {
				t.Fatalf("%s: page %+v, %v", actor, page, err)
			}
		}
	}
}

func TestForeignEventIDRejected(t *testing.T) {
	m := &mock{gate: awaitAll(1, []string{"go"}, "p1"), verbs: []abi.VerbSpec{{Name: "go"}},
		verb: func(string, abi.ExecInput) (abi.ExecOutput, error) {
			return abi.ExecOutput{Events: []abi.Event{{EventID: "ev_1", Type: "x"}}}, nil
		}}
	res, err := start(t, m, trio, Options{}).SubmitAndRun(act("p1", "1", "go", 0, nil))
	if err != nil || res[0].Code != "script_error" {
		t.Fatalf("%+v %v", res, err)
	}
}

// ---- hot path isolation ----

func TestHotPathIsolation(t *testing.T) {
	for _, mode := range []string{abi.ExecSequential, abi.ExecSimultaneous} {
		t.Run(mode, func(t *testing.T) { hotPathIsolation(t, mode) })
	}
}

func hotPathIsolation(t *testing.T, mode string) {
	db, _ := createDB(t, store.SQLiteOptions{Driver: sqlprobe.Driver})
	phase := 0
	sqlIn := map[int]int64{}
	last := int64(0)
	account := func(next int) {
		now := sqlprobe.Total()
		sqlIn[phase] += now - last
		phase, last = next, now
	}
	m := &mock{gate: awaitAll(3, []string{"go"}, "dm", "p1", "p2"), verbs: []abi.VerbSpec{{Name: "go"}},
		manifest: abi.CartridgeManifest{ExecMode: mode, InitHook: "init", Hooks: []string{"bell"}, OnStepEnd: []abi.HookSpec{{Name: "end"}}},
		verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
			in.World.EntitiesByKind("pot")
			return abi.ExecOutput{Mutations: []abi.Mutation{add("pot", "n", 1), create(in.World.(abi.IDAllocator).AllocID("t"), "t", nil, "t"), schedule("", in.Time+1, "bell")},
				Events: []abi.Event{{Type: "went", Visibility: []string{"public"}}}}, nil
		},
		hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			if name == "init" {
				return out(create("pot", "pot", nil, ""))
			}
			in.World.EntitiesByTag("t")
			return out(add("pot", "h", 1))
		},
		project: func(_, _ string, w abi.WorldReadOnly) (abi.StateSnapshot, error) {
			e, _ := w.GetEntity("pot")
			return abi.StateSnapshot{Entities: []abi.Entity{*e}}, nil
		}}
	e, err := New(db, Cartridge{Runtime: m}, trio, Options{OnPhase: account})
	if err != nil {
		t.Fatal(err)
	}
	for i := range uint64(5) {
		account(0)
		clear(sqlIn)
		begins, commits, reads := sqlprobe.Begins.Load(), sqlprobe.Commits.Load(), sqlprobe.Reads.Load()
		id := fmt.Sprint("r", i)
		res, err := e.SubmitAndRun(act("dm", id, "go", i, nil), act("p1", id, "go", i, nil), act("p2", id, "go", i, nil))
		account(0)
		if err != nil || res[2].Status != "committed" {
			t.Fatalf("%+v %v", res, err)
		}
		for p := 1; p <= 6; p++ {
			if (sqlIn[p] > 0) != (p == 5) {
				t.Errorf("step %d: %d SQL operations in phase %d", i+1, sqlIn[p], p)
			}
		}
		if b, c, r := sqlprobe.Begins.Load()-begins, sqlprobe.Commits.Load()-commits, sqlprobe.Reads.Load()-reads; b != 1 || c != 1 || r != 0 {
			t.Errorf("step %d: %d transactions begun, %d committed, %d reads", i+1, b, c, r)
		}
		before := sqlprobe.Total()
		for _, a := range []string{"dm", "p1", "p2"} {
			if v, err := e.View(a); err != nil || v.Step != i+1 || num(peek(e), "pot", "n") != int64(3*(i+1)) || len(v.Affordances) != 1 {
				t.Fatalf("view %+v %v", v, err)
			}
		}
		if sqlprobe.Total() != before {
			t.Error("a view read touched SQLite")
		}
	}
}

// FlushEvery groups transactions, but never lets an observed step be lost.
func TestFlushEvery(t *testing.T) {
	db, path := createDB(t, store.SQLiteOptions{Driver: sqlprobe.Driver})
	m := &mock{gate: always("turn", 1), manifest: abi.CartridgeManifest{OnStepEnd: []abi.HookSpec{{Name: "bang"}}},
		hook: func(string, abi.ExecInput) (abi.ExecOutput, error) {
			return abi.ExecOutput{Events: []abi.Event{{Type: "bang", Visibility: []string{"public"}}}}, nil
		}}
	e, err := New(db, Cartridge{Runtime: m}, trio, Options{FlushEvery: 10})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Flush(); err != nil {
		t.Fatal(err)
	}
	before := sqlprobe.Commits.Load()
	if _, _, err := e.RunUntilBlocked(100); err != nil {
		t.Fatal(err)
	}
	if n := sqlprobe.Commits.Load() - before; n != 10 {
		t.Fatalf("100 steps took %d transactions, want 10", n)
	}
	saved := func() uint64 {
		row, err := openDB(t, path, store.SQLiteOptions{}).LastStep()
		if err != nil {
			t.Fatal(err)
		}
		return row.Step
	}
	e.RunUntilBlocked(3)
	if saved() != 100 {
		t.Fatalf("saved %d", saved())
	}
	if v, err := e.View("p1"); err != nil || v.Step != 103 || saved() != 103 {
		t.Fatalf("view at step %d but only %d is saved (%v)", v.Step, saved(), err)
	}
	ch, cancel := e.Subscribe("p1", true)
	defer cancel()
	e.Step()
	if w := <-ch; w.Step != 104 || saved() != 104 {
		t.Fatalf("woken for step %d but only %d is saved", w.Step, saved())
	}
}

// ---- concurrency ----

func TestConcurrentActors(t *testing.T) {
	db, _ := createDB(t, store.SQLiteOptions{})
	m := &mock{gate: awaitAll(2, []string{"go"}, "p1", "p2"), verbs: []abi.VerbSpec{{Name: "go"}},
		manifest: abi.CartridgeManifest{InitHook: "init"},
		hook:     func(string, abi.ExecInput) (abi.ExecOutput, error) { return out(create("pot", "pot", nil, "")) },
		verb:     func(string, abi.ExecInput) (abi.ExecOutput, error) { return out(add("pot", "n", 1)) },
		project: func(_, _ string, w abi.WorldReadOnly) (abi.StateSnapshot, error) {
			e, _ := w.GetEntity("pot")
			return abi.StateSnapshot{Entities: []abi.Entity{*e}}, nil
		}}
	e, err := New(db, Cartridge{Runtime: m}, trio, Options{})
	if err != nil {
		t.Fatal(err)
	}
	const rounds = 50
	var wg sync.WaitGroup
	for _, a := range []string{"p1", "p2"} {
		wg.Go(func() {
			ch, cancel := e.Subscribe(a, false)
			defer cancel()
			for i := range uint64(rounds) {
				id := fmt.Sprint("r", i)
				if _, err := e.SubmitAndRun(act(a, id, "go", i, nil)); err != nil {
					t.Error(err)
					return
				}
				res, err := e.Await(context.Background(), a, id)
				if err != nil || res.Status != "committed" || res.Step != i+1 {
					t.Errorf("%s round %d: %+v %v", a, i, res, err)
					return
				}
				<-ch
				if v, err := e.View(a); err != nil || v.Entities[0].Props["n"].Int64 < int64(2*(i+1)) {
					t.Errorf("%s round %d: stale view %+v %v", a, i, v, err)
				}
			}
		})
	}
	wg.Wait()
	if e.Last().Step != rounds {
		t.Fatalf("ended at step %d", e.Last().Step)
	}
}

func TestAwaitTimeoutAndClose(t *testing.T) {
	m := &mock{gate: awaitAll(2, []string{"go"}, "p1", "p2"), verbs: []abi.VerbSpec{{Name: "go"}}}
	e := start(t, m, trio, Options{})
	e.Submit(act("p1", "a", "go", 0, nil))
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if res, err := e.Await(ctx, "p1", "a"); err != nil || res.Status != "pending" || len(e.waiters) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := e.Await(ctx, "p1", "zzz"); err == nil {
		t.Fatal("unknown request awaited")
	}
	done := make(chan error)
	go func() { _, err := e.Await(context.Background(), "p1", "a"); done <- err }()
	for {
		e.mu.Lock()
		n := len(e.waiters)
		e.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	e.Close()
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v", err)
	}
}

// Queries hand scripts the same order on every run and every engine.
func TestDeterministicAcrossRuns(t *testing.T) {
	var first store.StepRow
	for i := range 5 {
		mem := store.NewMem(store.Meta{WorldSeed: 42})
		var lines bytes.Buffer
		e, err := New(mem, duel(t, duelBundle), trio, Options{JSONL: &lines})
		if err != nil {
			t.Fatal(err)
		}
		playDuel(t, e, rand.New(rand.NewPCG(8, 8)), 80)
		if i == 0 {
			first = e.Last()
		} else if e.Last() != first {
			t.Fatalf("run %d ended at %+v, run 0 at %+v", i, e.Last(), first)
		}
		if n := bytes.Count(lines.Bytes(), []byte("\n")); uint64(n) != e.Last().Step+1 {
			t.Fatalf("jsonl has %d lines for step %d", n, e.Last().Step)
		}
	}
}

func TestActorsSpawnRetireAndQuery(t *testing.T) {
	m := &mock{gate: func(w abi.WorldReadOnly, p []abi.ActionRequest, _ []abi.ControlInput) (abi.GateDecision, error) {
		d := abi.GateDecision{Status: abi.GateWait, StepKind: "turn", TimeDelta: 1}
		for _, a := range w.Actors() {
			if a.Active {
				d.AwaitedActors = append(d.AwaitedActors, abi.AwaitedActor{ActorID: a.ActorID, AllowedVerbs: []string{"found", "quit", "look"}})
			}
		}
		if len(p) > 0 {
			d.Status, d.RunRequestIDs = abi.GateRun, ids(p)
		}
		return d, nil
	},
		verbs: []abi.VerbSpec{{Name: "found"}, {Name: "quit"}, {Name: "look", Params: []abi.ParamSpec{{Name: "at", Type: "dynamic_enum", ResolverName: "neighbours"}}}},
		enum: func(_, _ string, v abi.StateSnapshot) ([]string, error) {
			var out []string
			for _, r := range v.Relations {
				out = append(out, r.ToID)
			}
			return out, nil
		},
		canUse: func(_, verb string, w abi.WorldReadOnly) (bool, error) {
			if verb == "found" && w.Time() > 5 {
				return false, errors.New("secret failure")
			}
			return true, nil
		},
		manifest: abi.CartridgeManifest{InitHook: "init", EntityKinds: []string{"city"}},
		hook: func(string, abi.ExecInput) (abi.ExecOutput, error) {
			link := func(a, b string) abi.Mutation {
				return abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: a, RelType: "road", ToID: b}}
			}
			return out(create("a", "city", nil, ""), create("b", "city", nil, ""), create("c", "city", nil, ""), link("a", "c"), link("a", "b"), link("c", "b"))
		},
		verb: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			switch name {
			case "found":
				return out(abi.Mutation{Op: "spawn_actor", Actor: &abi.ActorRecord{ActorID: "heir", Role: "player"}})
			case "quit":
				return out(abi.Mutation{Op: "retire_actor", Actor: &abi.ActorRecord{ActorID: in.ActorID}}, create("x", "volcano", nil, ""))
			}
			return out(abi.Mutation{Op: "retire_actor", Actor: &abi.ActorRecord{ActorID: in.ActorID}})
		},
		project: func(_, _ string, w abi.WorldReadOnly) (abi.StateSnapshot, error) {
			if n := len(w.InEdges("b", "road")); n != 2 {
				return abi.StateSnapshot{}, fmt.Errorf("b has %d roads in", n)
			}
			return abi.StateSnapshot{Relations: w.OutEdges("a", "road")}, nil
		}}
	e := start(t, m, trio[1:2], Options{})
	do := func(q abi.ActionRequest) Result {
		t.Helper()
		res, err := e.SubmitAndRun(q)
		if err != nil {
			t.Fatal(err)
		}
		return res[0]
	}
	v, err := e.View("p1")
	if err != nil || len(v.Affordances) != 3 || !reflect.DeepEqual(v.Affordances[2].DynamicEnums, map[string][]string{"at": {"b", "c"}}) {
		t.Fatalf("%+v %v", v.Affordances, err)
	}
	if r := do(act("p1", "1", "found", 0, nil)); r.Status != "committed" {
		t.Fatal(r)
	}
	if r := do(act("p1", "2", "quit", 1, nil)); r.Code != "script_error" { // volcano is not a declared kind
		t.Fatal(r)
	}
	if r := do(act("p1", "3", "look", 2, props{"at": abi.Str("c")})); r.Status != "committed" {
		t.Fatal(r)
	}
	if r := do(act("p1", "4", "look", 3, nil)); r.Code != "unknown_actor" {
		t.Fatalf("a retired actor acted: %+v", r)
	}
	if r := do(act("heir", "1", "look", 0, nil)); r.Code != "stale_basis" { // awaited since step 1
		t.Fatal(r)
	}
	for i := uint64(3); i < 6; i++ {
		e.row.Time++ // age the world without a cartridge that can
	}
	if r := do(act("heir", "2", "found", 3, nil)); r.Code != "script_error" || strings.Contains(r.Message, "secret") {
		t.Fatal(r)
	}
}

func TestUnnamedStepKind(t *testing.T) {
	db, path := createDB(t, store.SQLiteOptions{})
	m := &mock{gate: always("", 1)}
	e, err := New(db, Cartridge{Runtime: m}, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, n, err := e.RunUntilBlocked(3); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	load := func([]byte) (Cartridge, error) { return Cartridge{Runtime: m}, nil }
	if e, err = Resume(openDB(t, path, store.SQLiteOptions{}), load, nil, Options{}); err != nil {
		t.Fatal(err)
	}
	if rep, err := e.Step(); err != nil || rep.Row.Step != 4 {
		t.Fatalf("%+v %v", rep, err)
	}
}

func TestAwaitReplacedAction(t *testing.T) {
	m := &mock{gate: awaitAll(2, []string{"go"}, "p1", "p2"), verbs: []abi.VerbSpec{{Name: "go"}}, manifest: abi.CartridgeManifest{ReplacePending: true}}
	e := start(t, m, trio, Options{})
	e.Submit(act("p1", "a", "go", 0, nil))
	ch := make(chan Result, 1)
	e.mu.Lock()
	e.waiters[reqKey{"p1", "a"}] = []chan Result{ch} // what Await registers
	e.mu.Unlock()
	e.Submit(act("p1", "b", "go", 0, nil))
	select {
	case r := <-ch:
		if r.Code != "replaced" {
			t.Fatalf("%+v", r)
		}
	default:
		t.Fatal("the caller of a replaced action was not woken")
	}
}

func TestSubmitAndRunIsBounded(t *testing.T) {
	m := &mock{verbs: []abi.VerbSpec{{Name: "go"}}, gate: func(abi.WorldReadOnly, []abi.ActionRequest, []abi.ControlInput) (abi.GateDecision, error) {
		return abi.GateDecision{Status: abi.GateRun, TimeDelta: 1, AwaitedActors: []abi.AwaitedActor{{ActorID: "p1", AllowedVerbs: []string{"go"}}}}, nil
	}}
	e := start(t, m, trio, Options{})
	res, err := e.SubmitAndRun(act("p1", "a", "go", 0, nil))
	if err != nil || res[0].Status != "pending" || e.Last().Step != maxStepsPerSubmit {
		t.Fatalf("%+v %v at step %d", res, err, e.Last().Step)
	}
}

// ---- Tab 2, Section 6: Milestone 1 refinements ----

func TestExecMode(t *testing.T) {
	mode := ""
	base := awaitAll(2, []string{"go"}, "p1", "p2")
	var saw []int64
	m := &mock{verbs: []abi.VerbSpec{{Name: "go"}}, manifest: abi.CartridgeManifest{InitHook: "init"},
		hook: func(string, abi.ExecInput) (abi.ExecOutput, error) { return out(create("pot", "pot", nil, "")) },
		gate: func(w abi.WorldReadOnly, p []abi.ActionRequest, c []abi.ControlInput) (abi.GateDecision, error) {
			d, err := base(w, p, c)
			d.ExecMode = mode
			return d, err
		},
		verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
			saw = append(saw, num(in.World, "pot", "n"))
			return out(add("pot", "n", 1))
		}}
	e := start(t, m, trio, Options{})
	for i, md := range []string{"", abi.ExecSequential} {
		mode = md
		id, at := fmt.Sprint(i), uint64(i)
		if res, err := e.SubmitAndRun(act("p1", id, "go", at, nil), act("p2", id, "go", at, nil)); err != nil || res[1].Status != "committed" {
			t.Fatalf("%q: %+v %v", md, res, err)
		}
	}
	if !reflect.DeepEqual(saw, []int64{0, 1, 2, 3}) { // each action sees the one before it
		t.Fatalf("actions saw %v", saw)
	}
	saw = nil
	mode = abi.ExecSimultaneous
	if res, err := e.SubmitAndRun(act("p1", "s", "go", 2, nil), act("p2", "s", "go", 2, nil)); err != nil || res[1].Status != "committed" || num(peek(e), "pot", "n") != 6 {
		t.Fatalf("%+v %v", res, err)
	}
	if !reflect.DeepEqual(saw, []int64{4, 4}) { // both see the start of the step
		t.Fatalf("simultaneous actions saw %v", saw)
	}
	mode = ""
	e = start(t, m, trio, Options{})
	before := e.Last()
	mode = "parallel"
	_, err := e.SubmitAndRun(act("p1", "x", "go", 0, nil), act("p2", "x", "go", 0, nil))
	wantHalt(t, err, "exec_mode")
	if e.Last() != before {
		t.Fatalf("%v at %+v", err, e.Last())
	}
}

// TestObserverMetadata plays the same game with and without rationale and
// model_id: they must reach input_log and nothing else.
func TestObserverMetadata(t *testing.T) {
	const secret, model = "I will betray p2", "model-x"
	play := func(b store.Backend, rationale, modelID string) (seen string, last store.StepRow) {
		note := func(v any) { seen += fmt.Sprintf("%+v\n", v) }
		base := awaitAll(2, []string{"go", "crash"}, "p1", "p2")
		m := &mock{verbs: []abi.VerbSpec{{Name: "go"}, {Name: "crash"}},
			gate: func(w abi.WorldReadOnly, p []abi.ActionRequest, c []abi.ControlInput) (abi.GateDecision, error) {
				note(p)
				return base(w, p, c)
			},
			arbitrate: func(in abi.ArbitrateInput) (abi.ArbitrateOutput, error) {
				note(in.Requests)
				return abi.ArbitrateOutput{OrderedRequests: in.Requests}, nil
			},
			verb: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
				in.World = nil
				note(in)
				if name == "crash" {
					panic("x")
				}
				return abi.ExecOutput{Events: []abi.Event{{Type: "went", Visibility: []string{"public"}}}}, nil
			}}
		var lines bytes.Buffer
		e, err := New(b, Cartridge{Runtime: m}, trio, Options{JSONL: &lines})
		if err != nil {
			t.Fatal(err)
		}
		served, _ := e.View("p1")
		want, _ := ViewHash(served)
		a, c := act("p1", "1", "go", 0, nil), act("p2", "1", "crash", 0, nil)
		bad := act("p1", "2", "fly", 1, nil)
		for _, q := range []*abi.ActionRequest{&a, &c, &bad} {
			q.Rationale, q.ModelID = rationale, modelID
		}
		res, err := e.SubmitAndRun(a, c)
		if err != nil {
			t.Fatal(err)
		}
		note(res)
		res, _ = e.Submit(bad)
		note(res)
		for _, actor := range []string{"dm", "p1", "p2"} {
			v, _ := e.View(actor)
			evs, _ := e.Chronicle(actor, 0, 0)
			note(v)
			note(evs)
		}
		rows, _ := b.InputsAfter(3, 10)
		if !bytes.Equal(rows[0].ObservedViewHash, want) || len(want) != 32 || rows[1].ObservedViewHash != nil {
			t.Fatalf("view hashes %x and %x, want %x and none", rows[0].ObservedViewHash, rows[1].ObservedViewHash, want)
		}
		audit, _ := b.Audit(1, 10) // step 0 prints pointers
		note(audit)
		return seen + lines.String(), e.Last()
	}
	db, _ := createDB(t, store.SQLiteOptions{})
	with, a := play(db, secret, model)
	without, b := play(store.NewMem(store.Meta{WorldSeed: 42}), "", "")
	if strings.Contains(with, secret) || strings.Contains(with, model) {
		t.Fatalf("observer metadata leaked:\n%s", with)
	}
	if with != without || a != b {
		t.Fatalf("observer metadata changed the run:\n%s\n%s", with, without)
	}
	rows, err := db.InputsAfter(3, 10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("%d rows, %v", len(rows), err)
	}
	for _, r := range rows { // the rejected one included
		if r.Rationale != secret || r.ModelID != model {
			t.Errorf("logged %+v", r)
		}
	}
}

func TestSalienceRange(t *testing.T) {
	for salience, ok := range map[int64]bool{-1: false, 0: true, 100: true, 101: false} {
		m := &mock{gate: awaitAll(1, []string{"go"}, "p1"), verbs: []abi.VerbSpec{{Name: "go"}},
			verb: func(string, abi.ExecInput) (abi.ExecOutput, error) {
				return abi.ExecOutput{Events: []abi.Event{{Type: "x", Salience: salience}}}, nil
			}}
		res, err := start(t, m, trio, Options{}).SubmitAndRun(act("p1", "1", "go", 0, nil))
		if err != nil || (res[0].Status == "committed") != ok {
			t.Errorf("salience %d: %+v %v", salience, res, err)
		}
	}
}

// TestScopedWakes runs a night of mafia chat: town must not notice that steps
// are being committed.
func TestScopedWakes(t *testing.T) {
	actors := []abi.ActorRecord{{ActorID: "m1", Role: "mafia"}, {ActorID: "m2", Role: "mafia"}, {ActorID: "t1", Role: "town"}, {ActorID: "t2", Role: "town"}}
	m := &mock{verbs: []abi.VerbSpec{{Name: "say", StalenessPolicy: abi.StalenessRevalidate}, {Name: "vote"}},
		manifest: abi.CartridgeManifest{InitHook: "init"},
		hook:     func(string, abi.ExecInput) (abi.ExecOutput, error) { return out(create("phase", "phase", nil, "")) },
		gate: func(w abi.WorldReadOnly, p []abi.ActionRequest, _ []abi.ControlInput) (abi.GateDecision, error) {
			d := abi.GateDecision{Status: abi.GateWait, StepKind: "chat"}
			d.AwaitedActors = []abi.AwaitedActor{{ActorID: "m1", AllowedVerbs: []string{"say"}}, {ActorID: "m2", AllowedVerbs: []string{"say"}}}
			if num(w, "phase", "day") == 1 {
				for i := range d.AwaitedActors {
					d.AwaitedActors[i].AllowedVerbs = []string{"vote"}
				}
				d.AwaitedActors = append(d.AwaitedActors, abi.AwaitedActor{ActorID: "t1", AllowedVerbs: []string{"vote"}})
			}
			if len(p) > 0 {
				d.Status, d.RunRequestIDs = abi.GateRun, ids(p)
			}
			return d, nil
		},
		verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
			o := abi.ExecOutput{Events: []abi.Event{{Type: "message", Visibility: []string{"role:mafia"}}}}
			if in.Args["dawn"].Bool {
				o.Mutations = []abi.Mutation{add("phase", "day", 1)}
			}
			return o, nil
		}}
	m.verbs[0].Params = []abi.ParamSpec{{Name: "dawn", Type: "bool"}}
	e := start(t, m, actors, Options{})
	type sub struct {
		name string
		ch   <-chan Wake
	}
	var subs []sub
	for _, a := range actors {
		for _, events := range []bool{false, true} {
			ch, cancel := e.Subscribe(a.ActorID, events)
			defer cancel()
			subs = append(subs, sub{fmt.Sprint(a.ActorID, " ", events), ch})
		}
	}
	say := func(actor, id string, args props) map[string]Wake {
		t.Helper()
		q := abi.ActionRequest{RequestID: id, ActorID: actor, Role: "mafia", Verb: "say", Args: args}
		if res, err := e.SubmitAndRun(q); err != nil || res[0].Status != "committed" {
			t.Fatalf("%+v %v", res, err)
		}
		woken := map[string]Wake{}
		for _, s := range subs {
			select {
			case w := <-s.ch:
				woken[s.name] = w
			default:
			}
		}
		return woken
	}
	// m1 acted; m2 hears it only if it listens for events; town sleeps on.
	if got, want := say("m1", "a", nil), (map[string]Wake{"m1 false": {1, 0, true}, "m1 true": {1, 0, true}, "m2 true": {1, 0, true}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("night chat woke %v, want %v", got, want)
	}
	// Dawn changes who is awaited and with what: t2 is still not concerned.
	got := say("m2", "b", props{"dawn": abi.Bool(true)})
	if _, town := got["t2 true"]; town || len(got) != 6 || !got["t1 false"].Awaited {
		t.Fatalf("dawn woke %v", got)
	}
}
