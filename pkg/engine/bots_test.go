package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// guess is a cartridge of two players who each name a number per turn. The
// referee may force a turn. bonus changes what the default action names.
func guess(bonus int64) *mock {
	m := &mock{
		verbs: []abi.VerbSpec{{Name: "say", Roles: []string{"player"}, Params: []abi.ParamSpec{{Name: "n", Type: "int", Required: true}}}},
		gate: func(_ abi.WorldReadOnly, p []abi.ActionRequest, c []abi.ControlInput) (abi.GateDecision, error) {
			d := abi.GateDecision{Status: abi.GateWait, StepKind: "turn", TimeDelta: 1}
			for _, a := range []string{"dm", "p1", "p2"} {
				d.AwaitedActors = append(d.AwaitedActors, abi.AwaitedActor{ActorID: a, AllowedVerbs: []string{"say"}})
			}
			forced := slices.ContainsFunc(c, func(c abi.ControlInput) bool { return c.Kind == "force_advance_step" })
			if len(p) == 2 || forced {
				d.Status, d.RunRequestIDs = abi.GateRun, ids(p)
			}
			return d, nil
		},
		verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
			return out(set("m", in.ActorID, in.Args["n"]))
		},
		project: func(actor, _ string, w abi.WorldReadOnly) (abi.StateSnapshot, error) {
			return abi.StateSnapshot{Entities: []abi.Entity{{ID: "for " + actor, Kind: "note", Props: props{}}}}, nil
		},
		bot: func(name string, in abi.BotInput) (abi.ActionRequest, error) {
			return abi.ActionRequest{Verb: "say", Args: props{"n": abi.Int(int64(in.Seed % 1000))}, Rationale: "felt like it",
				ActorID: "p1", RequestID: "mine", ModelID: "a person, honest", BasisStep: 99}, nil
		},
	}
	m.manifest = abi.CartridgeManifest{Name: "guess", InitHook: "init", Bots: []string{"b"}}
	m.hook = func(string, abi.ExecInput) (abi.ExecOutput, error) { return out(create("m", "note", props{}, "")) }
	m.fallback = func(actor string, w abi.WorldReadOnly) (*abi.ActionRequest, error) {
		if actor == "dm" {
			return nil, nil
		}
		return &abi.ActionRequest{Verb: "say", Args: props{"n": abi.Int(int64(w.Time()) + bonus)}, ActorID: "dm", RequestID: "x", Rationale: "hidden"}, nil
	}
	return m
}

