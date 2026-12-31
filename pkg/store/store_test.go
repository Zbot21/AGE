package store

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
)

func sv(m map[string]abi.Value) map[string]abi.Value { return m }

func commit(t testing.TB, g *WorldGraph, muts ...abi.Mutation) []Change {
	t.Helper()
	ov := NewOverlay(g)
	if err := ov.Apply(muts); err != nil {
		t.Fatal(err)
	}
	c := ov.Changes()
	ov.Commit()
	return c
}

// ---- golden vectors ----

func TestGoldenVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want struct {
		Records []struct{ Key, Bytes string }
		R0      string `json:"root_no_records_time0"`
		RE      string `json:"root_empty_engine_time0"`
		R5      string `json:"root_world_time5"`
		R6      string `json:"root_world_time6"`
		Ev      string `json:"events_hash"`
		Ev0     string `json:"events_hash_empty"`
	}
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	recs := []any{
		&abi.Entity{ID: "mon_1", Kind: "monster", OwnerRole: "actor:p1", Tags: []string{"active", "fire"}, Props: sv(map[string]abi.Value{
			"hp": abi.Int(9007199254740993), "name": abi.Str("Zoë"), "alive": abi.Bool(true), "held": abi.Null(),
			"stats": abi.Map(map[string]abi.Value{"atk": abi.Int(-5), "b": abi.List(abi.Int(1), abi.Str("two"), abi.Bool(false))}),
			"é":     abi.Int(1), "z": abi.Int(2)})},
		&abi.Entity{ID: "mon_2", Kind: "monster", OwnerRole: "world"},
		&abi.Relation{FromID: "mon_1", RelType: "rival", ToID: "mon_2", Meta: sv(map[string]abi.Value{"since": abi.Int(3)})},
		&abi.Relation{FromID: "mon_2", RelType: "rival", ToID: "mon_1"},
		&abi.ActorRecord{ActorID: "p1", Role: "player", EntityID: "mon_1", Active: true},
		&abi.ActorRecord{ActorID: "p2", Role: "player"},
		&abi.ScheduledEvent{EventID: "sch_1", DueTime: 7, ScheduledSeq: 1, HookName: "shell_expires", TargetEntityID: "mon_1",
			CausedBy: []string{"ev_4", "ev_2"}, Payload: sv(map[string]abi.Value{"turns": abi.Int(2)})},
		&abi.EngineState{ScheduledSeq: 1, AllocSeq: 12, EventSeq: 4, PromptSteps: map[string]uint64{"p2": 2, "p1": 3}},
	}
	for i, r := range recs {
		key, b := EncodeRecord(nil, r)
		if key != want.Records[i].Key || hex.EncodeToString(b) != want.Records[i].Bytes {
			t.Errorf("record %d (%q):\ngot  %x\nwant %s", i, key, b, want.Records[i].Bytes)
		}
	}
	check := func(name string, got Digest, want string) {
		t.Helper()
		if got.String() != want {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
	check("no records", NewWorldHasher().Root(0), want.R0)
	check("empty world", HashWorld(NewWorldGraph()).Root(0), want.RE)
	g := NewWorldGraph()
	for _, r := range recs {
		g.load(r)
	}
	check("world at 5", HashWorld(g).Root(5), want.R5)
	check("world at 6", HashWorld(g).Root(6), want.R6)
	check("events", EventsHash([]abi.Event{
		{EventID: "ev_1", Type: "hit", Visibility: []string{"public"}, Salience: 25, Payload: sv(map[string]abi.Value{"dmg": abi.Int(4)})},
		{EventID: "ev_2", Type: "secret", Visibility: []string{"actor:p1", "role:dm"}, Salience: 100, CausedBy: []string{"ev_1", "ev_0"}},
	}), want.Ev)
	check("no events", EventsHash(nil), want.Ev0)
}

// ---- randomized model check ----

// randomBatch builds a mutation batch that may or may not be valid.
func randomBatch(r *rand.Rand) []abi.Mutation {
	id := func() string { return fmt.Sprintf("e%02d", r.IntN(40)) }
	rel := func() *abi.RelationDelta {
		return &abi.RelationDelta{FromID: id(), RelType: []string{"adj", "own", "ad"}[r.IntN(3)], ToID: id(), Meta: sv(map[string]abi.Value{"w": abi.Int(r.Int64())})}
	}
	n := 1 + r.IntN(4)
	out := make([]abi.Mutation, n)
	for i := range out {
		switch r.IntN(14) {
		case 0, 1, 2:
			out[i] = abi.Mutation{Op: "create", EntityID: id(), Kind: []string{"tile", "unit"}[r.IntN(2)], Tag: "t0"}
		case 3:
			out[i] = abi.Mutation{Op: "delete", EntityID: id()}
		case 4:
			out[i] = abi.Mutation{Op: "set_prop", EntityID: id(), Path: "a.b", Value: abi.Int(r.Int64())}
		case 5:
			out[i] = abi.Mutation{Op: "add", EntityID: id(), Path: "food", AddDelta: r.Int64N(9) - 4}
		case 6:
			out[i] = abi.Mutation{Op: "add_tag", EntityID: id(), Tag: fmt.Sprintf("t%d", r.IntN(3))}
		case 7:
			out[i] = abi.Mutation{Op: "del_tag", EntityID: id(), Tag: fmt.Sprintf("t%d", r.IntN(3))}
		case 8, 9, 10:
			out[i] = abi.Mutation{Op: "link", Relation: rel()}
		case 11:
			out[i] = abi.Mutation{Op: "unlink", Relation: rel()}
		case 12:
			out[i] = abi.Mutation{Op: "schedule_event", Scheduled: &abi.ScheduledEvent{EventID: fmt.Sprintf("s%d", r.IntN(20)), DueTime: r.Uint64N(9), HookName: "h", CausedBy: []string{"ev_b", "ev_a"}[:r.IntN(3)]}}
		case 13:
			out[i] = abi.Mutation{Op: "cancel_event", Scheduled: &abi.ScheduledEvent{EventID: fmt.Sprintf("s%d", r.IntN(20))}}
		}
	}
	return out
}

type dump struct {
	Kinds, Tags map[string][]abi.Entity
	Out, In     map[string][]abi.Relation
	Sched       []abi.ScheduledEvent
	Actors      []abi.ActorRecord
	Engine      abi.EngineState
}

// dumpOf reads everything through the public queries of an overlay.
func dumpOf(o *Overlay) dump {
	d := dump{map[string][]abi.Entity{}, map[string][]abi.Entity{}, map[string][]abi.Relation{}, map[string][]abi.Relation{}, o.ScheduledEvents(), o.Actors(), o.Engine()}
	add := func(m map[string][]abi.Entity, k string, es []*abi.Entity) {
		for _, e := range es {
			m[k] = append(m[k], *e)
		}
	}
	for _, k := range []string{"tile", "unit"} {
		add(d.Kinds, k, o.EntitiesByKind(k))
	}
	for _, k := range []string{"t0", "t1", "t2"} {
		add(d.Tags, k, o.EntitiesByTag(k))
	}
	for i := range 40 {
		id := fmt.Sprintf("e%02d", i)
		for _, rt := range []string{"", "adj", "own", "ad"} {
			d.Out[id+rt], d.In[id+rt] = o.OutEdges(id, rt), o.InEdges(id, rt)
		}
	}
	return d
}

// naiveDump derives the same answers by scanning and sorting raw records.
func naiveDump(g *WorldGraph) dump {
	d := dump{map[string][]abi.Entity{}, map[string][]abi.Entity{}, map[string][]abi.Relation{}, map[string][]abi.Relation{}, nil, nil, g.Engine()}
	for i := range 40 {
		id := fmt.Sprintf("e%02d", i)
		for _, rt := range []string{"", "adj", "own", "ad"} {
			d.Out[id+rt], d.In[id+rt] = []abi.Relation{}, []abi.Relation{}
		}
	}
	g.Records(func(rec any) {
		switch r := rec.(type) {
		case *abi.Entity:
			d.Kinds[r.Kind] = append(d.Kinds[r.Kind], *r)
			for _, t := range r.Tags {
				d.Tags[t] = append(d.Tags[t], *r)
			}
		case *abi.Relation:
			for _, rt := range []string{"", r.RelType} {
				d.Out[r.FromID+rt] = append(d.Out[r.FromID+rt], *r)
				d.In[r.ToID+rt] = append(d.In[r.ToID+rt], *r)
			}
		case *abi.ScheduledEvent:
			d.Sched = append(d.Sched, *r)
		}
	})
	d.Actors = []abi.ActorRecord{}
	byRel := func(key func(r abi.Relation) string) func(a, b abi.Relation) int {
		return func(a, b abi.Relation) int {
			if key(a) < key(b) {
				return -1
			}
			return 1
		}
	}
	for _, rs := range d.Out {
		slices.SortFunc(rs, byRel(func(r abi.Relation) string { return r.RelType + "\x00" + r.ToID }))
	}
	for _, rs := range d.In {
		slices.SortFunc(rs, byRel(func(r abi.Relation) string { return r.RelType + "\x00" + r.FromID }))
	}
	return d
}

// TestOverlayModel drives random batches with random rollbacks and checks that
// queries, rollback, commit, and the incremental hash all agree with a naive
// recomputation.
func TestOverlayModel(t *testing.T) {
	for seed := range uint64(30) {
		r := rand.New(rand.NewPCG(seed, 1))
		g := NewWorldGraph()
		h := HashWorld(g)
		for step := range 60 {
			ov := NewOverlay(g)
			if r.IntN(3) == 0 {
				ov.PopScheduled()
			}
			for range 1 + r.IntN(6) {
				before := dumpOf(ov)
				sp := ov.Savepoint()
				err := ov.Apply(randomBatch(r))
				if err != nil || r.IntN(4) == 0 {
					if err != nil && !reflect.DeepEqual(dumpOf(ov), before) {
						t.Fatalf("seed %d step %d: failed batch left changes", seed, step)
					}
					ov.Rollback(sp)
					if got := dumpOf(ov); !reflect.DeepEqual(got, before) {
						t.Fatalf("seed %d step %d: rollback:\ngot  %+v\nwant %+v", seed, step, got, before)
					}
				}
			}
			staged := dumpOf(ov)
			h.Update(ov.Changes())
			ov.Commit()
			if got := dumpOf(NewOverlay(g)); !reflect.DeepEqual(got, staged) {
				t.Fatalf("seed %d step %d: commit changed the visible state", seed, step)
			}
			if want := naiveDump(g); !reflect.DeepEqual(staged, want) {
				t.Fatalf("seed %d step %d: indexes disagree with a scan:\ngot  %+v\nwant %+v", seed, step, staged, want)
			}
			if h.Root(uint64(step)) != HashWorld(g).Root(uint64(step)) {
				t.Fatalf("seed %d step %d: incremental hash differs from full recomputation", seed, step)
			}
		}
	}
}

func TestInsertionOrderIndependence(t *testing.T) {
	var muts []abi.Mutation
	for i := range 700 { // more than one index chunk
		muts = append(muts, abi.Mutation{Op: "create", EntityID: fmt.Sprintf("n%d", i), Kind: "tile", Tag: "x"})
	}
	var links []abi.Mutation
	for i := range 700 {
		links = append(links, abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: "n0", RelType: "adj", ToID: fmt.Sprintf("n%d", i)}})
	}
	var root Digest
	for run := range 5 {
		r := rand.New(rand.NewPCG(uint64(run), 2))
		r.Shuffle(len(muts), func(i, j int) { muts[i], muts[j] = muts[j], muts[i] })
		r.Shuffle(len(links), func(i, j int) { links[i], links[j] = links[j], links[i] })
		g := NewWorldGraph()
		commit(t, g, append(slices.Clone(muts), links...)...)
		o := NewOverlay(g)
		for _, es := range [][]*abi.Entity{o.EntitiesByKind("tile"), o.EntitiesByTag("x")} {
			if len(es) != 700 || !slices.IsSortedFunc(es, func(a, b *abi.Entity) int { return cmpStr(a.ID, b.ID) }) {
				t.Fatal("entity query is not sorted")
			}
		}
		if es := o.OutEdges("n0", "adj"); len(es) != 700 || !slices.IsSortedFunc(es, func(a, b abi.Relation) int { return cmpStr(a.ToID, b.ToID) }) {
			t.Fatal("edge query is not sorted")
		}
		commit(t, g, func() (back []abi.Mutation) {
			for _, l := range links {
				back = append(back, abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: l.Relation.ToID, RelType: "back", ToID: "n0"}})
			}
			return back
		}()...)
		if es := NewOverlay(g).InEdges("n0", "back"); len(es) != 700 || !slices.IsSortedFunc(es, func(a, b abi.Relation) int { return cmpStr(a.FromID, b.FromID) }) {
			t.Fatal("reverse edge query is not sorted")
		}
		got := HashWorld(g).Root(0)
		if run > 0 && got != root {
			t.Fatal("state hash depends on insertion order")
		}
		root = got
	}
}

