package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

func (e *Engine) committedWorld() *world {
	return &world{ov: store.NewOverlay(e.graph), step: e.row.Step, time: e.row.Time, kind: e.row.StepKind, connected: e.connected}
}

func project(rt abi.Runtime, actorID, role string, w abi.WorldReadOnly) (abi.StateSnapshot, error) {
	v, err := guard(func() (abi.StateSnapshot, error) { return rt.ProjectView(actorID, role, w) })
	v.Step, v.Time, v.StepKind = w.Step(), w.Time(), w.StepKind()
	return v, err
}

// ServedView is a snapshot as View hands it to an actor: what the lens of its role
// shows, with the status of the gate and what the actor may do.
type ServedView = abi.StateSnapshot

// ReconstructServedView makes the view that an actor with a role was served of a
// world while the gate stood as given, and its hash as in
// input_log.observed_view_hash. It is for tools that look back at a run: world must
// answer as the engine's did, connected actors included.
func ReconstructServedView(rt abi.Runtime, world abi.WorldReadOnly, gate abi.GateDecision, actorID, role string) (ServedView, [32]byte, error) {
	var hash [32]byte
	actor, ok := findActor(world, actorID)
	if !ok {
		return ServedView{}, hash, fmt.Errorf("engine: no actor %q", actorID)
	}
	v, err := project(rt, actorID, role, world)
	if err != nil {
		return v, hash, err
	}
	if v, err = offer(rt, world, v, &gate, actorID, role, actor.Active); err != nil {
		return v, hash, err
	}
	sum, err := ViewHash(v)
	copy(hash[:], sum)
	return v, hash, err
}

// findActor looks an actor up, without a copy of the whole roster if the world
// can do that.
func findActor(w abi.WorldReadOnly, id string) (*abi.ActorRecord, bool) {
	if w, ok := w.(interface {
		GetActor(id string) (*abi.ActorRecord, bool)
	}); ok {
		return w.GetActor(id)
	}
	actors := w.Actors()
	i := slices.IndexFunc(actors, func(a abi.ActorRecord) bool { return a.ActorID == id })
	if i < 0 {
		return nil, false
	}
	return &actors[i], true
}

// View projects the world through an actor's lens on demand, entirely from RAM.
// It remembers a hash of what it served, so that actions based on this step are
// logged with proof of what their actor saw.
func (e *Engine) View(actorID string) (abi.StateSnapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.shown(actorID)
}

// shown serves a view of durable state to somebody outside the engine.
func (e *Engine) shown(actorID string) (abi.StateSnapshot, error) {
	if err := e.flush(); err != nil {
		return abi.StateSnapshot{}, err
	}
	v, err := e.serve(actorID)
	if err == nil && len(e.views) > 0 {
		err = e.flush()
	}
	return v, err
}

// Observe is View together with up to limit chronicle events visible to the
// actor and emitted after step since, both as of the same moment. more reports
// that further events follow.
func (e *Engine) Observe(actorID string, since uint64, limit int) (v abi.StateSnapshot, evs []store.ActorEvent, more bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if v, err = e.shown(actorID); err != nil || since >= e.row.Step {
		return v, nil, false, err
	}
	actor, _ := store.NewOverlay(e.graph).GetActor(actorID)
	scopes := scopesOf(actor)
	seq, err := e.backend.ChronicleSeqAt(scopes, since)
	if err != nil {
		return v, nil, false, err
	}
	if evs, err = e.backend.Chronicle(scopes, seq, limit+1); len(evs) > limit {
		evs, more = evs[:limit], true
	}
	return v, evs, more, err
}

// Peek is View for the transport's own use: the snapshot is not recorded as
// served, so it must not be handed to the actor.
func (e *Engine) Peek(actorID string) (abi.StateSnapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.flush(); err != nil {
		return abi.StateSnapshot{}, err
	}
	return e.view(actorID)
}

// Read gives f the committed world and the record of an actor, for read-only
// queries of a transport. view is Peek at that same moment. f sees the true world:
// what it passes on to the actor must obey the actor's lens. It runs under the
// engine's lock, so it must not call the engine, and must not keep or change
// anything it is given.
func (e *Engine) Read(actorID string, f func(actor abi.ActorRecord, w abi.WorldReadOnly, view func() (abi.StateSnapshot, error)) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.flush(); err != nil {
		return err
	}
	w := e.committedWorld()
	actor, ok := w.ov.GetActor(actorID)
	if !ok {
		return fmt.Errorf("engine: no actor %q", actorID)
	}
	return f(*actor, w, func() (abi.StateSnapshot, error) { return e.view(actorID) })
}

