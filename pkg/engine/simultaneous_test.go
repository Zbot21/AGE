package engine

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

var four = []abi.ActorRecord{{ActorID: "a", Role: "player"}, {ActorID: "b", Role: "player"}, {ActorID: "c", Role: "player"}, {ActorID: "d", Role: "player"}}

// melee is a cartridge whose actors all act at once, each with the mutations that
// moves holds for it. The world has the entities "pot" with n = 10, and "x", "y".
type melee struct {
	*mock
	moves map[string][]abi.Mutation
}

func newMelee(policy string) *melee {
	m := &melee{moves: map[string][]abi.Mutation{}}
	m.mock = &mock{
		manifest: abi.CartridgeManifest{InitHook: "init", ExecMode: abi.ExecSimultaneous, ConflictPolicy: policy, Hooks: []string{"boom"}},
		verbs:    []abi.VerbSpec{{Name: "go"}},
		gate:     awaitAll(4, []string{"go"}, "a", "b", "c", "d"),
		hook: func(string, abi.ExecInput) (abi.ExecOutput, error) {
			return out(create("pot", "pot", props{"n": abi.Int(10)}, ""), create("x", "thing", nil, ""), create("y", "thing", nil, ""),
				abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: "x", RelType: "near", ToID: "y"}})
		},
		verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
			ev := in.World.(abi.IDAllocator).NextEventID()
			return abi.ExecOutput{Mutations: m.moves[in.ActorID], Events: []abi.Event{{EventID: ev, Type: "went", Visibility: []string{"public"}, Payload: props{"by": abi.Str(in.ActorID)}}}}, nil
		},
	}
	return m
}

// round has all four act, and returns what became of each: "committed" or the
// code of the refusal.
func round(t *testing.T, e *Engine) string {
	t.Helper()
	at := e.Last().Step
	var reqs []abi.ActionRequest
	for _, a := range four {
		reqs = append(reqs, act(a.ActorID, fmt.Sprint("r", at), "go", at, nil))
	}
	res, err := e.SubmitAndRun(reqs...)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range res {
		if r.Step != at+1 {
			t.Errorf("settled at step %d, want %d", r.Step, at+1)
		}
		if r.Status == store.StatusCommitted {
			r.Code = r.Status
		}
		got = append(got, r.Code)
	}
	return strings.Join(got, " ")
}

// told returns the events of the last step, as type:actor.
func told(t *testing.T, e *Engine) []string {
	t.Helper()
	at := e.Last().Step
	rows, err := e.backend.Events(at, at)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ids := map[string]bool{}
	for _, r := range rows {
		who := r.Event.Payload["by"].String
		if r.Event.Type != "went" && who == "" {
			who = strings.Join(r.Event.Visibility, ",")
		}
		out = append(out, r.Event.Type+":"+who)
		if ids[r.Event.EventID] {
			t.Errorf("event ID %s was given out twice", r.Event.EventID)
		}
		ids[r.Event.EventID] = true
	}
	return out
}

func lock(m abi.Mutation, key string) abi.Mutation {
	m.LockKey = key
	return m
}

