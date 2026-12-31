package engine

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

func (e *Engine) committedWorld() *world {
	return &world{store.NewOverlay(e.graph), e.row.Step, e.row.Time, e.row.StepKind, e.connected}
}

func (e *Engine) project(actorID, role string, w *world) (abi.StateSnapshot, error) {
	v, err := guard(func() (abi.StateSnapshot, error) { return e.cart.Runtime.ProjectView(actorID, role, w) })
	v.Step, v.Time, v.StepKind = w.step, w.time, w.kind
	return v, err
}

// View projects the world through an actor's lens on demand, entirely from RAM.
// It remembers a hash of what it served, so that actions based on this step are
// logged with proof of what their actor saw.
func (e *Engine) View(actorID string) (abi.StateSnapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.flush(); err != nil {
		return abi.StateSnapshot{}, err
	}
	return e.serve(actorID)
}

// serve projects a view and remembers its hash.
func (e *Engine) serve(actorID string) (abi.StateSnapshot, error) {
	v, err := e.view(actorID)
	if err != nil {
		return v, err
	}
	hash, err := ViewHash(v)
	if err != nil {
		return v, err
	}
	seen := slices.DeleteFunc(e.served[actorID], func(s servedView) bool { return s.step == v.Step })
	if len(seen) >= servedViewsKept {
		seen = slices.Delete(seen, 0, 1)
	}
	e.served[actorID] = append(seen, servedView{v.Step, hash})
	return v, nil
}

// ViewHash is the SHA-256 of a snapshot's canonical JSON (sorted map keys,
// fixed field order), as stored in input_log.observed_view_hash.
func ViewHash(v abi.StateSnapshot) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// observedView returns the hash of the view served to the actor at step, if any.
func (e *Engine) observedView(actorID string, step uint64) []byte {
	for _, s := range e.served[actorID] {
		if s.step == step {
			return s.hash
		}
	}
	return nil
}

func (e *Engine) view(actorID string) (abi.StateSnapshot, error) {
	w := e.committedWorld()
	actor, ok := w.ov.GetActor(actorID)
	if !ok {
		return abi.StateSnapshot{}, fmt.Errorf("engine: no actor %q", actorID)
	}
	v, err := e.project(actorID, actor.Role, w)
	if err != nil || e.err != nil { // a stopped run can still be looked at, but not acted in
		return v, err
	}
	gate, err := e.gate()
	if err != nil {
		return v, err
	}
	seen := v // what resolvers get, here as at admission: the bare projection
	v.Status = gate.Status
	i := slices.IndexFunc(gate.AwaitedActors, func(a abi.AwaitedActor) bool { return a.ActorID == actorID })
	if v.Affordances != nil || i < 0 || gate.Status == abi.GateEnded || !actor.Active {
		return v, nil
	}
	specs, err := guard(func() ([]abi.VerbSpec, error) { return e.cart.Runtime.ListVerbs(actor.Role), nil })
	if err != nil {
		return v, err
	}
	for _, spec := range specs {
		if !slices.Contains(gate.AwaitedActors[i].AllowedVerbs, spec.Name) {
			continue
		}
		can, err := guard(func() (bool, error) { return e.cart.Runtime.CanUse(actorID, actor.Role, spec.Name, w) })
		if err != nil {
			return v, err
		}
		if !can {
			continue
		}
		a := abi.Affordance{Verb: spec.Name}
		for _, p := range spec.Params {
			if p.Type != "dynamic_enum" {
				continue
			}
			choices, err := guard(func() ([]string, error) {
				return e.cart.Runtime.ResolveEnum(actorID, actor.Role, p.ResolverName, seen)
			})
			if err != nil {
				return v, err
			}
			if a.DynamicEnums == nil {
				a.DynamicEnums = map[string][]string{}
			}
			a.DynamicEnums[p.Name] = choices
		}
		v.Affordances = append(v.Affordances, a)
	}
	return v, nil
}

// Chronicle returns up to limit events visible to the actor after its own
// contiguous sequence number sinceSeq.
func (e *Engine) Chronicle(actorID string, sinceSeq uint64, limit int) ([]store.ActorEvent, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.flush(); err != nil {
		return nil, err
	}
	actor, ok := store.NewOverlay(e.graph).GetActor(actorID)
	if !ok {
		return nil, fmt.Errorf("engine: no actor %q", actorID)
	}
	if limit <= 0 {
		limit = 1000
	}
	return e.backend.Chronicle(scopesOf(actor), sinceSeq, limit)
}

// scopesOf lists the visibility scopes an actor can see.
func scopesOf(a *abi.ActorRecord) []string {
	return []string{"public", "role:" + a.Role, "actor:" + a.ActorID}
}