// VisibleEvents returns chronicle events of the given types that the actor may
// see in a role, after a cursor. Like the world given to Read, which also tells
// the role, the rows are for the transport: they name hidden causes and audiences.
func (e *Engine) VisibleEvents(actorID, role string, types []string, after uint64, limit int) ([]store.EventRow, uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.flush(); err != nil {
		return nil, after, err
	}
	return e.backend.VisibleEvents(scopesOf(&abi.ActorRecord{ActorID: actorID, Role: role}), types, after, limit)
}

// RecordRead logs a read-only query of an actor with a hash of its result, if
// the run records views. step is when it happened. It is no input: it
// neither runs a step nor enters input_log.
func (e *Engine) RecordRead(actorID, uri, query string, step uint64, result []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.opts.RecordViews {
		return nil
	}
	sum := sha256.Sum256(result)
	e.reads = append(e.reads, store.ReadRow{Step: step, ActorID: actorID, URI: uri, Query: query, ResultHash: sum[:]})
	return e.flush()
}

// serve projects a view and remembers its hash. A view served again at the same
// step replaces the earlier one, but in actor_views only until an action has
// been based on that: the row must match the action's observed_view_hash. There
// is one row per step and actor, so a second action of the actor at that step,
// based on a view that changed in between, has a hash without a row.
func (e *Engine) serve(actorID string) (abi.StateSnapshot, error) {
	v, err := e.view(actorID)
	if err != nil {
		return v, err
	}
	body, err := json.Marshal(v)
	if err != nil {
		return v, err
	}
	sum := sha256.Sum256(body)
	now := servedView{step: v.Step, hash: sum[:]}
	seen := e.served[actorID]
	i := slices.IndexFunc(seen, func(s servedView) bool { return s.step == v.Step })
	record := e.opts.RecordViews
	if i >= 0 {
		same := bytes.Equal(seen[i].hash, now.hash)
		now.used = seen[i].used
		record = record && !same && !now.used
		seen = slices.Delete(seen, i, i+1)
	} else if len(seen) >= servedViewsKept {
		seen = slices.Delete(seen, 0, 1)
	}
	e.served[actorID] = append(seen, now)
	if record {
		e.views = slices.DeleteFunc(e.views, func(r store.ViewRow) bool { return r.Step == v.Step && r.ActorID == actorID })
		e.views = append(e.views, store.ViewRow{Step: v.Step, ActorID: actorID, Hash: now.hash, Snapshot: body})
	}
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

// observedView returns the hash of the view served to the actor at step, if any,
// for an action that is being logged.
func (e *Engine) observedView(actorID string, step uint64) []byte {
	for i := range e.served[actorID] {
		if s := &e.served[actorID][i]; s.step == step {
			s.used = true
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
	v, err := project(e.cart.Runtime, actorID, actor.Role, w)
	if err != nil || e.err != nil { // a stopped run can still be looked at, but not acted in
		return v, err
	}
	gate, err := e.gate()
	if err != nil {
		return v, err
	}
	return offer(e.cart.Runtime, w, v, &gate, actorID, actor.Role, actor.Active)
}

// offer completes a projection with the gate's status and the actor's affordances.
func offer(rt abi.Runtime, w abi.WorldReadOnly, v abi.StateSnapshot, gate *abi.GateDecision, actorID, role string, active bool) (abi.StateSnapshot, error) {
	seen := v // what resolvers get, here as at admission: the bare projection
	v.Status = gate.Status
	prompt := awaited(gate, actorID)
	if v.Affordances != nil || prompt == nil || gate.Status == abi.GateEnded || !active {
		return v, nil
	}
	specs, err := guard(func() ([]abi.VerbSpec, error) { return rt.ListVerbs(role), nil })
	if err != nil {
		return v, err
	}
	for _, spec := range specs {
		if !slices.Contains(prompt.AllowedVerbs, spec.Name) {
			continue
		}
		can, err := guard(func() (bool, error) { return rt.CanUse(actorID, role, spec.Name, w) })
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
			choices, err := guard(func() ([]string, error) { return rt.ResolveEnum(actorID, role, p.ResolverName, seen) })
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
func scopesOf(a *abi.ActorRecord) []string { return VisibleScopes(a.ActorID, a.Role) }

// VisibleScopes lists the entries in the visibility of an event that show it to an
// actor who has a role.
func VisibleScopes(actorID, role string) []string {
	return []string{"public", "role:" + role, "actor:" + actorID}
}