func TestSimultaneousPolicies(t *testing.T) {
	const ok, no = "committed", "action_conflict"
	del := abi.Mutation{Op: "delete", EntityID: "x"}
	unlink := abi.Mutation{Op: "unlink", Relation: &abi.RelationDelta{FromID: "x", RelType: "near", ToID: "y"}}
	type moves = map[string][]abi.Mutation
	for _, tc := range []struct {
		name          string
		moves         moves
		first, reject []string
		pot           [2]int64 // under each policy
	}{
		{"add accumulates", moves{"a": {add("pot", "n", 1)}, "b": {add("pot", "n", 2)}, "c": {add("pot", "n", 4)}, "d": {add("pot", "n", -8)}},
			[]string{ok, ok, ok, ok}, []string{ok, ok, ok, ok}, [2]int64{9, 9}},
		{"write_write", moves{"a": {add("pot", "n", 1)}, "b": {set("x", "p", abi.Int(1)), add("pot", "n", 2)}, "c": {set("x", "p", abi.Int(2)), add("pot", "n", 4)}, "d": {set("x", "q", abi.Int(3))}},
			[]string{ok, ok, no, ok}, []string{ok, no, no, ok}, [2]int64{13, 11}}, // the whole batch goes, with its add
		{"delete_modify", moves{"a": {set("x", "p", abi.Int(1))}, "b": {del, add("pot", "n", 2)}, "c": {add("x", "q", 1)}, "d": {add("pot", "n", 8)}},
			[]string{ok, no, ok, ok}, []string{no, no, no, ok}, [2]int64{18, 18}},
		{"deleted by the first", moves{"b": {del}, "c": {unlink}, "d": {set("y", "p", abi.Int(1))}}, []string{ok, ok, no, ok}, []string{ok, no, no, ok}, [2]int64{10, 10}},
		{"lock_contention", moves{"a": {lock(add("pot", "n", 1), "k")}, "b": {lock(add("pot", "n", 2), "k")}, "c": {add("pot", "n", 4)}, "d": {lock(add("pot", "n", 8), "k")}},
			[]string{ok, no, ok, no}, []string{no, no, ok, no}, [2]int64{15, 14}},
	} {
		for i, policy := range []string{"", "builtin:reject_all"} {
			m := newMelee(policy)
			m.moves = tc.moves
			e := start(t, m.mock, four, Options{})
			want := [][]string{tc.first, tc.reject}[i]
			if got := round(t, e); got != strings.Join(want, " ") {
				t.Errorf("%s, policy %q: %s, want %v", tc.name, policy, got, want)
			}
			if n := num(peek(e), "pot", "n"); n != tc.pot[i] {
				t.Errorf("%s, policy %q: pot has %d, want %d", tc.name, policy, n, tc.pot[i])
			}
			// Everybody hears of what happened, and only the loser of what did not.
			var heard []string
			for j, r := range want {
				if r == ok {
					heard = append(heard, "went:"+four[j].ActorID)
				} else {
					heard = append(heard, "action_conflict:actor:"+four[j].ActorID+",role:dm")
				}
			}
			if got := told(t, e); !slices.Equal(got, heard) {
				t.Errorf("%s, policy %q: events %v, want %v", tc.name, policy, got, heard)
			}
		}
	}
}

// Priority is the order of ArbitrateIntents, not of arrival, and nobody's dice
// depend on it.
func TestSimultaneousPriorityAndSeeds(t *testing.T) {
	seeds := []map[string]uint64{{}, {}}
	for i, reverse := range []bool{false, true} {
		m := newMelee("")
		m.arbitrate = func(in abi.ArbitrateInput) (abi.ArbitrateOutput, error) {
			reqs := slices.Clone(in.Requests)
			if reverse {
				slices.Reverse(reqs)
			}
			return abi.ArbitrateOutput{OrderedRequests: reqs}, nil
		}
		m.verb = func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
			seeds[i][in.ActorID] = in.Seed
			return out(set("pot", "owner", abi.Str(in.ActorID)))
		}
		e := start(t, m.mock, four, Options{})
		got := round(t, e)
		owner := peekEntity(e, "pot").Props["owner"].String
		if want := []string{"committed action_conflict action_conflict action_conflict a", "action_conflict action_conflict action_conflict committed d"}[i]; got+" "+owner != want {
			t.Errorf("%s %s, want %s", got, owner, want)
		}
	}
	if !reflect.DeepEqual(seeds[0], seeds[1]) || len(seeds[0]) != 4 {
		t.Errorf("seeds depend on the order: %v", seeds)
	}
}

func peekEntity(e *Engine, id string) *abi.Entity {
	x, _ := peek(e).GetEntity(id)
	return x
}

// A verb that fails takes only its own batch with it. All of them see the world
// as the events due in this step left it.
func TestSimultaneousCrash(t *testing.T) {
	m := newMelee("")
	inner := m.verb
	m.canUse = func(actor, _ string, w abi.WorldReadOnly) (bool, error) {
		return actor != "c" || num(w, "pot", "n") < 11, nil // c could, until the event below
	}
	base := m.hook
	m.hook = func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
		if name == "boom" {
			return out(add("pot", "n", 100))
		}
		o, err := base(name, in)
		o.Mutations = append(o.Mutations, schedule("", 1, "boom"))
		return o, err
	}
	m.verb = func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
		in.World.(abi.IDAllocator).AllocID("x")
		if n := num(in.World, "pot", "n"); n != 110 {
			t.Errorf("%s sees %d in the pot", in.ActorID, n)
		}
		switch in.ActorID {
		case "a":
			panic("secret")
		case "b":
			return out(add("pot", "n", 1), abi.Mutation{Op: "add", EntityID: "nowhere", Path: "n"})
		}
		return inner(name, in)
	}
	m.moves = map[string][]abi.Mutation{"c": {add("pot", "n", 1)}, "d": {add("pot", "n", 2)}}
	e := start(t, m.mock, four, Options{})
	if got := round(t, e); got != "script_error script_error action_fizzled committed" || num(peek(e), "pot", "n") != 112 {
		t.Errorf("%s, pot %d", got, num(peek(e), "pot", "n"))
	}
	if n := e.graph.Engine().AllocSeq; n != 1 { // IDs of the crashed batches were given back
		t.Errorf("%d IDs were allocated", n)
	}
	rows, _ := e.backend.Audit(1, 1)
	if i := slices.IndexFunc(rows, func(r store.AuditRow) bool { return r.Kind == "script_error" && strings.Contains(r.Detail, "secret") }); i < 0 || rows[i].ActorID != "a" {
		t.Errorf("audit log: %+v", rows)
	}
}

