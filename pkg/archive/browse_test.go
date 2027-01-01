package archive

import (
	"fmt"
	"slices"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
)

func TestBrowse(t *testing.T) {
	run := polities(t, engine.Options{CheckpointEvery: 4})
	last := run.E.Last().Step
	r := open(t, run.Path, Options{})

	// The gate of a step as it was, and who then acted.
	first := uint64(0)
	for step := range last {
		g, awaited, err := r.GateNow(step)
		if err != nil {
			t.Fatal(err)
		}
		if first == 0 && g.Status == abi.GateWait && len(awaited) == 2 {
			if first = step; !awaited[0].Submitted || !awaited[1].Submitted {
				t.Errorf("step %d: %+v", step, awaited)
			}
		}
	}
	if g, awaited, err := r.GateNow(last); err != nil || g.Status != abi.GateEnded || len(awaited) != 0 {
		t.Errorf("%+v %+v %v", g, awaited, err)
	}

	// What was asked for before a step is in it, as it stood then.
	acts, more, err := r.ActionsAt(first+1, "", 10)
	if err != nil || more || len(acts) != 2 || acts[0].Rationale == "" {
		t.Fatalf("%+v %v %v", acts, more, err)
	}
	if acts, more, err = r.ActionsAt(first+1, "brin", 10); err != nil || more || len(acts) != 1 || acts[0].ActorID != "brin" {
		t.Errorf("%+v %v %v", acts, more, err)
	}
	if acts, more, err = r.ActionsAt(first+1, "", 1); err != nil || !more || len(acts) != 1 {
		t.Errorf("%+v %v %v", acts, more, err)
	}
	if _, _, err := r.ActionsAt(last+1, "", 1); err == nil {
		t.Error("there are actions after the last step")
	}
	if _, err := r.ServedView(last+1, "asher"); err == nil {
		t.Error("there is a view after the last step")
	}
	v, err := r.ServedView(first, "asher")
	if err != nil || !v.Proven || v.Role != "polity" || v.Status != ViewReconstructed {
		t.Errorf("%+v %v", v, err)
	}

	// Pages through the eyes of an actor hold what its scopes open and no more.
	all, more, err := r.EventPage(EventQuery{EventFilter: EventFilter{ToStep: last}, Limit: 10_000})
	if err != nil || more {
		t.Fatal(more, err)
	}
	seen := func(scopes []string, id string) bool {
		_, err := r.CausalSubgraphSeen(id, 0, 0, scopes, last)
		return err == nil
	}
	scopes := engine.VisibleScopes("asher", "polity")
	var want []string
	for _, ev := range all {
		if slices.ContainsFunc(ev.Event.Visibility, func(s string) bool { return slices.Contains(scopes, s) }) != seen(scopes, ev.Event.EventID) {
			t.Errorf("%s, for %v: the causes are open otherwise", ev.Event.EventID, ev.Event.Visibility)
		}
		if seen(scopes, ev.Event.EventID) {
			want = append(want, ev.Event.EventID)
		}
	}
	if len(want) == 0 || len(want) == len(all) {
		t.Fatalf("%d of %d events are open", len(want), len(all))
	}
	for _, down := range []bool{false, true} {
		var got []string
		for more, at := true, 0; more; at += 3 {
			var page []EventRecord
			if page, more, err = r.EventPage(EventQuery{EventFilter: EventFilter{ToStep: last}, Scopes: scopes, Descending: down, Limit: 3, Offset: at}); err != nil {
				t.Fatal(err)
			}
			for _, ev := range page {
				if ev.Seq != 0 || ev.Event.Visibility != nil || slices.ContainsFunc(ev.Event.CausedBy, func(id string) bool { return !seen(scopes, id) }) {
					t.Errorf("an actor is told too much: %+v", ev)
				}
				got = append(got, ev.Event.EventID)
			}
		}
		if down {
			slices.Reverse(got)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("descending %v: got %v, want %v", down, got, want)
		}
	}

	if evs, more, err := r.EventPage(EventQuery{EventFilter: EventFilter{ToStep: last}, Scopes: []string{}, Limit: 3}); err != nil || more || len(evs) != 0 {
		t.Errorf("whom nothing is open to gets %d events, %v, %v", len(evs), more, err)
	}
	st, err := r.State(last)
	if err != nil || hashOf(st) != st.Row.StateHash {
		t.Error(err)
	}
	if ended, err := r.HasGameEnd(); err != nil || ended {
		t.Error(ended, err)
	}
	n := st.Graph.EntityCount()
	for limit, want := range map[int]bool{n: false, n + 1: true} {
		if small, err := r.SmallerThan(limit); err != nil || small != want {
			t.Errorf("fewer than %d of %d: %v, %v", limit, n, small, err)
		}
	}
}
