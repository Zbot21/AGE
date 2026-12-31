package starlark

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"go.starlark.net/starlark"

	"github.com/Zbot21/AGE/pkg/abi"
)

func u64(n uint64) starlark.Value { return starlark.MakeUint64(n) }

func str(s string) starlark.Value { return starlark.String(s) }

// toUint reads a non-negative game time or duration.
func toUint(v starlark.Value) (uint64, error) {
	i, ok := v.(starlark.Int)
	if !ok {
		return 0, fmt.Errorf("got %s, want int", v.Type())
	}
	n, ok := i.Uint64()
	if !ok {
		return 0, fmt.Errorf("%s is not a valid time", i)
	}
	return n, nil
}

// Kinds of the proxies handed to scripts. raw is given for each.
var (
	worldKind    = &recordKind{name: "world"}         // abi.WorldReadOnly
	entityKind   = &recordKind{name: "entity"}        // *abi.Entity
	relationKind = &recordKind{name: "relation"}      // *abi.Relation
	actorKind    = &recordKind{name: "actor"}         // *abi.ActorRecord
	requestKind  = &recordKind{name: "request"}       // *abi.ActionRequest
	controlKind  = &recordKind{name: "control"}       // *abi.ControlInput
	schedKind    = &recordKind{name: "scheduled"}     // *abi.ScheduledEvent
	dirtyKind    = &recordKind{name: "dirty"}         // *abi.DirtySet
	viewKind     = &recordKind{name: "view"}          // *abi.StateSnapshot
	ctxKind      = &recordKind{name: "ctx"}           // *callCtx
	mutationKind = &recordKind{name: "mutation"}      // *abi.Mutation
	eventKind    = &recordKind{name: "event"}         // *abi.Event
	gateKind     = &recordKind{name: "gate_decision"} // *abi.GateDecision
	cancelKind   = &recordKind{name: "cancellation"}  // *abi.ActionRequest
	rejectKind   = &recordKind{name: "rejection"}     // *string
	actionKind   = &recordKind{name: "action"}        // *abi.ActionRequest
	batchKind    = &recordKind{name: "batch"}         // *abi.CandidateBatch
	conflictKind = &recordKind{name: "conflict"}      // *abi.Conflict
	resolveKind  = &recordKind{name: "resolution"}    // *abi.ConflictOutput
	affordKind   = &recordKind{name: "affordance"}    // *abi.Affordance
)

func wrapEntity(e *abi.Entity) starlark.Value         { return record{entityKind, e} }
func wrapRelation(r *abi.Relation) starlark.Value     { return record{relationKind, r} }
func wrapActor(a *abi.ActorRecord) starlark.Value     { return record{actorKind, a} }
func wrapRequest(r *abi.ActionRequest) starlark.Value { return record{requestKind, r} }
func wrapControl(c *abi.ControlInput) starlark.Value  { return record{controlKind, c} }

func wrapBatch(b *abi.CandidateBatch) starlark.Value { return record{batchKind, b} }
func wrapConflict(c *abi.Conflict) starlark.Value    { return record{conflictKind, c} }

func wrapEntities(es []*abi.Entity) starlark.Value {
	return newList(es, func(e **abi.Entity) starlark.Value { return wrapEntity(*e) })
}

// callCtx is what a script may know about the call it serves. Fields that do
// not apply are None, and rolls and IDs exist only where the engine allows them.
type callCtx struct {
	step, time  uint64
	kind        string
	actor, role string
	event       *abi.ScheduledEvent
	ids         abi.IDAllocator
}

func attr[T any](f func(T) starlark.Value) func(record) starlark.Value {
	return func(r record) starlark.Value { return f(r.raw.(T)) }
}

func optional(s string) starlark.Value {
	if s == "" {
		return starlark.None
	}
	return starlark.String(s)
}