// Two actors may use the same request_id; the resolver still tells them apart.
func TestBatchIDs(t *testing.T) {
	m := newMelee("script:x")
	var seen []string
	m.moves = map[string][]abi.Mutation{"a": {lock(add("pot", "n", 1), "k")}, "b": {lock(add("pot", "n", 1), "k")}}
	m.resolve = func(in abi.ConflictInput) (abi.ConflictOutput, error) {
		for i, b := range in.Batches {
			seen = append(seen, b.BatchID)
			if b.Priority != i || b.Source != "verb" || b.Verb != "go" || len(b.Events) != 1 {
				t.Errorf("batch %d: %+v", i, b)
			}
		}
		return abi.ConflictOutput{AcceptedBatchIDs: in.Conflicts[0].BatchIDs}, nil
	}
	e := start(t, m.mock, four, Options{})
	if got := round(t, e); got != "committed committed committed committed" { // round gives everybody the same request_id
		t.Error(got)
	}
	want := []string{RequestRef("a", "r0"), RequestRef("b", "r0"), RequestRef("c", "r0"), RequestRef("d", "r0")}
	if !slices.Equal(seen, want) {
		t.Errorf("batch IDs %q", seen)
	}
}

// ration shares out what is left in the pot in proportion to what was asked.
func ration(in abi.ConflictInput) (abi.ConflictOutput, error) {
	pot, _ := in.World.GetEntity("pot")
	left, asked := pot.Props["n"].Int64, int64(0)
	o := abi.ConflictOutput{AcceptedBatchIDs: in.Conflicts[0].BatchIDs}
	for _, b := range in.Batches {
		if len(b.Mutations) > 0 {
			asked += -b.Mutations[0].AddDelta
		}
	}
	if asked <= left {
		return o, nil
	}
	for _, b := range in.Batches {
		if len(b.Mutations) > 0 {
			want := -b.Mutations[0].AddDelta
			o.Mutations = append(o.Mutations, add("pot", "n", want-left*want/asked), add("pot", "got_"+b.ActorID, left*want/asked))
		}
	}
	o.Events = []abi.Event{{Type: "rationed", Visibility: []string{"public"}, CausedBy: []string{in.Batches[0].Events[0].EventID}}}
	return o, nil
}

func TestResolveConflicts(t *testing.T) {
	m := newMelee("script:ration")
	m.moves = map[string][]abi.Mutation{"a": {lock(add("pot", "n", -12), "pot")}, "c": {lock(add("pot", "n", -4), "pot")}}
	m.resolve = ration
	m.validate = func(w abi.WorldReadOnly, _ abi.DirtySet) (bool, string, error) {
		return num(w, "pot", "n") >= 0, "overdrawn", nil
	}
	e := start(t, m.mock, four, Options{})
	if got := round(t, e); got != "committed committed committed committed" {
		t.Fatal(got)
	}
	if n, a, c := num(peek(e), "pot", "n"), num(peek(e), "pot", "got_a"), num(peek(e), "pot", "got_c"); n != 1 || a != 7 || c != 2 {
		t.Errorf("pot %d, a got %d, c got %d", n, a, c)
	}
	if got := told(t, e); !slices.Equal(got, []string{"went:a", "went:b", "went:c", "went:d", "rationed:public"}) {
		t.Errorf("events %v", got)
	}

	for name, answer := range map[string]func(in abi.ConflictInput) (abi.ConflictOutput, error){
		"undecided batch": func(abi.ConflictInput) (abi.ConflictOutput, error) { return abi.ConflictOutput{}, nil },
		"unknown batch": func(in abi.ConflictInput) (abi.ConflictOutput, error) {
			return abi.ConflictOutput{AcceptedBatchIDs: append([]string{"zz"}, in.Conflicts[0].BatchIDs...)}, nil
		},
		"half a batch": func(in abi.ConflictInput) (abi.ConflictOutput, error) {
			return abi.ConflictOutput{AcceptedBatchIDs: in.Conflicts[0].BatchIDs, DroppedBatchIDs: in.Conflicts[0].BatchIDs[:1]}, nil
		},
		"bad mutation": func(in abi.ConflictInput) (abi.ConflictOutput, error) {
			return abi.ConflictOutput{AcceptedBatchIDs: in.Conflicts[0].BatchIDs, Mutations: []abi.Mutation{add("nowhere", "n", 1)}}, nil
		},
		"bad event": func(in abi.ConflictInput) (abi.ConflictOutput, error) {
			return abi.ConflictOutput{AcceptedBatchIDs: in.Conflicts[0].BatchIDs, Events: []abi.Event{{EventID: "ev_1", Type: "x"}}}, nil
		},
		"panic": func(abi.ConflictInput) (abi.ConflictOutput, error) { panic("oops") },
	} {
		m.resolve = answer
		e := start(t, m.mock, four, Options{})
		before := e.Last()
		_, err := e.SubmitAndRun(act("a", "1", "go", 0, nil), act("b", "2", "go", 0, nil), act("c", "3", "go", 0, nil), act("d", "4", "go", 0, nil))
		if wantHalt(t, err, "ResolveConflicts"); e.Last() != before {
			t.Errorf("%s: %+v", name, e.Last())
		}
	}
}