func cmpStr(a, b string) int {
	if a < b {
		return -1
	} else if a > b {
		return 1
	}
	return 0
}

func TestCommittedRecordsAreImmutable(t *testing.T) {
	g := NewWorldGraph()
	commit(t, g, abi.Mutation{Op: "create", EntityID: "a", Kind: "k", Value: abi.Map(map[string]abi.Value{"m": abi.Map(map[string]abi.Value{"x": abi.Int(1)})})})
	old, _ := NewOverlay(g).GetEntity("a")
	commit(t, g,
		abi.Mutation{Op: "set_prop", EntityID: "a", Path: "m.x", Value: abi.Int(2)},
		abi.Mutation{Op: "add_tag", EntityID: "a", Tag: "t"})
	if old.Props["m"].Map["x"].Int64 != 1 || len(old.Tags) != 0 {
		t.Fatalf("a committed record changed under a reader: %+v", old)
	}
}

func TestMutationErrors(t *testing.T) {
	g := NewWorldGraph()
	commit(t, g,
		abi.Mutation{Op: "create", EntityID: "a", Kind: "k", Value: abi.Map(map[string]abi.Value{"s": abi.Str("x"), "max": abi.Int(1<<63 - 1)})},
		abi.Mutation{Op: "spawn_actor", Actor: &abi.ActorRecord{ActorID: "p", Role: "player"}})
	for name, m := range map[string]abi.Mutation{
		"unknown op":        {Op: "nope"},
		"duplicate create":  {Op: "create", EntityID: "a", Kind: "k"},
		"missing entity":    {Op: "set_prop", EntityID: "b", Path: "x"},
		"empty path":        {Op: "set_prop", EntityID: "a"},
		"empty segment":     {Op: "set_prop", EntityID: "a", Path: "x..y"},
		"path through str":  {Op: "set_prop", EntityID: "a", Path: "s.y"},
		"add to string":     {Op: "add", EntityID: "a", Path: "s", AddDelta: 1},
		"add overflow":      {Op: "add", EntityID: "a", Path: "max", AddDelta: 1},
		"dangling link":     {Op: "link", Relation: &abi.RelationDelta{FromID: "a", RelType: "r", ToID: "b"}},
		"nil relation":      {Op: "link"},
		"missing unlink":    {Op: "unlink", Relation: &abi.RelationDelta{FromID: "a", RelType: "r", ToID: "a"}},
		"nul in id":         {Op: "create", EntityID: "a\x00b", Kind: "k"},
		"double spawn":      {Op: "spawn_actor", Actor: &abi.ActorRecord{ActorID: "p", Role: "player"}},
		"retire missing":    {Op: "retire_actor", Actor: &abi.ActorRecord{ActorID: "q"}},
		"cancel missing":    {Op: "cancel_event", Scheduled: &abi.ScheduledEvent{EventID: "s"}},
		"schedule no hook":  {Op: "schedule_event", Scheduled: &abi.ScheduledEvent{}},
		"bad value in prop": {Op: "set_prop", EntityID: "a", Path: "x", Value: abi.Str("\xff")},
	} {
		ov := NewOverlay(g)
		if err := ov.Apply([]abi.Mutation{{Op: "add", EntityID: "a", Path: "n", AddDelta: 1}, m}); err == nil {
			t.Errorf("%s: accepted", name)
		} else if d := ov.Dirty(); len(d.EntityIDs)+len(d.RelationKeys)+len(d.ActorIDs) != 0 {
			t.Errorf("%s: left %v dirty", name, d)
		}
	}
}