// worldQuery is a world method taking n string arguments.
func worldQuery(name string, n int, f func(w abi.WorldReadOnly, s []string) starlark.Value) func(record) starlark.Value {
	return method(name, func(r record, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var s [2]string
		if err := starlark.UnpackPositionalArgs(name, args, kwargs, n, []any{&s[0], &s[1]}[:n]...); err != nil {
			return nil, err
		}
		return f(r.raw.(abi.WorldReadOnly), s[:]), nil
	})
}

func worldGetter(name string, f func(w abi.WorldReadOnly) starlark.Value) func(record) starlark.Value {
	return method(name, func(r record, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if err := starlark.UnpackPositionalArgs(name, args, kwargs, 0); err != nil {
			return nil, err
		}
		return f(r.raw.(abi.WorldReadOnly)), nil
	})
}

func idMethod(name string, params int, f func(ids abi.IDAllocator, prefix string) string) func(record) starlark.Value {
	return method(name, func(r record, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var prefix string
		vars := []any{&prefix}
		if err := starlark.UnpackPositionalArgs(name, args, kwargs, params, vars[:params]...); err != nil {
			return nil, err
		}
		ids := r.raw.(*callCtx).ids
		if ids == nil {
			return nil, errors.New("IDs can only be allocated by verbs, hooks and conflict resolvers")
		}
		return starlark.String(f(ids, prefix)), nil
	})
}

