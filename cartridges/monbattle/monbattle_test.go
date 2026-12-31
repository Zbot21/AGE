// Package monbattle_test plays the monbattle cartridge through the real engine.
package monbattle_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

type obj = map[string]abi.Value

func mon(species string, hp int64, burned bool) abi.Value {
	return abi.Map(obj{"species": abi.Str(species), "hp": abi.Int(hp), "burned": abi.Bool(burned)})
}

// duo pits two known teams against each other.
var duo = obj{"teams": abi.Map(obj{
	"p1": abi.List(mon("emberling", 60, false), mon("tidefin", 72, false)),
	"p2": abi.List(mon("tidefin", 72, false), mon("emberling", 60, false)),
})}

var cast = []abi.ActorRecord{{ActorID: "p1", Role: "player"}, {ActorID: "p2", Role: "player"}, {ActorID: "ref", Role: "dm"}, {ActorID: "fan", Role: "spectator"}}

type match struct {
	t  *testing.T
	e  *engine.Engine
	b  *store.SQLite
	db string
	n  int
	by map[string]string // request_id to actor
}

func start(t *testing.T, seed uint64, config obj) *match {
	t.Helper()
	cart, err := starlark.LoadDir(".", config)
	if err != nil {
		t.Fatal(err)
	}
	return startCart(t, seed, cart)
}