// ---- persistence ----

func TestSQLiteReloadMatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.sqlite")
	db, err := CreateSQLite(path, Meta{WorldSeed: 1<<64 - 1}, SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(7, 7))
	g := NewWorldGraph()
	h := HashWorld(g)
	var row StepRow
	for step := range uint64(150) {
		ov := NewOverlay(g)
		for range 5 {
			ov.Apply(randomBatch(r))
		}
		ov.AllocID("x")
		eng := ov.Engine()
		eng.PromptSteps = map[string]uint64{"p": step}
		ov.SetEngine(eng)
		changes := ov.Changes()
		h.Update(changes)
		row = StepRow{Step: step, Time: step * 2, StepKind: "turn", StateHash: h.Root(step * 2)}
		if err := db.Write(&Commit{Step: &row, Changes: changes, PromptVerbs: map[string][]string{"p": {"go"}}}); err != nil {
			t.Fatal(err)
		}
		ov.Commit()
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = OpenSQLite(path, SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st, err := db.LoadState() // also checks the state hash
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dumpOf(NewOverlay(st.Graph)), dumpOf(NewOverlay(g))) || st.Row != row || st.PromptVerbs["p"][0] != "go" {
		t.Fatal("reloaded state differs")
	}
	if m, err := db.Meta(); err != nil || m.WorldSeed != 1<<64-1 || m.HashVersion != "AGE_MERKLE16_V1" || m.CreatedAt == "" || m.RunID == "" || m.ParentRunID != "" || m.ForkStep != nil {
		t.Fatalf("meta: %+v %v", m, err)
	}
	// Beat-sheet and cause lookups must be served by indexes.
	for q, index := range map[string]string{
		`SELECT * FROM chronicle_events WHERE salience >= 70 ORDER BY salience DESC, step`: "chronicle_events_salience",
		`SELECT seq FROM chronicle_events WHERE event_id = 'x'`:                            "sqlite_autoindex_chronicle_events_1",
	} {
		plan, err := query(db, func(r *sql.Rows) (s string, err error) { var x int; return s, r.Scan(&x, &x, &x, &s) }, "EXPLAIN QUERY PLAN "+q)
		if err != nil || len(plan) != 1 || !strings.Contains(plan[0], index) {
			t.Errorf("%s: plan %q %v", q, plan, err)
		}
	}
	var mode string
	if err := db.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode %q %v", mode, err)
	}

	blob, err := EncodeSnapshot(g, st.PromptVerbs)
	if err != nil {
		t.Fatal(err)
	}
	g2, _, err := DecodeSnapshot(blob)
	if err != nil || HashWorld(g2).Root(1) != HashWorld(g).Root(1) {
		t.Fatalf("snapshot round trip: %v", err)
	}
	if _, _, err := DecodeSnapshot(blob[:len(blob)/2]); err == nil {
		t.Fatal("truncated snapshot accepted")
	}
}

