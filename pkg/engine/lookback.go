package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// AuditStepDelta is one recorded step: its row, and its rows of the audit log.
type AuditStepDelta struct {
	Row   store.StepRow
	Audit []store.AuditRow
}

// StepForwardFromAudit turns the state of one step into that of the next, or a new
// state into that of step 0, with the changes in the audit log. It fails with
// store.ErrNoDeltas, and leaves the state alone, if the log was kept without them.
//
// It does not check state_hash, which takes work in proportion to the world.
func StepForwardFromAudit(state *store.State, auditDelta AuditStepDelta) error {
	if err := follows(state, auditDelta.Row); err != nil {
		return err
	}
	whole := false
	for i := range auditDelta.Audit {
		r := &auditDelta.Audit[i]
		if r.Step != auditDelta.Row.Step {
			return fmt.Errorf("engine: an audit row of step %d among those of step %d", r.Step, auditDelta.Row.Step)
		}
		whole = whole || r.Kind == store.AuditEngine
	}
	if !whole {
		return fmt.Errorf("engine: the audit log of step %d is incomplete", auditDelta.Row.Step)
	}
	ov, verbs := store.NewOverlay(state.Graph), state.PromptVerbs
	for i := range auditDelta.Audit {
		switch r := &auditDelta.Audit[i]; r.Kind {
		case store.AuditBatch:
			if r.Omitted {
				return fmt.Errorf("%w at step %d", store.ErrNoDeltas, r.Step)
			}
			if err := ov.Apply(r.Mutations); err != nil {
				return fmt.Errorf("engine: step %d, batch %q: %w", r.Step, r.BatchID, err)
			}
		case store.AuditFire:
			if ev := ov.PopScheduled(); ev == nil || ev.EventID != r.BatchID {
				return fmt.Errorf("engine: step %d: event %q is not at the head of the queue", r.Step, r.BatchID)
			}
		case store.AuditEngine:
			var d store.EngineDetail
			if err := json.Unmarshal([]byte(r.Detail), &d); err != nil {
				return fmt.Errorf("engine: step %d: %w", r.Step, err)
			}
			ov.SetEngine(d.Engine)
			verbs = d.PromptVerbs
		}
	}
	ov.Commit()
	state.PromptVerbs, state.Row = verbs, auditDelta.Row
	return nil
}

func follows(st *store.State, next store.StepRow) error {
	if st.Row == (store.StepRow{}) && next.Step == 0 || st.Row != (store.StepRow{}) && next.Step == st.Row.Step+1 {
		return nil
	}
	return fmt.Errorf("engine: step %d does not follow step %d", next.Step, st.Row.Step)
}

// StepReplayInputs is what a step was made from, besides the state before it.
type StepReplayInputs struct {
	Seed uint64        // Meta.WorldSeed
	Row  store.StepRow // the step as recorded
	// Pending are the inputs of any kind that were admitted for earlier steps and not
	// settled by then, in order of arrival.
	Pending []store.InputRow
	// Connected are the actors that were connected as the last step committed, sorted.
	Connected []string
	// Inputs are all those admitted for this step, in order of arrival.
	Inputs []store.InputRow
	// Upgrades are the cartridges that the upgrades among Inputs changed to.
	Upgrades []Cartridge
}

// ReplayStepFromInputs turns the state of one step into that of the next, or a new
// state into that of step 0, by running the rules again. That is how to get there in
// a run whose audit log was kept without changes. rt is the cartridge in effect
// before the step. The step must come out as recorded, with the same events and the
// same result for every input, or a *Divergence is returned.
//
// Like StepForwardFromAudit it does not check state_hash. After an error the state
// is not to be used.
func ReplayStepFromInputs(rt abi.Runtime, state *store.State, stepInputs StepReplayInputs) error {
	in := &stepInputs
	if err := follows(state, in.Row); err != nil {
		return err
	}
	carts := append([]Cartridge{{Runtime: rt}}, in.Upgrades...)
	versions := make([]store.CartridgeVersion, len(carts))
	for i, c := range carts {
		versions[i] = store.CartridgeVersion{CartridgeHash: c.Hash(), Bundle: c.Bundle}
	}
	load := func([]byte) (Cartridge, error) { // called for one version after another
		if len(carts) == 0 {
			return Cartridge{}, errors.New("engine: an upgrade too many")
		}
		c := carts[0]
		carts = carts[1:]
		return c, nil
	}
	src := &stepSource{seed: in.Seed, row: in.Row, inputs: in.Inputs}
	from := state
	if in.Row.Step == 0 {
		from = nil
	} else {
		src.inputs = append(append([]store.InputRow{}, in.Pending...), in.Inputs...)
	}
	chk := &checker{src: src, expect: map[uint64]store.InputRow{}, unhashed: true}
	e, err := newEngine(chk, Options{})
	if err != nil {
		return err
	}
	e.hasher, e.connected = nil, slices.Clone(in.Connected)
	if err := e.replay(chk, &VerifyReport{}, src, versions, load, from, in.Row.Step); err != nil {
		return err
	}
	state.Graph, state.PromptVerbs, state.Row = e.graph, e.promptVerbs, in.Row
	return nil
}

// stepSource is a save file with the record of one step.
type stepSource struct {
	store.Backend // nil; a replay only uses the methods below
	seed          uint64
	row           store.StepRow
	inputs        []store.InputRow
}

func (s *stepSource) Meta() (store.Meta, error) { return store.Meta{WorldSeed: s.seed}, nil }

func (s *stepSource) Steps(from, to uint64) ([]store.StepRow, error) {
	if s.row.Step < from || s.row.Step > to {
		return nil, nil
	}
	return []store.StepRow{s.row}, nil
}

func (s *stepSource) InputsAfter(seq uint64, limit int) (out []store.InputRow, err error) {
	for _, r := range s.inputs {
		if r.ArrivalSeq > seq && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}