func startCart(t *testing.T, seed uint64, cart engine.Cartridge) *match {
	t.Helper()
	db := filepath.Join(t.TempDir(), "match.db")
	b, err := store.CreateSQLite(db, store.Meta{WorldSeed: seed}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	e, err := engine.New(b, cart, cast, engine.Options{CheckpointEvery: 5})
	if err != nil {
		t.Fatal(err)
	}
	return &match{t: t, e: e, b: b, db: db, by: map[string]string{}}
}

func (m *match) act(actor, verb, arg string) abi.ActionRequest {
	m.n++
	m.by[fmt.Sprintf("r%d", m.n)] = actor
	name := map[string]string{"use_move": "move", "switch_monster": "monster"}[verb]
	return abi.ActionRequest{RequestID: fmt.Sprintf("r%d", m.n), ActorID: actor, Role: "player", BasisStep: m.e.Last().Step, Verb: verb,
		Args: obj{name: abi.Str(arg)}, Rationale: "SECRET rationale", ModelID: "SECRET model"}
}

func (m *match) run(want string, reqs ...abi.ActionRequest) []engine.Result {
	m.t.Helper()
	res, err := m.e.SubmitAndRun(reqs...)
	if err != nil {
		m.t.Fatal(err)
	}
	for i, r := range res {
		if want != "" && r.Status != want {
			m.t.Fatalf("%s by %s: %+v, want %s", reqs[i].Verb, reqs[i].ActorID, r, want)
		}
	}
	return res
}

func (m *match) turn(move1, move2 string) {
	m.t.Helper()
	m.run("committed", m.act("p1", "use_move", move1), m.act("p2", "use_move", move2))
}

func (m *match) view(actor string) abi.StateSnapshot {
	m.t.Helper()
	v, err := m.e.View(actor)
	if err != nil {
		m.t.Fatal(err)
	}
	return v
}

func find(v abi.StateSnapshot, id string) *abi.Entity {
	if i := slices.IndexFunc(v.Entities, func(e abi.Entity) bool { return e.ID == id }); i >= 0 {
		return &v.Entities[i]
	}
	return nil
}

func (m *match) prop(id, prop string) abi.Value {
	m.t.Helper()
	e := find(m.view("ref"), id)
	if e == nil {
		m.t.Fatalf("no entity %s", id)
	}
	return e.Props[prop]
}

func (m *match) chronicle(actor string) []store.ActorEvent {
	m.t.Helper()
	evs, err := m.e.Chronicle(actor, 0, 10000)
	if err != nil {
		m.t.Fatal(err)
	}
	for i, ev := range evs {
		if ev.Seq != uint64(i+1) {
			m.t.Fatalf("%s: event %d has seq %d, want contiguous numbers", actor, i, ev.Seq)
		}
	}
	return evs
}

func (m *match) verify() {
	m.t.Helper()
	rep, err := engine.Verify(m.b, starlark.Load, engine.VerifyOptions{StarlarkVersion: starlark.Version})
	if err != nil {
		m.t.Fatal(err)
	}
	if rep.LastStep != m.e.Last().Step {
		m.t.Fatalf("verified up to step %d of %d", rep.LastStep, m.e.Last().Step)
	}
}

// play picks a legal action for every awaited player until the match ends.
func (m *match) play() engine.StepReport {
	m.t.Helper()
	for range 200 {
		var reqs []abi.ActionRequest
		for _, p := range []string{"p1", "p2"} {
			for _, a := range m.view(p).Affordances {
				for _, choices := range a.DynamicEnums {
					if len(choices) > 0 && (len(reqs) == 0 || reqs[len(reqs)-1].ActorID != p) {
						reqs = append(reqs, m.act(p, a.Verb, choices[m.n%len(choices)]))
					}
				}
			}
		}
		if len(reqs) == 0 {
			break
		}
		m.run("", reqs...)
	}
	rep, err := m.e.Step()
	if err != nil {
		m.t.Fatal(err)
	}
	return rep
}

func TestPlaysToTheEnd(t *testing.T) {
	for seed := range uint64(5) {
		for _, weather := range []string{"clear", "storm"} {
			m := start(t, seed, obj{"weather": abi.Str(weather)})
			rep := m.play()
			if rep.Status != abi.GateEnded || !slices.Contains([]string{"p1", "p2", "draw"}, rep.EndReason) {
				t.Fatalf("seed %d: match stopped with %+v", seed, rep)
			}
			evs := m.chronicle("p1")
			if last := evs[len(evs)-1]; last.Type != "match_over" || last.Payload["winner"].String != rep.EndReason {
				t.Errorf("last event is %+v", last)
			}
			if res := m.run("rejected", m.act("p1", "use_move", "tackle")); res[0].Code != "run_ended" {
				t.Errorf("acting after the end: %+v", res[0])
			}
			m.verify()

			again := start(t, seed, obj{"weather": abi.Str(weather)})
			again.play()
			if again.e.Last() != m.e.Last() {
				t.Errorf("seed %d: the same match ended differently", seed)
			}
		}
	}
}

// The guard goes up at time 1 and must fall at time 3, however many
// zero-time replacement steps happen in between.
func TestShellGuardIgnoresReplacementStep(t *testing.T) {
	m := start(t, 1, obj{"teams": abi.Map(obj{
		"p1": abi.List(mon("emberling", 1, true), mon("emberling", 60, false)), // mon_1 burns out in the first turn
		"p2": abi.List(mon("tidefin", 72, false), mon("tidefin", 72, false)),
	})})
	m.turn("tackle", "shell_guard")
	if row := m.e.Last(); row.Time != 1 || row.StepKind != "turn" {
		t.Fatalf("after the first turn: %+v", row)
	}
	if hp := m.prop("mon_1", "hp"); hp.Int64 != 0 {
		t.Fatalf("mon_1 has %d hp, want 0", hp.Int64)
	}

	// Only the trainer whose monster fainted is asked, and only to switch.
	if v := m.view("p1"); len(v.Affordances) != 1 || v.Affordances[0].Verb != "switch_monster" ||
		!slices.Equal(v.Affordances[0].DynamicEnums["monster"], []string{"mon_2"}) {
		t.Fatalf("p1 may %+v", v.Affordances)
	}
	if v := m.view("p2"); len(v.Affordances) != 0 {
		t.Fatalf("p2 may %+v", v.Affordances)
	}
	if res := m.run("rejected", m.act("p2", "use_move", "tackle")); res[0].Code != "not_awaited" {
		t.Fatalf("p2 acting in the replacement step: %+v", res[0])
	}
	if res := m.run("rejected", m.act("p1", "use_move", "tackle")); res[0].Code != "verb_not_allowed" {
		t.Fatalf("p1 attacking in the replacement step: %+v", res[0])
	}
	m.run("committed", m.act("p1", "switch_monster", "mon_2"))
	if row := m.e.Last(); row.Time != 1 || row.StepKind != "replacement" || row.Step != 2 {
		t.Fatalf("after the replacement: %+v", row)
	}
	if !m.prop("mon_3", "guard").Bool {
		t.Fatal("the replacement step brought the guard down")
	}
	for _, a := range m.view("p2").Affordances {
		if slices.Contains(a.DynamicEnums["move"], "shell_guard") {
			t.Error("shell_guard is offered while the guard is up")
		}
	}
	m.turn("tackle", "tackle") // time 2
	if !m.prop("mon_3", "guard").Bool {
		t.Fatal("the guard fell one turn early")
	}
	m.turn("tackle", "tackle") // time 3
	if m.prop("mon_3", "guard").Bool {
		t.Fatal("the guard outlived its two turns")
	}
	up, down := of(m.chronicle("ref"), "guard_up"), of(m.chronicle("ref"), "guard_down")
	if len(up) != 1 || len(down) != 1 || down[0].Time != 3 || !slices.Equal(down[0].CausedBy, []string{up[0].EventID}) {
		t.Errorf("the guard rose with %+v and fell with %+v", up, down)
	}
	m.verify()
}

// Burn takes 7 of 60 hp and the storm 3: with 9 hp each burn leaves 2, so only
// clamping keeps the storm from breaking hp >= 0.
func TestBurnAndStormClampAtZero(t *testing.T) {
	m := start(t, 1, obj{"weather": abi.Str("storm"), "teams": abi.Map(obj{
		"p1": abi.List(mon("emberling", 9, true)),
		"p2": abi.List(mon("tidefin", 72, false)),
	})})
	m.turn("tackle", "shell_guard")
	if hp := m.prop("mon_1", "hp"); hp.Int64 != 0 {
		t.Fatalf("mon_1 has %d hp, want 0", hp.Int64)
	}
	var hits []int64
	for _, ev := range m.chronicle("p1") {
		if ev.Type == "damaged" {
			hits = append(hits, ev.Payload["amount"].Int64)
		}
	}
	if !slices.Equal(hits, []int64{7, 2}) {
		t.Fatalf("burn and storm took %v hp, want 7 and the last 2", hits)
	}
	if rep, err := m.e.Step(); err != nil || rep.Status != abi.GateEnded || rep.EndReason != "p2" {
		t.Fatalf("match stopped with %+v, %v", rep, err)
	}
	m.verify()
}

// Both active monsters burn out at once: first both trainers must replace
// theirs, then nobody is left and the match is a draw.
func TestDoubleFaintAndDraw(t *testing.T) {
	dying := abi.List(mon("tidefin", 1, true), mon("tidefin", 1, true))
	m := start(t, 1, obj{"teams": abi.Map(obj{"p1": dying, "p2": dying})})
	m.turn("shell_guard", "shell_guard")
	first := m.act("p1", "switch_monster", "mon_2")
	if res := m.run("pending", first); res[0].Status != "pending" || m.e.Last().Step != 1 {
		t.Fatalf("one replacement of two: %+v", res)
	}
	m.run("committed", m.act("p2", "switch_monster", "mon_4"))
	if row := m.e.Last(); row.Step != 2 || row.Time != 1 || m.prop("mon_2", "hp").Int64 != 1 {
		t.Fatalf("after both replacements: %+v", row)
	}
	m.turn("shell_guard", "shell_guard")
	if rep, err := m.e.Step(); err != nil || rep.Status != abi.GateEnded || rep.EndReason != "draw" {
		t.Fatalf("match stopped with %+v, %v", rep, err)
	}
	m.verify()
}

// Secrets of p2 must not reach p1 through any surface.
func TestFogOfWar(t *testing.T) {
	m := start(t, 3, obj{"teams": abi.Map(obj{
		"p1": abi.List(mon("tidefin", 40, false), mon("emberling", 60, false)),
		"p2": abi.List(mon("emberling", 8, false), mon("tidefin", 72, false)),
	})})
	var seen strings.Builder // everything p1 is ever told
	note := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		seen.Write(b)
		seen.WriteByte('\n')
	}

	v := m.view("p1")
	note(v)
	foe := find(v, "mon_3")
	if foe == nil || foe.Props["hp_pct"].Int64 != 25 || len(foe.Props) != 4 {
		t.Fatalf("p1 sees the enemy monster as %+v", foe)
	}
	if find(v, "mon_4") != nil || find(v, "mon_2") == nil {
		t.Error("p1 must see its own bench and not the enemy's")
	}
	for _, r := range v.Relations {
		if r.ToID == "mon_4" {
			t.Errorf("p1 sees relation %+v", r)
		}
	}
	if len(v.Actors) != 0 || len(v.ScheduledEvents) != 0 {
		t.Errorf("p1 sees actors %v and scheduled events %v", v.Actors, v.ScheduledEvents)
	}
	dm := m.view("ref")
	if e := find(dm, "mon_4"); e == nil || e.Props["hp"].Int64 == 0 || len(dm.Actors) != 4 {
		t.Error("the DM must see everything")
	}

	// Choices and refusals: naming the hidden bench monster and naming one that
	// does not exist must be told apart by neither code nor text.
	hidden := m.run("rejected", m.act("p1", "switch_monster", "mon_4"))[0]
	absent := m.run("rejected", m.act("p1", "switch_monster", "mon_99"))[0]
	if hidden != absent || hidden.Code != "bad_args" {
		t.Errorf("hidden monster: %+v, absent monster: %+v", hidden, absent)
	}
	note(hidden)
	for _, a := range v.Affordances {
		for _, choices := range a.DynamicEnums {
			if slices.Contains(choices, "mon_4") {
				t.Errorf("p1 is offered %v", choices)
			}
		}
	}

	for range 200 {
		var reqs []abi.ActionRequest
		for _, p := range []string{"p1", "p2"} {
			for _, a := range m.view(p).Affordances {
				if a.Verb == "use_move" {
					reqs = append(reqs, m.act(p, a.Verb, "last_stand"))
				} else if len(m.view(p).Affordances) == 1 {
					reqs = append(reqs, m.act(p, a.Verb, a.DynamicEnums["monster"][0]))
				}
			}
		}
		if len(reqs) == 0 {
			break
		}
		for i, r := range m.run("", reqs...) {
			if reqs[i].ActorID == "p1" {
				note(r)
			}
		}
		v := m.view("p1")
		note(v)
		if len(v.Entities) != 6 || len(v.Relations) != 4 {
			t.Fatalf("p1 sees %d entities and %d relations", len(v.Entities), len(v.Relations))
		}
		for _, id := range []string{"mon_3", "mon_4"} {
			if e := find(v, id); e != nil && (len(e.Props) != 4 || e.Props["hp_pct"].Int64%25 != 0) {
				t.Fatalf("p1 sees the enemy monster as %+v", e)
			}
		}
	}

	mine, theirs, all := m.chronicle("p1"), m.chronicle("p2"), m.chronicle("ref")
	note(mine)
	if len(mine) >= len(all) {
		t.Errorf("p1 sees %d events, the DM %d", len(mine), len(all))
	}
	visible := func(evs []store.ActorEvent) map[string]bool {
		ids := map[string]bool{}
		for _, ev := range evs {
			ids[ev.EventID] = true
		}
		return ids
	}
	scrubbed, kept, fizzled := 0, 0, 0
	for name, evs := range map[string][]store.ActorEvent{"p1": mine, "p2": theirs, "ref": all} {
		ids := visible(evs)
		for _, ev := range evs {
			for _, c := range ev.CausedBy {
				if !ids[c] {
					t.Errorf("%s sees %s caused by hidden event %s", name, ev.Type, c)
				}
			}
			if name == "p1" && ev.Type == "damaged" && !slices.Contains([]string{"mon_1", "mon_2"}, ev.Payload["monster"].String) {
				t.Errorf("p1 sees exact damage %v", ev.Payload)
			}
		}
	}
	for _, ev := range all {
		if ev.Type == "fainted" {
			if len(ev.CausedBy) != 1 {
				t.Errorf("the DM sees %s caused by %v", ev.EventID, ev.CausedBy)
			}
			i := slices.IndexFunc(mine, func(x store.ActorEvent) bool { return x.EventID == ev.EventID })
			if ev.Payload["trainer"].String == "p1" {
				kept += len(mine[i].CausedBy)
			} else if len(mine[i].CausedBy) == 0 {
				scrubbed++
			}
		}
		if ev.Type == "action_fizzled" {
			fizzled++
			for name, evs := range map[string][]store.ActorEvent{"p1": mine, "p2": theirs} {
				if owner := m.by[ev.Payload["request_id"].String]; visible(evs)[ev.EventID] != (owner == name) {
					t.Errorf("fizzled action of %s: visible to %s = %v", owner, name, visible(evs)[ev.EventID])
				}
			}
		}
	}
	if scrubbed == 0 || kept == 0 || fizzled == 0 {
		t.Errorf("the match tested too little: %d scrubbed and %d kept causes, %d fizzles", scrubbed, kept, fizzled)
	}
	for _, secret := range []string{"SECRET", "rationale", "model_id", "last_hit", "mutation", "set_prop", "observed", "actor:p2"} {
		if strings.Contains(seen.String(), secret) {
			t.Errorf("p1 was shown %q", secret)
		}
	}
	m.verify()
}

func TestVerifyRefusesOtherVersion(t *testing.T) {
	m := start(t, 1, duo)
	m.turn("tackle", "tackle")
	if _, err := engine.Verify(m.b, starlark.Load, engine.VerifyOptions{StarlarkVersion: "other"}); err == nil {
		t.Error("verified under another Starlark version")
	}
}

// A match resumed from its save file continues exactly like one never stopped.
func TestResume(t *testing.T) {
	a, b := start(t, 9, duo), start(t, 9, duo)
	for _, m := range []*match{a, b} {
		m.turn("ember", "shell_guard")
	}
	if err := b.e.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	if b.e, err = engine.Resume(b.b, starlark.Load, nil, engine.Options{}); err != nil {
		t.Fatal(err)
	}
	a.play()
	b.play()
	if a.e.Last() != b.e.Last() {
		t.Errorf("resumed match ended at %+v, the other at %+v", b.e.Last(), a.e.Last())
	}
	b.verify()
}