func TestRequestFilterSurvivesReopenAndCrash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.sqlite")
	db, err := CreateSQLite(path, Meta{}, SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	row := func(n uint64) *Commit {
		return &Commit{Inputs: []InputRow{{ArrivalSeq: n, RequestID: fmt.Sprint("r", n), ActorID: "p", Kind: KindAction, Status: StatusCommitted, Result: []byte(`{}`)}}}
	}
	find := func(n uint64) bool {
		t.Helper()
		_, ok, err := db.FindRequest("p", fmt.Sprint("r", n))
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	db.Write(row(1))
	db.Close()
	if db, err = OpenSQLite(path, SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	db.Write(row(2))
	db.db.Close() // crash: the filter is not saved again
	if db, err = OpenSQLite(path, SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !find(1) || !find(2) || find(3) {
		t.Fatal("request lookup is wrong after reopening")
	}
}

// Counters live in M:engine, not in the queue: draining the queue and reloading
// must neither reuse an ID nor change the hash.
func TestEmptyQueueKeepsCounters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.sqlite")
	db, err := CreateSQLite(path, Meta{}, SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	g := NewWorldGraph()
	h := HashWorld(g)
	write := func(step uint64, ov *Overlay) Digest {
		t.Helper()
		c := ov.Changes()
		h.Update(c)
		root := h.Root(step)
		if err := db.Write(&Commit{Step: &StepRow{Step: step, Time: step, StateHash: root}, Changes: c}); err != nil {
			t.Fatal(err)
		}
		ov.Commit()
		return root
	}
	ov := NewOverlay(g)
	ev := abi.Mutation{Op: "schedule_event", Scheduled: &abi.ScheduledEvent{HookName: "h"}}
	if err := ov.Apply([]abi.Mutation{ev, ev, ev}); err != nil {
		t.Fatal(err)
	}
	ov.AllocID("x")
	ov.NextEventID()
	write(0, ov)
	ov = NewOverlay(g)
	for ov.PopScheduled() != nil {
	}
	root := write(1, ov)
	db.Close()

	if db, err = OpenSQLite(path, SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st, err := db.LoadState()
	if err != nil || HashWorld(st.Graph).Root(1) != root {
		t.Fatalf("reload: %v", err)
	}
	ov = NewOverlay(st.Graph)
	if _, ok := ov.NextScheduledTime(); ok {
		t.Fatal("queue is not empty")
	}
	if err := ov.Apply([]abi.Mutation{ev}); err != nil {
		t.Fatal(err)
	}
	if s, x, e := ov.PeekScheduled().EventID, ov.AllocID("x"), ov.NextEventID(); s != "sch_4" || x != "x_2" || e != "ev_2" {
		t.Fatalf("counters restarted: %s %s %s", s, x, e)
	}
}

// Popping an event can be undone like any other change.
func TestRollbackOfPoppedEvents(t *testing.T) {
	ev := func(id string, due uint64) abi.Mutation {
		return abi.Mutation{Op: "schedule_event", Scheduled: &abi.ScheduledEvent{EventID: id, DueTime: due, HookName: "h"}}
	}
	base := NewOverlay(NewWorldGraph())
	if err := base.Apply([]abi.Mutation{ev("a", 1), ev("b", 2), ev("c", 3)}); err != nil {
		t.Fatal(err)
	}
	base.Commit()
	o := NewOverlay(base.base)
	o.PopScheduled()
	sp := o.Savepoint()
	for range 2 {
		if err := o.Apply([]abi.Mutation{ev("n", 2)}); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"b", "n", "c"} {
			if got := o.PopScheduled(); got == nil || got.EventID != want {
				t.Fatalf("popped %+v, want %s", got, want)
			}
		}
		if o.PeekScheduled() != nil {
			t.Fatal("the queue is not empty")
		}
		o.Rollback(sp)
	}
	if evs := o.ScheduledEvents(); len(evs) != 2 || evs[0].EventID != "b" {
		t.Errorf("after the rollback: %+v", evs)
	}
}