func inputsOf(t *testing.T, e *Engine) []store.InputRow {
	t.Helper()
	if err := e.Flush(); err != nil {
		t.Fatal(err)
	}
	rows, err := e.backend.InputsAfter(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(rows, func(r store.InputRow) bool { return r.Verb == "spawn_actor" })
}

func TestRunBot(t *testing.T) {
	m := guess(0)
	var given []abi.BotInput
	inner := m.bot
	m.bot = func(name string, in abi.BotInput) (abi.ActionRequest, error) {
		given = append(given, in)
		if name != "b" {
			return abi.ActionRequest{}, errors.New("no such bot")
		}
		return inner(name, in)
	}
	e := start(t, m, trio, Options{})
	res, err := e.RunBot("p2", "b")
	if err != nil || res.Status != store.StatusPending {
		t.Fatalf("%+v, %v", res, err)
	}
	if again, err := e.RunBot("p2", "b"); err != nil || again != res || len(given) != 1 {
		t.Errorf("asking twice: %+v, %v, %d calls", again, err, len(given))
	}
	view, err := e.View("p1")
	if err != nil {
		t.Fatal(err)
	}
	if in := given[0]; in.ActorID != "p2" || in.Role != "player" || len(in.View.Entities) != 1 || in.View.Entities[0].ID != "for p2" ||
		len(in.View.Affordances) != 1 || view.Entities[0].ID != "for p1" {
		t.Errorf("the bot was given %+v", in)
	}
	if absent, err := e.Absent(); err != nil || !slices.Equal(absent, []string{"dm", "p1"}) {
		t.Errorf("absent %v, %v", absent, err)
	}
	for _, who := range []string{"p2", "ghost"} { // has acted; is not awaited
		if _, called, err := e.RunBotIfAbsent(who, "b"); err != nil || called {
			t.Errorf("%s was asked: %t, %v", who, called, err)
		}
	}
	if res, err := e.RunBot("p1", "b"); err != nil || res.Status != store.StatusPending {
		t.Fatalf("%+v, %v", res, err)
	}
	if given[0].Seed == given[1].Seed {
		t.Error("two bots share a seed")
	}
	if _, err := e.Step(); err != nil {
		t.Fatal(err)
	}
	rows := inputsOf(t, e)
	if len(rows) != 2 {
		t.Fatalf("logged %+v", rows)
	}
	r, hash := rows[0], mustHash(t, given[0].View)
	if r.Kind != store.KindBotAction || r.ActorID != "p2" || r.RequestID != "engine:bot@0" || r.BasisStep != 0 || r.ModelID != "bot:b" ||
		r.Rationale != "felt like it" || r.Status != store.StatusCommitted || string(r.ObservedViewHash) != string(hash) {
		t.Errorf("logged %+v", r)
	}

	// A broken bot is an error of its driver, not of the run.
	for _, bot := range []string{"nope", "b"} {
		if bot == "b" {
			m.bot = func(string, abi.BotInput) (abi.ActionRequest, error) { panic("oops") }
		}
		if _, err := e.RunBot("p1", bot); err == nil || e.Err() != nil {
			t.Errorf("bot %s: %v, engine %v", bot, err, e.Err())
		}
	}
	if _, err := e.RunBot("ghost", "b"); err == nil {
		t.Error("a bot acted for nobody")
	}
	m.bot = func(string, abi.BotInput) (abi.ActionRequest, error) { return abi.ActionRequest{Verb: "shout"}, nil }
	if res, err := e.RunBot("p1", "b"); err != nil || res.Status != store.StatusRejected {
		t.Errorf("an illegal choice: %+v, %v", res, err)
	}
	mustVerifyWith(t, e, guess(0))
}

func mustHash(t *testing.T, v abi.StateSnapshot) []byte {
	t.Helper()
	h, err := ViewHash(v)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func mustVerifyWith(t *testing.T, e *Engine, m *mock) {
	t.Helper()
	if err := e.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(e.backend, func([]byte) (Cartridge, error) { return Cartridge{Runtime: m}, nil }, VerifyOptions{}); err != nil {
		t.Error(err)
	}
}

func TestForceDefaults(t *testing.T) {
	e := start(t, guess(0), trio, Options{})
	force := func() {
		t.Helper()
		res, err := e.Control(abi.ControlInput{Kind: "force_advance_step", ActorID: "dm"})
		if err != nil {
			t.Fatalf("%+v, %v", res, err)
		}
		if rep, err := e.Step(); err != nil || !rep.Committed {
			t.Fatalf("%+v, %v", rep, err)
		}
	}
	if _, err := e.Submit(act("p1", "a", "say", 0, props{"n": abi.Int(70)})); err != nil {
		t.Fatal(err)
	}
	force() // p2 is absent
	force() // both are
	rows := inputsOf(t, e)
	var got []string
	for _, r := range rows {
		got = append(got, r.Kind+" "+r.ActorID+" "+r.Verb+" "+r.ModelID+" "+r.Rationale)
	}
	want := []string{"action p1 say  ", "control dm force_advance_step  ", "action p2 say engine:default_action ",
		"control dm force_advance_step  ", "action p1 say engine:default_action ", "action p2 say engine:default_action "}
	if !slices.Equal(got, want) {
		t.Errorf("logged %q\nwant   %q", got, want)
	}
	if w := peek(e); num(w, "m", "p1") != 1 || num(w, "m", "p2") != 1 {
		t.Error("the default actions did not run")
	}
	mustVerifyWith(t, e, guess(0))

	// A replay under rules that would have chosen otherwise notices.
	_, err := Verify(e.backend, func([]byte) (Cartridge, error) { return Cartridge{Runtime: guess(1)}, nil }, VerifyOptions{})
	var d *Divergence
	if !errors.As(err, &d) || !strings.Contains(err.Error(), "default action") {
		t.Errorf("a different default action: %v", err)
	}
}

// Nor may a replay make fewer default actions than were recorded.
func TestVerifyMissesNoDefaultAction(t *testing.T) {
	e := start(t, guess(0), trio, Options{})
	if _, err := e.Control(abi.ControlInput{Kind: "force_advance_step", ActorID: "dm"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Step(); err != nil {
		t.Fatal(err)
	}
	if err := e.Flush(); err != nil {
		t.Fatal(err)
	}
	fewer := guess(0)
	inner := fewer.fallback
	for name, f := range map[string]func(string, abi.WorldReadOnly) (*abi.ActionRequest, error){
		"none":   func(string, abi.WorldReadOnly) (*abi.ActionRequest, error) { return nil, nil },
		"broken": func(string, abi.WorldReadOnly) (*abi.ActionRequest, error) { return nil, errors.New("oops") },
		"not the last": func(a string, w abi.WorldReadOnly) (*abi.ActionRequest, error) {
			if a == "p2" {
				return nil, nil
			}
			return inner(a, w)
		},
	} {
		fewer.fallback = f
		_, err := Verify(e.backend, func([]byte) (Cartridge, error) { return Cartridge{Runtime: fewer}, nil }, VerifyOptions{})
		var d *Divergence
		if !errors.As(err, &d) || !strings.Contains(err.Error(), "default action") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Every absent actor answers the gate that was waiting, even when the first
// default action is enough for the gate to run without naming the others.
func TestDefaultsAnswerOneGate(t *testing.T) {
	m := guess(0)
	inner := m.gate
	m.gate = func(w abi.WorldReadOnly, p []abi.ActionRequest, c []abi.ControlInput) (abi.GateDecision, error) {
		if len(p) > 0 {
			return abi.GateDecision{Status: abi.GateRun, StepKind: "turn", TimeDelta: 1, RunRequestIDs: ids(p)}, nil
		}
		return inner(w, p, c)
	}
	e := start(t, m, trio, Options{})
	if _, err := e.Control(abi.ControlInput{Kind: "force_advance_step", ActorID: "dm"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Step(); err != nil {
		t.Fatal(err)
	}
	rows := inputsOf(t, e)
	if len(rows) != 3 || rows[1].Status != store.StatusCommitted || rows[2].Status != store.StatusCommitted {
		t.Errorf("logged %+v", rows)
	}
	mustVerifyWith(t, e, m)
}

// Default actions that fail leave the forced step to run without them.
func TestBrokenDefaultAction(t *testing.T) {
	m := guess(0)
	m.fallback = func(actor string, _ abi.WorldReadOnly) (*abi.ActionRequest, error) {
		if actor == "p1" {
			panic("oops")
		}
		return nil, nil
	}
	e := start(t, m, trio, Options{})
	if _, err := e.Control(abi.ControlInput{Kind: "force_advance_step", ActorID: "dm"}); err != nil {
		t.Fatal(err)
	}
	if rep, err := e.Step(); err != nil || !rep.Committed || len(inputsOf(t, e)) != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	rows, _ := e.backend.Audit(0, 9)
	if !slices.ContainsFunc(rows, func(r store.AuditRow) bool {
		return r.Kind == "script_error" && r.ActorID == "p1" && strings.Contains(r.Detail, "oops")
	}) {
		t.Errorf("audit log: %+v", rows)
	}
	mustVerifyWith(t, e, m)
}

func TestReservedRequestIDs(t *testing.T) {
	e := start(t, guess(0), trio, Options{})
	if _, err := e.Submit(act("p1", "engine:bot@0", "say", 0, props{"n": abi.Int(1)})); !errors.Is(err, ErrMalformed) {
		t.Errorf("a client used an engine ID: %v", err)
	}
	if _, err := e.Submit(act("p1", "engines", "say", 0, props{"n": abi.Int(1)})); err != nil {
		t.Error(err)
	}
}

// Resolvers see the bare projection, in a view as at admission.
func TestResolversSeeOneView(t *testing.T) {
	m := guess(0)
	m.verbs = append(m.verbs, abi.VerbSpec{Name: "pick", Roles: []string{"player"}, Params: []abi.ParamSpec{{Name: "x", Type: "dynamic_enum", ResolverName: "r"}}})
	m.gate = func(abi.WorldReadOnly, []abi.ActionRequest, []abi.ControlInput) (abi.GateDecision, error) {
		return abi.GateDecision{Status: abi.GateWait, AwaitedActors: []abi.AwaitedActor{{ActorID: "p1", AllowedVerbs: []string{"say", "pick"}}}}, nil
	}
	calls := 0
	m.enum = func(_, _ string, v abi.StateSnapshot) ([]string, error) {
		calls++
		if len(v.Affordances) != 0 || v.Status != "" {
			t.Errorf("call %d: a resolver was given affordances %v and status %q", calls, v.Affordances, v.Status)
		}
		return []string{"a"}, nil
	}
	e := start(t, m, trio, Options{})
	v, err := e.View("p1")
	if err != nil || len(v.Affordances) != 2 || v.Status != abi.GateWait {
		t.Fatalf("%+v, %v", v, err)
	}
	if _, err := e.Submit(act("p1", "a", "pick", 0, props{"x": abi.Str("a")})); err != nil || calls != 2 {
		t.Errorf("%d calls, %v", calls, err)
	}
}
