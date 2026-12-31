package engine

import (
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// SeatState is the engine's authoritative turn status snapshot for one actor.
// It is purely observational and never affects hashing or simulation rules.
type SeatState struct {
	Step           uint64
	PromptStep     uint64
	Awaited        bool
	AllowedVerbs   []string
	Pending        bool
	Ended          bool
	LastActionStep uint64
}

// SeatState returns the authoritative turn state of actorID at the current step.
func (e *Engine) SeatState(actorID string) (SeatState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return SeatState{Step: e.row.Step}, e.err
	}
	gate, err := e.gate()
	if err != nil {
		return SeatState{Step: e.row.Step}, err
	}
	st := SeatState{
		Step:           e.row.Step,
		PromptStep:     e.row.Step,
		Pending:        e.pendingBy[actorID] != nil,
		Ended:          gate.Status == abi.GateEnded,
		LastActionStep: e.lastActionStep[actorID],
	}
	if !st.Ended {
		if p := awaited(&gate, actorID); p != nil {
			st.Awaited = true
			st.AllowedVerbs = slices.Clone(p.AllowedVerbs)
			st.PromptStep = e.promptStep(actorID, p.AllowedVerbs)
		}
	}
	return st, nil
}

// MissingActors returns sorted actor IDs that the gate currently awaits with
// at least one allowed verb and that have no pending action.
func (e *Engine) MissingActors() ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return nil, e.err
	}
	gate, err := e.gate()
	if err != nil || gate.Status != abi.GateWait {
		return nil, err
	}
	var out []string
	for _, a := range gate.AwaitedActors {
		if len(a.AllowedVerbs) > 0 && e.pendingBy[a.ActorID] == nil {
			out = append(out, a.ActorID)
		}
	}
	return sortedSet(out), nil
}

// RecordRunnerCommit persists non-hashed Phase 1.5 runner metadata through the
// engine's single SQLite writer lock. It is a no-op on --memory-only backends.
func (e *Engine) RecordRunnerCommit(c store.RunnerCommit) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.broken {
		return e.err
	}
	rs, ok := e.backend.(store.RunnerStore)
	if !ok {
		return nil
	}
	return rs.WriteRunner(c)
}

// ReadRunner executes fn against the persistent RunnerStore under the engine's
// lock. On --memory-only backends, fn is not called and nil is returned.
func (e *Engine) ReadRunner(fn func(store.RunnerStore) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	rs, ok := e.backend.(store.RunnerStore)
	if !ok {
		return nil
	}
	return fn(rs)
}