// When the merged world is unsound, whole batches go, the lowest priority first,
// and conflicts are settled again each time.
func TestSimultaneousRollback(t *testing.T) {
	sound := func(w abi.WorldReadOnly, _ abi.DirtySet) (bool, string, error) {
		if num(w, "pot", "n") < 0 {
			return false, "the pot is overdrawn", nil
		}
		return true, "", nil
	}
	const ok, bad, no = "committed", "invariant_violation", "action_conflict"
	take := func(n int64) abi.Mutation { return add("pot", "n", -n) }
	p := func(who string) abi.Mutation { return set("x", "p", abi.Str(who)) }
	for name, tc := range map[string]struct {
		moves map[string][]abi.Mutation
		want  []string
		pot   int64
	}{
		"last one goes":          {map[string][]abi.Mutation{"a": {take(4)}, "b": {take(4)}, "d": {take(4)}}, []string{ok, ok, ok, bad}, 2},
		"from the lowest upward": {map[string][]abi.Mutation{"a": {take(4)}, "b": {take(7)}, "c": {take(1)}}, []string{ok, bad, bad, bad}, 6},
		"even the first":         {map[string][]abi.Mutation{"a": {take(11)}}, []string{bad, bad, bad, bad}, 10},
		"a loser gets a second chance": {map[string][]abi.Mutation{"a": {take(4)}, "b": {p("b"), take(9)}, "c": {p("c")}},
			[]string{ok, bad, ok, bad}, 6}, // d goes first, then b, and c no longer conflicts with anybody
		"a loser stays one": {map[string][]abi.Mutation{"a": {take(4), p("a")}, "b": {p("b")}, "d": {take(9)}}, []string{ok, no, ok, bad}, 6},
	} {
		m := newMelee("")
		m.moves, m.validate = tc.moves, sound
		e := start(t, m.mock, four, Options{})
		if got := round(t, e); got != strings.Join(tc.want, " ") || num(peek(e), "pot", "n") != tc.pot {
			t.Errorf("%s: %s with %d left, want %v with %d", name, got, num(peek(e), "pot", "n"), tc.want, tc.pot)
		}
		var heard []string
		for i, r := range tc.want {
			if r == ok {
				heard = append(heard, "went:"+four[i].ActorID)
			} else {
				heard = append(heard, r+":actor:"+four[i].ActorID+",role:dm")
			}
		}
		if got := told(t, e); !slices.Equal(got, heard) {
			t.Errorf("%s: events %v, want %v", name, got, heard)
		}
	}
}

