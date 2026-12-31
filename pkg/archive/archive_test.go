package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

type obj = map[string]abi.Value

func open(t testing.TB, path string, opts Options) *Reader {
	t.Helper()
	r, err := Open(path, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

var withRef = append(slices.Clone(playtest.Trainers), abi.ActorRecord{ActorID: "ref", Role: "dm"})

func hashOf(st *store.State) store.Digest { return store.HashWorld(st.Graph).Root(st.Row.Time) }

// polities plays scarred_world to its end: the founders dig until nothing is left,
// and the successor connects and digs up what they left behind.
func polities(t testing.TB, opts engine.Options) *playtest.Run {
	t.Helper()
	cart := playtest.Cartridge(t, "cartridges/scarred_world", obj{"ore": abi.Int(50)})
	run := playtest.Record(t, 11, cart, []abi.ActorRecord{{ActorID: "asher", Role: "polity"}, {ActorID: "brin", Role: "polity"}}, opts)
	for i := 0; ; i++ {
		absent, err := run.E.Absent()
		if err != nil {
			t.Fatal(err)
		}
		if len(absent) == 0 {
			break
		}
		if a, _ := run.E.Actor(absent[0]); a.Role == "successor" {
			break
		}
		for _, id := range absent {
			run.Look(id)
			if got := run.Do(id, fmt.Sprint("dig", i), "mine", obj{"amount": abi.Int(10)}); got != "pending" {
				t.Fatal(got)
			}
		}
		run.Step()
	}
	heir := run.E.Actors()[slices.IndexFunc(run.E.Actors(), func(a abi.ActorRecord) bool { return a.Role == "successor" })].ActorID
	if _, err := run.E.Connect(heir, "token", "model-heir"); err != nil {
		t.Fatal(err)
	}
	run.Step()
	for i := range 3 {
		run.Look(heir)
		if got := run.Do(heir, fmt.Sprint("dig", i), "excavate", nil); got != "pending" {
			t.Fatal(got)
		}
		run.Step()
	}
	return run
}

// The states of a run come out as recorded, whichever way they are rebuilt.
func TestStateAt(t *testing.T) {
	runs := map[string]func(engine.Options) *playtest.Run{
		"monbattle": func(o engine.Options) *playtest.Run {
			run := playtest.Record(t, 3, playtest.Duel(t), playtest.Trainers, o)
			run.Bots("greedy", 1000)
			return run
		},
		"scarred_world": func(o engine.Options) *playtest.Run { return polities(t, o) },
	}
	for name, record := range runs {
		for _, mode := range []store.AuditMode{store.AuditZstd, store.AuditFull, store.AuditOff} {
			for _, every := range []uint64{0, 4} {
				t.Run(fmt.Sprint(name, mode, every), func(t *testing.T) {
					run := record(engine.Options{AuditMode: mode, CheckpointEvery: every})
					last := run.E.Last().Step
					run.Close()
					for _, budget := range []int64{1, 0} {
						r := open(t, run.Path, Options{CacheBudgetBytes: budget})
						order := rand.New(rand.NewPCG(1, 2)).Perm(int(last) + 1)
						for _, i := range append(order, order...) {
							st, gate, err := r.StateAt(uint64(i))
							if err != nil {
								t.Fatal(err)
							}
							if st.Row.Step != uint64(i) || hashOf(st) != st.Row.StateHash {
								t.Fatalf("state %d is wrong", i)
							}
							awaited := map[string]int{}
							for _, a := range gate.AwaitedActors {
								awaited[a.ActorID] = len(a.AllowedVerbs)
							}
							for id, verbs := range st.PromptVerbs {
								if awaited[id] != len(verbs) {
									t.Errorf("step %d: the gate awaits %v, recorded %v", i, awaited, st.PromptVerbs)
								}
								delete(awaited, id)
							}
							if len(awaited) > 0 || gate.Status == "" {
								t.Errorf("step %d: the gate says %+v, recorded %v", i, gate, st.PromptVerbs)
							}
						}
						for _, f := range r.states.frames { // later walks did not change them
							if hashOf(f.st) != f.st.Row.StateHash {
								t.Errorf("the cached state %d was changed", f.st.Row.Step)
							}
						}
						if budget == 1 && len(r.states.frames) != 1 {
							t.Errorf("%d states are kept in a budget of one byte", len(r.states.frames))
						}
						for _, iv := range r.between { // nor does anything else hold states
							if !slices.ContainsFunc(r.states.frames, func(f *frame) bool { return f.st == iv.st }) {
								t.Errorf("the state %d is held outside the cache", iv.st.Row.Step)
							}
						}
						if _, _, err := r.StateAt(last + 1); err == nil {
							t.Error("there is a state after the last step")
						}
					}
				})
			}
		}
	}
}

// A run without deltas that went on under other rules needs both cartridges.
func TestStateAtAcrossUpgrade(t *testing.T) {
	first := playtest.Record(t, 3, playtest.Duel(t), playtest.Trainers, engine.Options{AuditMode: store.AuditOff})
	first.Bots("greedy", 4)
	first.Close()
	other := playtest.Cartridge(t, "cartridges/monbattle", obj{"teams": abi.Map(obj{}), "weather": abi.Str("storm")})
	run := playtest.Continue(t, first.Path, &other, engine.Options{AuditMode: store.AuditOff, RecordViews: true})
	last := run.Bots("greedy", 9)
	run.Close()
	r := open(t, first.Path, Options{})
	for s := range last + 1 {
		if st, _, err := r.StateAt(s); err != nil || hashOf(st) != st.Row.StateHash {
			t.Fatal(s, err)
		}
	}
	m, err := r.Meta()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Versions) != 2 || m.Versions[1].FromStep != 4 || m.Versions[0].Name != "monbattle" || m.Last.Step != last {
		t.Errorf("got %+v", m)
	}
	allReconstructed(t, r)
}

// A reader keeps up with a run that goes on, new rules included, without a Refresh.
func TestLiveRun(t *testing.T) {
	run := playtest.Record(t, 3, playtest.Duel(t), playtest.Trainers, engine.Options{AuditMode: store.AuditOff})
	r := open(t, run.Path, Options{})
	latest := func() {
		t.Helper()
		if _, _, err := r.StateAt(run.E.Last().Step); err != nil {
			t.Fatal(err)
		}
	}
	latest()
	run.Look("p1")
	run.Do("p1", "a", "use_move", move("splash_jet"))
	checkViews(t, r, true, map[ViewStatus]int{ViewReconstructed: 1})
	run.Look("p2")
	run.Do("p2", "b", "use_move", move("vine_lash"))
	checkViews(t, r, true, map[ViewStatus]int{ViewReconstructed: 2}) // p2's view came after p1's action
	run.Bots("greedy", 4)
	run.Close()
	other := playtest.Cartridge(t, "cartridges/monbattle", obj{"teams": abi.Map(obj{}), "weather": abi.Str("storm")})
	run = playtest.Continue(t, run.Path, &other, engine.Options{AuditMode: store.AuditOff})
	last := run.Bots("greedy", 9)
	if st, _, err := r.StateAt(last - 1); err != nil || hashOf(st) != st.Row.StateHash {
		t.Fatal(err)
	}
	allReconstructed(t, r)
	if m, err := r.Meta(); err != nil || len(m.Versions) != 2 || m.Last.Step != last {
		t.Errorf("got %+v, %v", m, err)
	}
}

// checkViews counts how the views of all actions were verified.
func checkViews(t *testing.T, r *Reader, reconstruct bool, want map[ViewStatus]int) {
	t.Helper()
	got := map[ViewStatus]int{}
	err := r.IterActions(0, ^uint64(0), func(a ActionRecord) error {
		s, err := r.VerifyView(&a.InputRow, reconstruct)
		if got[s]++; want[s] == 0 {
			t.Errorf("%s of %s at step %d: %s", a.RequestID, a.ActorID, a.Step, s)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func allReconstructed(t *testing.T, r *Reader) {
	t.Helper()
	n := 0
	if err := r.IterActions(0, ^uint64(0), func(ActionRecord) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	checkViews(t, r, true, map[ViewStatus]int{ViewReconstructed: n})
}

func move(name string) obj { return obj{"move": abi.Str(name)} }

func TestVerifyViews(t *testing.T) {
	for _, views := range []bool{true, false} {
		t.Run(fmt.Sprint("record-views=", views), func(t *testing.T) {
			run := playtest.Record(t, 5, playtest.Duel(t), withRef, engine.Options{RecordViews: views, CheckpointEvery: 3})
			do := func(want, actor, id, verb string, args obj) {
				t.Helper()
				if got := run.Do(actor, id, verb, args); got != want {
					t.Fatalf("%s of %s: %s", id, actor, got)
				}
			}
			bot := func(actor string) {
				t.Helper()
				if res, err := run.E.RunBot(actor, "greedy"); err != nil || res.Status != "pending" {
					t.Fatal(res, err)
				}
			}
			// Both have chosen when the referee looks, so the step could run by now.
			run.Look("p1")
			do("pending", "p1", "a", "use_move", move("splash_jet"))
			bot("p2")
			if v := run.Look("ref"); v.Status != abi.GateRun {
				t.Fatal(v.Status)
			}
			do("pending", "ref", "rain", "set_arena_weather", obj{"weather": abi.Str("storm")})
			run.Step()
			// The referee errs, others act, and the referee looks again. The view that
			// was recorded is that of the mistake.
			run.Look("ref")
			do("bad_args", "ref", "typo", "set_arena_weather", obj{"weather": abi.Str("strom")})
			bot("p1")
			bot("p2")
			run.Look("ref")
			do("pending", "ref", "again", "set_arena_weather", obj{"weather": abi.Str("clear")})
			run.Step()
			do("pending", "p1", "blind", "use_move", move("splash_jet")) // without having looked
			run.Close()

			r := open(t, run.Path, Options{})
			if views {
				checkViews(t, r, false, map[ViewStatus]int{ViewRecorded: 6, ViewUnverifiable: 2})
			} else {
				checkViews(t, r, false, map[ViewStatus]int{ViewUnverifiable: 8})
			}
			checkViews(t, r, true, map[ViewStatus]int{ViewReconstructed: 7, ViewUnverifiable: 1})

			// A binary with other versions cannot rebuild them, but still reads what is recorded.
			if views {
				skewed := open(t, run.Path, Options{})
				skewed.versions[0].StarlarkVersion = "other"
				checkViews(t, skewed, true, map[ViewStatus]int{ViewUnverifiable: 8})
				checkViews(t, skewed, false, map[ViewStatus]int{ViewRecorded: 6, ViewUnverifiable: 2})
				if _, gate, err := skewed.StateAt(1); err != nil || gate.Status != "" {
					t.Error(gate, err)
				}
			}

			change := func(q string) {
				db, err := sql.Open("sqlite", run.Path)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			change(`UPDATE input_log SET observed_view_hash = zeroblob(32) WHERE request_id = 'rain'`)
			checkViews(t, open(t, run.Path, Options{}), true, map[ViewStatus]int{ViewReconstructed: 6, ViewUnverifiable: 1, ViewNotReproduced: 1})
			if views {
				change(`UPDATE actor_views SET view_hash = zeroblob(32) WHERE step = 0 AND actor_id = 'p1'`)
				for _, reconstruct := range []bool{true, false} {
					var got ViewStatus
					r := open(t, run.Path, Options{})
					err := r.IterActions(0, 1, func(a ActionRecord) (err error) {
						if a.RequestID == "a" {
							got, err = r.VerifyView(&a.InputRow, reconstruct)
						}
						return err
					})
					if err != nil || got != ViewMismatch {
						t.Error(got, err)
					}
				}
			} else { // an empty hash is none, and not that of a view that was not kept
				change(`UPDATE input_log SET observed_view_hash = x''`)
				checkViews(t, open(t, run.Path, Options{}), false, map[ViewStatus]int{ViewUnverifiable: 8})
			}
		})
	}
}

// What an actor sees may depend on who is connected, and on what still waits from
// an earlier step.
func TestVerifyViewsOfConnections(t *testing.T) {
	run := polities(t, engine.Options{})
	run.Close()
	r := open(t, run.Path, Options{})
	allReconstructed(t, r)
}

func TestReads(t *testing.T) {
	run := playtest.Record(t, 5, playtest.Duel(t), playtest.Trainers, engine.Options{RecordViews: true})
	read := func(actor, uri string) {
		if err := run.E.RecordRead(actor, uri, "{}", run.E.Last().Step, []byte(uri)); err != nil {
			t.Fatal(err)
		}
	}
	turn := func(id string) {
		for _, p := range []string{"p1", "p2"} {
			if got := run.Do(p, id, "use_move", move(map[string]string{"p1": "splash_jet", "p2": "vine_lash"}[p])); got != "pending" {
				t.Fatal(got)
			}
		}
		run.Step()
	}
	read("p1", "one")
	read("p2", "other")
	read("p1", "two")
	turn("t1")
	turn("t2")
	read("p1", "three")
	if got := run.Do("p1", "bad", "fly", nil); got != "verb_not_allowed" {
		t.Fatal(got)
	}
	read("p1", "late") // after a refusal at the same step: the log cannot tell
	turn("t3")
	run.Close()
	r := open(t, run.Path, Options{})
	want := map[string][]string{"t1": {"one", "two"}, "bad": {"three", "late"}}
	for _, from := range []uint64{0, 1, 2, 3} {
		if err := r.IterActions(from, 99, func(a ActionRecord) error {
			var got []string
			for _, read := range a.Reads {
				got = append(got, read.URI)
			}
			if a.ActorID == "p1" && !slices.Equal(got, want[a.RequestID]) {
				t.Errorf("from %d: %s has %v", from, a.RequestID, got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRolesAndMeta(t *testing.T) {
	var whole []Actor
	for _, mode := range []store.AuditMode{store.AuditZstd, store.AuditOff} {
		run := polities(t, engine.Options{AuditMode: mode})
		last := run.E.Last().Step
		run.Close()
		r := open(t, run.Path, Options{})
		m, err := r.Meta()
		if err != nil {
			t.Fatal(err)
		}
		if len(m.Actors) != 3 || m.WorldSeed != 11 {
			t.Fatalf("got %+v", m)
		}
		if mode == store.AuditZstd {
			whole = m.Actors
			heir := m.Actors[slices.IndexFunc(m.Actors, func(a Actor) bool { return a.Role == "successor" })]
			asher := m.Actors[slices.IndexFunc(m.Actors, func(a Actor) bool { return a.ActorID == "asher" })]
			if heir.FromStep == 0 || heir.InitialRole != "successor" || len(heir.Changes) != 0 || len(heir.Models) != 1 || heir.Models[0].ModelID != "model-of-"+heir.ActorID {
				t.Errorf("the heir is %+v", heir)
			}
			if asher.FromStep != 0 || !reflect.DeepEqual(asher.Changes, []RoleChange{{heir.FromStep, "polity", false}}) || asher.Models[0].FromStep != 1 {
				t.Errorf("asher is %+v", asher)
			}
		} else if !m.Actors[0].RolesInferred || m.Actors[0].InitialRole != whole[0].InitialRole {
			t.Errorf("got %+v", m.Actors)
		}
		for s := range last + 1 {
			st, _, err := r.StateAt(s)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range whole {
				rec, ok := store.NewOverlay(st.Graph).GetActor(a.ActorID)
				got, err := r.ActorRoleAt(s, a.ActorID)
				if ok != (err == nil) || ok && got != rec.Role {
					t.Errorf("step %d: %s is %q, %v", s, a.ActorID, got, err)
				}
			}
		}
		if _, err := r.ActorRoleAt(last+1, "asher"); err == nil {
			t.Error("there is a role after the last step")
		}
		out, err := r.Outcome()
		if err != nil || out != (RunOutcome{Source: "gate", Status: abi.GateEnded, Reason: "the successors know what happened here"}) {
			t.Errorf("got %+v, %v", out, err)
		}
	}
}

// Without deltas and without the versions of a run its last state is still there.
func TestOutcomeUnderSkew(t *testing.T) {
	run := playtest.Record(t, 3, playtest.Duel(t), playtest.Trainers, engine.Options{AuditMode: store.AuditOff, CheckpointEvery: 4})
	last := run.Bots("greedy", 6)
	run.Close()
	r := open(t, run.Path, Options{})
	r.versions[0].EngineVersion = "other"
	if out, err := r.Outcome(); err != nil || out != (RunOutcome{Source: "gate"}) {
		t.Errorf("got %+v, %v", out, err)
	}
	if st, _, err := r.StateAt(last); err != nil || hashOf(st) != st.Row.StateHash {
		t.Error(err)
	}
	if _, _, err := r.StateAt(last - 1); !errors.Is(err, ErrVersion) {
		t.Errorf("got %v", err)
	}
}

func TestRunnerTables(t *testing.T) {
	run := playtest.Record(t, 5, playtest.Duel(t), playtest.Trainers, engine.Options{})
	run.Bots("greedy", 3)
	run.Close()
	db, err := sql.Open("sqlite", run.Path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE runner_telemetry (id INTEGER PRIMARY KEY, step INTEGER, request_id TEXT, actor_id TEXT, runner_kind TEXT,
			requested_model TEXT, responding_model TEXT, prompt_tokens INTEGER, cached_tokens INTEGER, cache_write_tokens INTEGER,
			completion_tokens INTEGER, latency_ms INTEGER, attempt INTEGER, estimated_cost_microusd INTEGER, error_kind TEXT, created_at TEXT);
		CREATE TABLE runner_seats (from_step INTEGER, actor_id TEXT, runner_kind TEXT, requested_model TEXT, params_json TEXT, memory_mode TEXT, prompt_version TEXT);
		INSERT INTO runner_seats VALUES (0, 'p1', 'api', 'm1', '{}', '', '');
		INSERT INTO runner_telemetry VALUES (1, 1, 'a', 'p1', 'api', 'm1', 'm1', 100, 50, 10, 5, 900, 0, 70, NULL, ''),
			(2, 1, 'a', 'p1', 'api', 'm1', 'm1', 100, 50, 10, 5, 900, 1, 30, NULL, ''), (3, 1, 'a', 'p2', 'api', 'm2', 'm2', 1, 0, 0, 1, 1, 0, 5, NULL, ''),
			(4, 1, 'a', 'p2', 'api', 'm2', 'm2', 1, 0, 0, 1, 1, 0, NULL, NULL, '')`)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	m, err := open(t, run.Path, Options{}).Meta()
	if err != nil {
		t.Fatal(err)
	}
	p1, p2 := m.Actors[0], m.Actors[1]
	cost := int64(100)
	if !reflect.DeepEqual(p1.Telemetry, &Telemetry{2, 1, 200, 100, 20, 10, 1800, &cost}) || !reflect.DeepEqual(p1.Seats, []Seat{{0, "api", "m1"}}) {
		t.Errorf("p1 has %+v", p1)
	}
	if p2.Telemetry == nil || p2.Telemetry.CostMicroUSD != nil || p2.Telemetry.Calls != 2 {
		t.Errorf("p2 has %+v", p2.Telemetry)
	}
}

func TestEventsAndCauses(t *testing.T) {
	run := polities(t, engine.Options{})
	last := run.E.Last().Step
	want, err := run.B.Events(0, last)
	if err != nil {
		t.Fatal(err)
	}
	run.Close()
	r := open(t, run.Path, Options{})
	of := map[string]EventRecord{}
	for _, f := range []EventFilter{{0, last, 0, nil}, {2, 5, 0, nil}, {3, 3, 0, nil}, {0, ^uint64(0), 50, nil}, {0, last, 0, []string{"dug", "collapse"}}, {last + 5, last + 9, 0, nil}} {
		var got, sel []store.EventRow
		if err := r.IterEvents(f, func(v EventRecord) error {
			got = append(got, v.EventRow)
			of[v.Event.Type] = v
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, v := range want {
			if v.Step >= f.FromStep && v.Step <= f.ToStep && v.Event.Salience >= f.MinSalience && (f.Types == nil || slices.Contains(f.Types, v.Event.Type)) {
				sel = append(sel, v)
			}
		}
		if !reflect.DeepEqual(got, sel) {
			t.Errorf("%+v: got %d events, want %d", f, len(got), len(sel))
		}
	}

	triggers := func(typ string) []ActionRef {
		t.Helper()
		ev := of[typ]
		got, err := r.TriggeredBy(&ev)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// The verb itself, what a resolver made of two verbs, and what the world did.
	triggers("dug")[0].ActorID = "nobody" // the caller may do as it likes with the answer
	if got := triggers("dug"); len(got) != 1 || got[0].ActorID == "nobody" {
		t.Errorf("dug goes back to %v", got)
	}
	if got := triggers("rationed"); len(got) != 2 || got[0].ActorID != "asher" || got[1].ActorID != "brin" || got[0].RequestID != got[1].RequestID {
		t.Errorf("rationed goes back to %v", got)
	}
	if got := triggers("ruin_formed"); len(got) != 0 {
		t.Errorf("ruin_formed goes back to %v", got)
	}

	g, err := r.CausalSubgraph(of["collapse"].Event.EventID, 3, 3)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, n := range g.Nodes {
		types = append(types, fmt.Sprint(n.Depth, n.Event.Type))
	}
	if !slices.Equal(types, []string{"0collapse", "1ruin_formed", "1successor_arose", "1resettled", "1relic_found", "1relic_found", "1relic_found"}) || len(g.Edges) != 6 {
		t.Errorf("got %v, %v", types, g.Edges)
	}
	if g, err = r.CausalSubgraph(of["rationed"].Event.EventID, 1, 0); err != nil || len(g.Nodes) != 3 || g.Nodes[0].Depth != -1 {
		t.Errorf("got %+v, %v", g, err)
	}
	if _, err := r.CausalSubgraph("ev_none", 1, 1); err == nil {
		t.Error("an event that does not exist has causes")
	}
	if evs, more, err := r.Effects(of["collapse"].Event.EventID, -1); err != nil || !more || len(evs) != 0 {
		t.Errorf("got %v %v %v", evs, more, err)
	}
	if evs, more, err := r.Effects(of["collapse"].Event.EventID, 2); err != nil || !more || len(evs) != 2 || evs[0].Event.Type != "successor_arose" {
		t.Errorf("got %v %v %v", evs, more, err)
	}

	all, err := r.TimelineBuckets(0, ^uint64(0), 1)
	if err != nil || len(all) != 1 || all[0].Steps != last+1 || all[0].Events != uint64(len(want)) || all[0].MaxSalience != 100 || all[0].StepKind != "turn" {
		t.Errorf("got %+v, %v", all, err)
	}
	two, err := r.TimelineBuckets(1, last, 2)
	if err != nil || len(two) != 2 || two[0].FromStep != 1 || two[1].FromStep != two[0].ToStep+1 || two[1].ToStep != last || two[0].ToTime > two[1].FromTime {
		t.Errorf("got %+v, %v", two, err)
	}
	if none, err := r.TimelineBuckets(last+1, last+9, 3); err != nil || none != nil {
		t.Error(none, err)
	}
}

// The index follows a run that goes on, and is shared.
func TestIndexGrows(t *testing.T) {
	run := playtest.Record(t, 3, playtest.Duel(t), playtest.Trainers, engine.Options{RecordViews: true})
	run.Bots("greedy", 3)
	r := open(t, run.Path, Options{})
	if err := r.Refresh(); err != nil {
		t.Fatal(err)
	}
	if r.ix.inMemory() {
		t.Fatal("there is no sidecar")
	}
	// A mark on what is there shows that it is not made anew.
	if _, err := r.ix.db.Exec(`UPDATE steps SET step_kind = 'mark' WHERE step = 1`); err != nil {
		t.Fatal(err)
	}
	last := run.Bots("greedy", 1000)
	if _, _, err := r.StateAt(last); err != nil {
		t.Fatal(err)
	}
	if err := r.Refresh(); err != nil {
		t.Fatal(err)
	}
	b, err := r.TimelineBuckets(0, last, 1000)
	if err != nil || len(b) != int(last)+1 || b[1].StepKind != "mark" {
		t.Fatalf("got %+v, %v", b, err)
	}
	rows, _ := run.B.Events(0, last)
	n := uint64(0)
	for _, b := range b {
		n += b.Events
	}
	if n != uint64(len(rows)) {
		t.Errorf("%d events are counted of %d", n, len(rows))
	}
	run.Close()

	// Another run under the same name gets another index.
	other := playtest.Record(t, 4, playtest.Duel(t), playtest.Trainers, engine.Options{})
	other.Bots("greedy", 5)
	other.Close()
	data, err := os.ReadFile(other.Path)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	os.Remove(run.Path + "-wal") // left behind, as r was still open when the run closed
	if err := os.WriteFile(run.Path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := open(t, run.Path, Options{}).TimelineBuckets(0, 1, 2); err != nil || b[1].StepKind != "turn" {
		t.Error(b, err)
	}
}

func TestIndexIsShared(t *testing.T) {
	run := playtest.Record(t, 3, playtest.Duel(t), playtest.Trainers, engine.Options{})
	var group sync.WaitGroup
	for range 4 {
		r := open(t, run.Path, Options{})
		group.Go(func() {
			for {
				if err := r.Refresh(); err != nil {
					t.Error(err)
					return
				}
				b, err := r.TimelineBuckets(0, ^uint64(0), 1)
				if err != nil {
					t.Error(err)
					return
				}
				if r.ix.inMemory() {
					t.Error("this reader has lost the sidecar")
				}
				if out, err := r.Outcome(); err != nil || out.Status == abi.GateEnded {
					if last := b[0].ToStep; b[0].Steps != last+1 {
						t.Errorf("%d steps are counted up to %d", b[0].Steps, last)
					}
					return
				}
			}
		})
	}
	run.Bots("greedy", 1000)
	group.Wait()
}

func TestIndexInMemory(t *testing.T) {
	run := playtest.Record(t, 3, playtest.Duel(t), playtest.Trainers, engine.Options{})
	last := run.Bots("greedy", 1000)
	run.Close()
	side := run.Path + indexSuffix
	check := func(what string, inMemory bool) {
		t.Helper()
		r := open(t, run.Path, Options{})
		b, err := r.TimelineBuckets(0, last, 1)
		if err != nil || b[0].Steps != last+1 {
			t.Fatalf("%s: got %+v, %v", what, b, err)
		}
		if r.ix.inMemory() != inMemory {
			t.Errorf("%s: in memory is %v", what, !inMemory)
		}
		r.Close()
	}

	if err := os.WriteFile(side, []byte("a file of somebody else, not to be touched"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("foreign file", true)
	if b, _ := os.ReadFile(side); string(b) != "a file of somebody else, not to be touched" {
		t.Error("it was overwritten")
	}
	os.Remove(side)
	db, err := sql.Open("sqlite", side)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE precious (x)`); err != nil {
		t.Fatal(err)
	}
	check("foreign database", true)
	db.Close()
	os.Remove(side)

	check("fresh", false)
	if os.Getuid() != 0 {
		if err := os.Chmod(filepath.Dir(run.Path), 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(filepath.Dir(run.Path), 0o700)
		check("up to date and read-only", false)
		os.Chmod(filepath.Dir(run.Path), 0o700)
		os.Remove(side)
		os.Chmod(filepath.Dir(run.Path), 0o500)
		check("read-only", true)
		os.Chmod(filepath.Dir(run.Path), 0o700)
	}

	// Somebody holds the lock all the time.
	if db, err = sql.Open("sqlite", side); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	check("locked", true)
	c.Close()
}