func init() {
	worldKind.attrs = attrs{
		"step":      worldGetter("step", func(w abi.WorldReadOnly) starlark.Value { return u64(w.Step()) }),
		"time":      worldGetter("time", func(w abi.WorldReadOnly) starlark.Value { return u64(w.Time()) }),
		"step_kind": worldGetter("step_kind", func(w abi.WorldReadOnly) starlark.Value { return str(w.StepKind()) }),
		"actors": worldGetter("actors", func(w abi.WorldReadOnly) starlark.Value {
			return newList(w.Actors(), wrapActor)
		}),
		"connected_actors": worldGetter("connected_actors", func(w abi.WorldReadOnly) starlark.Value {
			return stringList(w.ConnectedActors())
		}),
		"next_scheduled_time": worldGetter("next_scheduled_time", func(w abi.WorldReadOnly) starlark.Value {
			if t, ok := w.NextScheduledTime(); ok {
				return u64(t)
			}
			return starlark.None
		}),
		"get_entity": worldQuery("get_entity", 1, func(w abi.WorldReadOnly, s []string) starlark.Value {
			if e, ok := w.GetEntity(s[0]); ok {
				return wrapEntity(e)
			}
			return starlark.None
		}),
		"entities_by_kind": worldQuery("entities_by_kind", 1, func(w abi.WorldReadOnly, s []string) starlark.Value { return wrapEntities(w.EntitiesByKind(s[0])) }),
		"entities_by_tag":  worldQuery("entities_by_tag", 1, func(w abi.WorldReadOnly, s []string) starlark.Value { return wrapEntities(w.EntitiesByTag(s[0])) }),
		"out_edges": worldQuery("out_edges", 2, func(w abi.WorldReadOnly, s []string) starlark.Value {
			return newList(w.OutEdges(s[0], s[1]), wrapRelation)
		}),
		"in_edges": worldQuery("in_edges", 2, func(w abi.WorldReadOnly, s []string) starlark.Value {
			return newList(w.InEdges(s[0], s[1]), wrapRelation)
		}),
	}
	entityKind.attrs = attrs{
		"id":         attr(func(e *abi.Entity) starlark.Value { return str(e.ID) }),
		"kind":       attr(func(e *abi.Entity) starlark.Value { return str(e.Kind) }),
		"owner_role": attr(func(e *abi.Entity) starlark.Value { return str(e.OwnerRole) }),
		"tags":       attr(func(e *abi.Entity) starlark.Value { return stringList(e.Tags) }),
		"props":      attr(func(e *abi.Entity) starlark.Value { return &props{e.Props} }),
		"has_tag": method("has_tag", func(r record, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var tag string
			if err := starlark.UnpackPositionalArgs("has_tag", args, kwargs, 1, &tag); err != nil {
				return nil, err
			}
			return starlark.Bool(slices.Contains(r.raw.(*abi.Entity).Tags, tag)), nil
		}),
		"get": method("get", func(r record, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var path string
			var dflt starlark.Value = starlark.None
			if err := starlark.UnpackPositionalArgs("get", args, kwargs, 1, &path, &dflt); err != nil {
				return nil, err
			}
			if v, ok := propAt(r.raw.(*abi.Entity).Props, path); ok {
				return toStarlark(v), nil
			}
			return dflt, nil
		}),
	}
	relationKind.attrs = attrs{
		"from_id":  attr(func(r *abi.Relation) starlark.Value { return str(r.FromID) }),
		"rel_type": attr(func(r *abi.Relation) starlark.Value { return str(r.RelType) }),
		"to_id":    attr(func(r *abi.Relation) starlark.Value { return str(r.ToID) }),
		"meta":     attr(func(r *abi.Relation) starlark.Value { return toDict(r.Meta) }),
	}
	actorKind.attrs = attrs{
		"actor_id":  attr(func(a *abi.ActorRecord) starlark.Value { return str(a.ActorID) }),
		"role":      attr(func(a *abi.ActorRecord) starlark.Value { return str(a.Role) }),
		"entity_id": attr(func(a *abi.ActorRecord) starlark.Value { return optional(a.EntityID) }),
		"active":    attr(func(a *abi.ActorRecord) starlark.Value { return starlark.Bool(a.Active) }),
	}
	requestKind.attrs = attrs{
		"request_id": attr(func(q *abi.ActionRequest) starlark.Value { return str(q.RequestID) }),
		"basis_step": attr(func(q *abi.ActionRequest) starlark.Value { return u64(q.BasisStep) }),
		"actor_id":   attr(func(q *abi.ActionRequest) starlark.Value { return str(q.ActorID) }),
		"role":       attr(func(q *abi.ActionRequest) starlark.Value { return str(q.Role) }),
		"verb":       attr(func(q *abi.ActionRequest) starlark.Value { return str(q.Verb) }),
		"args":       attr(func(q *abi.ActionRequest) starlark.Value { return toDict(q.Args) }),
	}
	controlKind.attrs = attrs{
		"control_id": attr(func(c *abi.ControlInput) starlark.Value { return str(c.ControlID) }),
		"kind":       attr(func(c *abi.ControlInput) starlark.Value { return str(c.Kind) }),
		"actor_id":   attr(func(c *abi.ControlInput) starlark.Value { return optional(c.ActorID) }),
		"payload":    attr(func(c *abi.ControlInput) starlark.Value { return toDict(c.Payload) }),
	}
	schedKind.attrs = attrs{
		"event_id":  attr(func(s *abi.ScheduledEvent) starlark.Value { return str(s.EventID) }),
		"due_time":  attr(func(s *abi.ScheduledEvent) starlark.Value { return u64(s.DueTime) }),
		"target_id": attr(func(s *abi.ScheduledEvent) starlark.Value { return optional(s.TargetEntityID) }),
		"caused_by": attr(func(s *abi.ScheduledEvent) starlark.Value { return stringList(s.CausedBy) }),
		"payload":   attr(func(s *abi.ScheduledEvent) starlark.Value { return toDict(s.Payload) }),
	}
	dirtyKind.attrs = attrs{
		"entity_ids": attr(func(d *abi.DirtySet) starlark.Value { return stringList(d.EntityIDs) }),
		"actor_ids":  attr(func(d *abi.DirtySet) starlark.Value { return stringList(d.ActorIDs) }),
		"relations": attr(func(d *abi.DirtySet) starlark.Value { // (from_id, rel_type, to_id)
			return newList(d.RelationKeys, func(k *string) starlark.Value {
				var t starlark.Tuple
				for _, s := range strings.SplitN(*k, "\x00", 3) {
					t = append(t, starlark.String(s))
				}
				return t
			})
		}),
	}
	batchKind.attrs = attrs{
		"batch_id": attr(func(b *abi.CandidateBatch) starlark.Value { return str(b.BatchID) }),
		"source":   attr(func(b *abi.CandidateBatch) starlark.Value { return str(b.Source) }),
		"actor_id": attr(func(b *abi.CandidateBatch) starlark.Value { return optional(b.ActorID) }),
		"verb":     attr(func(b *abi.CandidateBatch) starlark.Value { return optional(b.Verb) }),
		"priority": attr(func(b *abi.CandidateBatch) starlark.Value { return starlark.MakeInt(b.Priority) }), // 0 is the highest
		"mutations": attr(func(b *abi.CandidateBatch) starlark.Value {
			return newList(b.Mutations, func(m *abi.Mutation) starlark.Value { return record{mutationKind, m} })
		}),
		"events": attr(func(b *abi.CandidateBatch) starlark.Value {
			return newList(b.Events, func(e *abi.Event) starlark.Value { return record{eventKind, e} })
		}),
		// Always empty here: only a Runtime other than this one can fill it.
		"meta": attr(func(b *abi.CandidateBatch) starlark.Value { return toDict(b.Meta) }),
	}
	conflictKind.attrs = attrs{
		"conflict_key": attr(func(c *abi.Conflict) starlark.Value { return str(c.ConflictKey) }),
		"kind":         attr(func(c *abi.Conflict) starlark.Value { return str(c.Kind) }),
		"batch_ids":    attr(func(c *abi.Conflict) starlark.Value { return stringList(c.BatchIDs) }), // highest priority first
	}
	// Attributes that the op does not use are None.
	relationOf := func(f func(r *abi.RelationDelta) starlark.Value) func(record) starlark.Value {
		return attr(func(m *abi.Mutation) starlark.Value {
			if m.Relation == nil {
				return starlark.None
			}
			return f(m.Relation)
		})
	}
	mutationKind.attrs = attrs{
		"op":         attr(func(m *abi.Mutation) starlark.Value { return str(m.Op) }),
		"entity_id":  attr(func(m *abi.Mutation) starlark.Value { return optional(m.EntityID) }),
		"kind":       attr(func(m *abi.Mutation) starlark.Value { return optional(m.Kind) }),
		"owner_role": attr(func(m *abi.Mutation) starlark.Value { return optional(m.OwnerRole) }),
		"tag":        attr(func(m *abi.Mutation) starlark.Value { return optional(m.Tag) }),
		"path":       attr(func(m *abi.Mutation) starlark.Value { return optional(m.Path) }),
		"value":      attr(func(m *abi.Mutation) starlark.Value { return toStarlark(m.Value) }), // of create: the props
		"delta":      attr(func(m *abi.Mutation) starlark.Value { return starlark.MakeInt64(m.AddDelta) }),
		"lock_key":   attr(func(m *abi.Mutation) starlark.Value { return optional(m.LockKey) }),
		"from_id":    relationOf(func(r *abi.RelationDelta) starlark.Value { return str(r.FromID) }),
		"rel_type":   relationOf(func(r *abi.RelationDelta) starlark.Value { return str(r.RelType) }),
		"to_id":      relationOf(func(r *abi.RelationDelta) starlark.Value { return str(r.ToID) }),
		"meta":       relationOf(func(r *abi.RelationDelta) starlark.Value { return toDict(r.Meta) }),
		"actor": attr(func(m *abi.Mutation) starlark.Value {
			if m.Actor == nil {
				return starlark.None
			}
			return wrapActor(m.Actor)
		}),
		"scheduled": attr(func(m *abi.Mutation) starlark.Value {
			if m.Scheduled == nil {
				return starlark.None
			}
			return record{schedKind, m.Scheduled}
		}),
	}
	eventKind.attrs = attrs{
		"event_id":   attr(func(e *abi.Event) starlark.Value { return optional(e.EventID) }),
		"kind":       attr(func(e *abi.Event) starlark.Value { return str(e.Type) }),
		"visibility": attr(func(e *abi.Event) starlark.Value { return stringList(e.Visibility) }),
		"salience":   attr(func(e *abi.Event) starlark.Value { return starlark.MakeInt64(e.Salience) }),
		"caused_by":  attr(func(e *abi.Event) starlark.Value { return stringList(e.CausedBy) }),
		"payload":    attr(func(e *abi.Event) starlark.Value { return toDict(e.Payload) }),
	}
	viewKind.attrs = attrs{
		"step":      attr(func(v *abi.StateSnapshot) starlark.Value { return u64(v.Step) }),
		"time":      attr(func(v *abi.StateSnapshot) starlark.Value { return u64(v.Time) }),
		"step_kind": attr(func(v *abi.StateSnapshot) starlark.Value { return str(v.StepKind) }),
		"entities":  attr(func(v *abi.StateSnapshot) starlark.Value { return newList(v.Entities, wrapEntity) }),
		"relations": attr(func(v *abi.StateSnapshot) starlark.Value { return newList(v.Relations, wrapRelation) }),
		"actors":    attr(func(v *abi.StateSnapshot) starlark.Value { return newList(v.Actors, wrapActor) }),
		"status":    attr(func(v *abi.StateSnapshot) starlark.Value { return str(string(v.Status)) }),
		"affordances": attr(func(v *abi.StateSnapshot) starlark.Value { // what the actor may do now; empty for resolvers
			return newList(v.Affordances, func(a *abi.Affordance) starlark.Value { return record{affordKind, a} })
		}),
		"get_entity": method("get_entity", func(r record, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			var id string
			if err := starlark.UnpackPositionalArgs("get_entity", args, kwargs, 1, &id); err != nil {
				return nil, err
			}
			v := r.raw.(*abi.StateSnapshot)
			for i := range v.Entities {
				if v.Entities[i].ID == id {
					return wrapEntity(&v.Entities[i]), nil
				}
			}
			return starlark.None, nil
		}),
	}
	affordKind.attrs = attrs{
		"verb": attr(func(a *abi.Affordance) starlark.Value { return str(a.Verb) }),
		"choices": attr(func(a *abi.Affordance) starlark.Value { // dynamic_enum parameter to its legal values
			d := starlark.NewDict(len(a.DynamicEnums))
			for _, p := range sortedKeys(a.DynamicEnums) {
				d.SetKey(str(p), stringList(a.DynamicEnums[p]))
			}
			d.Freeze()
			return d
		}),
	}
	ctxKind.attrs = attrs{
		"step":      attr(func(c *callCtx) starlark.Value { return u64(c.step) }),
		"time":      attr(func(c *callCtx) starlark.Value { return u64(c.time) }),
		"step_kind": attr(func(c *callCtx) starlark.Value { return str(c.kind) }),
		"actor_id":  attr(func(c *callCtx) starlark.Value { return optional(c.actor) }),
		"role":      attr(func(c *callCtx) starlark.Value { return optional(c.role) }),
		"event": attr(func(c *callCtx) starlark.Value {
			if c.event == nil {
				return starlark.None
			}
			return record{schedKind, c.event}
		}),
		"alloc_id":      idMethod("alloc_id", 1, func(ids abi.IDAllocator, prefix string) string { return ids.AllocID(prefix) }),
		"next_event_id": idMethod("next_event_id", 0, func(ids abi.IDAllocator, _ string) string { return ids.NextEventID() }),
	}
}

// rng is the SplitMix64 generator behind rng.*, seeded once per call. Its
// output is part of the reproducibility contract: changing it needs a new
// adapterVersion.
type rng struct{ state uint64 }

func (r *rng) next() uint64 {
	r.state += 0x9e3779b97f4a7c15
	z := r.state
	z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
	z = (z ^ z>>27) * 0x94d049bb133111eb
	return z ^ z>>31
}

// below returns an unbiased number in [0, n); n = 0 means the full 64-bit range.
func (r *rng) below(n uint64) uint64 {
	if n == 0 {
		return r.next()
	}
	limit := math.MaxUint64 - (math.MaxUint64%n+1)%n // last value of the final whole block
	for {
		if v := r.next(); v <= limit {
			return v % n
		}
	}
}
