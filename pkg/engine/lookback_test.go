package engine

import (
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/Zbot21/AGE/pkg/store"
)

// The helpers refuse to go anywhere but one step ahead, and by a wrong record.
func TestLookbackRefusals(t *testing.T) {
	b, _ := createDB(t, store.SQLiteOptions{})
	e, err := New(b, duel(t, duelBundle), trio, Options{})
	if err != nil {
		t.Fatal(err)
	}
	playDuel(t, e, rand.New(rand.NewPCG(1, 2)), 12)
	steps, err := b.Steps(0, 3)
	if err != nil {
		t.Fatal(err)
	}
	audit := func(s uint64) []store.AuditRow {
		rows, err := b.Audit(s, s)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	st := &store.State{Graph: store.NewWorldGraph(), PromptVerbs: map[string][]string{}}
	if StepForwardFromAudit(st, AuditStepDelta{steps[1], audit(1)}) == nil {
		t.Error("a new world went to step 1")
	}
	for s := range uint64(2) {
		if err := StepForwardFromAudit(st, AuditStepDelta{steps[s], audit(s)}); err != nil {
			t.Fatal(err)
		}
		if store.HashWorld(st.Graph).Root(st.Row.Time) != steps[s].StateHash {
			t.Fatalf("step %d is wrong", s)
		}
	}
	rows := audit(2)
	for name, d := range map[string]AuditStepDelta{"skips one": {steps[3], audit(3)}, "of another step": {steps[2], audit(3)}, "incomplete": {steps[2], rows[:len(rows)-1]}, "repeated": {steps[1], audit(1)}} {
		if StepForwardFromAudit(st, d) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	omitted := append([]store.AuditRow{{Step: 2, Kind: store.AuditBatch, Omitted: true}}, rows...)
	if err := StepForwardFromAudit(st, AuditStepDelta{steps[2], omitted}); !errors.Is(err, store.ErrNoDeltas) {
		t.Errorf("got %v", err)
	}
	if st.Row != steps[1] || store.HashWorld(st.Graph).Root(st.Row.Time) != steps[1].StateHash {
		t.Error("a refused step changed the state")
	}

	// Without its inputs the step cannot be made again.
	cart := duel(t, duelBundle)
	meta, _ := b.Meta()
	var div *Divergence
	if err := ReplayStepFromInputs(cart.Runtime, st.Clone(), StepReplayInputs{Seed: meta.WorldSeed, Row: steps[2]}); !errors.As(err, &div) {
		t.Errorf("got %v", err)
	}
	if ReplayStepFromInputs(cart.Runtime, st.Clone(), StepReplayInputs{Seed: meta.WorldSeed, Row: steps[3]}) == nil {
		t.Error("a step was skipped")
	}
}