// The limit on events that fire in the step that scheduled them is for one attempt,
// not for all of them together.
func TestSimultaneousRollbackOfSameStepEvents(t *testing.T) {
	m := newMelee("")
	m.manifest.OnStepEnd = []abi.HookSpec{{Name: "end"}}
	m.moves = map[string][]abi.Mutation{"a": {add("pot", "n", -4)}, "b": {add("pot", "n", -4)}, "c": {add("pot", "n", -4)}, "d": {add("pot", "n", -4)}}
	start0 := m.hook
	m.hook = func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
		switch name {
		case "end":
			var ms []abi.Mutation
			for range 600 {
				ms = append(ms, schedule("", in.Time, "boom"))
			}
			return out(ms...)
		case "boom":
			return out(add("x", "booms", 1))
		}
		return start0(name, in)
	}
	m.validate = func(w abi.WorldReadOnly, _ abi.DirtySet) (bool, string, error) {
		return num(w, "pot", "n") >= 0 || num(w, "x", "booms") == 0, "the pot is overdrawn", nil // noticed only at the end
	}
	e := start(t, m.mock, four, Options{})
	if got := round(t, e); got != "committed committed invariant_violation invariant_violation" || num(peek(e), "x", "booms") != 600 {
		t.Errorf("%s, %d events fired", got, num(peek(e), "x", "booms"))
	}
}

// Batches that are fine alone may not fit together although nothing conflicts:
// the one that does not go in on top of the others is dropped.
func TestSimultaneousMisfit(t *testing.T) {
	m := newMelee("")
	m.moves = map[string][]abi.Mutation{"a": {add("pot", "n", math.MaxInt64-10)}, "b": {add("pot", "n", 1), add("x", "seen", 1)}, "c": {add("x", "seen", 1)}}
	e := start(t, m.mock, four, Options{})
	if got := round(t, e); got != "committed action_conflict committed committed" || num(peek(e), "pot", "n") != math.MaxInt64 || num(peek(e), "x", "seen") != 1 {
		t.Errorf("%s: %+v", got, peekEntity(e, "pot"))
	}
}

// The end-of-step hooks run on the merged world. If what they make of it is
// unsound, actions go until it is not; with none left, the run halts.
func TestSimultaneousHooks(t *testing.T) {
	setup := func(tax int64) (*melee, *int) {
		m := newMelee("")
		calls := new(int)
		m.moves = map[string][]abi.Mutation{"a": {add("pot", "n", -4)}, "b": {add("pot", "n", -4)}}
		m.manifest.OnStepEnd = []abi.HookSpec{{Name: "tax"}}
		init := m.hook
		m.hook = func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			switch name {
			case "tax": // through an event that is due at once
				*calls++
				return out(schedule("", in.Time, "boom"), schedule("", in.Time+5, "boom"))
			case "boom":
				return abi.ExecOutput{Mutations: []abi.Mutation{add("pot", "n", -tax)}, Events: []abi.Event{{Type: "boom", Visibility: []string{"public"}}}}, nil
			}
			return init(name, in)
		}
		m.validate = func(w abi.WorldReadOnly, _ abi.DirtySet) (bool, string, error) {
			return num(w, "pot", "n") >= 0, "overdrawn", nil
		}
		return m, calls
	}
	m, calls := setup(3)
	e := start(t, m.mock, four, Options{})
	if got := round(t, e); got != "committed invariant_violation invariant_violation invariant_violation" || num(peek(e), "pot", "n") != 3 || *calls != 4 {
		t.Errorf("%s, pot %d, %d calls", got, num(peek(e), "pot", "n"), *calls)
	}
	if got := told(t, e); len(got) != 5 || got[4] != "boom:public" {
		t.Errorf("events %v", got)
	}
	if evs := peek(e).ScheduledEvents(); len(evs) != 1 || evs[0].ScheduledSeq != 2 {
		t.Errorf("queue %+v", evs)
	}
	m, _ = setup(11)
	e = start(t, m.mock, four, Options{})
	before := e.Last()
	_, err := e.SubmitAndRun(act("a", "1", "go", 0, nil), act("b", "2", "go", 0, nil), act("c", "3", "go", 0, nil), act("d", "4", "go", 0, nil))
	wantHalt(t, err, "an end-of-step invariant is broken: overdrawn")
	if e.Last() != before || num(peek(e), "pot", "n") != 10 {
		t.Errorf("after the halt: %+v", e.Last())
	}
	if rows, _ := e.backend.PendingInputs(); len(rows) != 4 {
		t.Errorf("%d actions are still pending", len(rows))
	}
	if rows, _ := e.backend.Audit(1, 1); len(rows) != 1 || rows[0].Kind != "fatal" {
		t.Errorf("audit log %+v", rows)
	}
}

func TestManifestModes(t *testing.T) {
	for _, m := range []abi.CartridgeManifest{{ExecMode: "parallel"}, {ConflictPolicy: "last_wins"}, {ConflictPolicy: "script:"}} {
		if _, err := New(store.NewMem(store.Meta{}), Cartridge{Runtime: &mock{manifest: m}}, nil, Options{}); err == nil {
			t.Errorf("%+v was accepted", m)
		}
	}
}
