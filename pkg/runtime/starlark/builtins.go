package starlark

import (
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
)

type builtinFunc = func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error)

func module(name string, members map[string]builtinFunc) starlark.Value {
	m := &starlarkstruct.Module{Name: name, Members: starlark.StringDict{}}
	for k, f := range members {
		m.Members[k] = starlark.NewBuiltin(name+"."+k, f)
	}
	m.Freeze()
	return m
}

// Unpackers for builtin parameters.
type (
	entityID string               // a string or an entity
	stringsV []string             // a list of strings
	mapV     map[string]abi.Value // a dict with string keys
	timeV    uint64               // a non-negative int
)

func (p *entityID) Unpack(v starlark.Value) error {
	switch v := v.(type) {
	case starlark.String:
		*p = entityID(v)
		return nil
	case record:
		if e, ok := v.raw.(*abi.Entity); ok {
			*p = entityID(e.ID)
			return nil
		}
	}
	return fmt.Errorf("got %s, want an entity or its id", v.Type())
}

func (p *stringsV) Unpack(v starlark.Value) error {
	s, err := toStrings(v)
	*p = s
	return err
}

func (p *mapV) Unpack(v starlark.Value) error {
	m, err := toMap(v)
	*p = m
	return err
}

func (p *timeV) Unpack(v starlark.Value) error {
	n, err := toUint(v)
	*p = timeV(n)
	return err
}

// ---- fx ----

var fxModule = module("fx", map[string]builtinFunc{
	"mul": fixedPoint(func(a, b, scale *big.Int) (num, den *big.Int) { return new(big.Int).Mul(a, b), scale }),
	"div": fixedPoint(func(a, b, scale *big.Int) (num, den *big.Int) { return new(big.Int).Mul(a, scale), b }),
})

// fixedPoint computes num/den truncated toward zero, like Go integer division,
// with an intermediate product that cannot overflow.
func fixedPoint(f func(a, b, scale *big.Int) (num, den *big.Int)) builtinFunc {
	return func(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var a, b, scale starlark.Int
		if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "a", &a, "b", &b, "scale", &scale); err != nil {
			return nil, err
		}
		if scale.Sign() <= 0 {
			return nil, fmt.Errorf("%s: scale must be positive", fn.Name())
		}
		num, den := f(a.BigInt(), b.BigInt(), scale.BigInt())
		if den.Sign() == 0 {
			return nil, fmt.Errorf("%s: division by zero", fn.Name())
		}
		return starlark.MakeBigInt(num.Quo(num, den)), nil
	}
}

// ---- mut ----

func mutation(m abi.Mutation) starlark.Value { return record{mutationKind, &m} }

// entityMut builds a mutation from its entity and up to one more argument.
func entityMut(op string, extra func(m *abi.Mutation) []any) builtinFunc {
	return func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var id entityID
		m := abi.Mutation{Op: op}
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, append([]any{"id", &id}, extra(&m)...)...); err != nil {
			return nil, err
		}
		m.EntityID = string(id)
		return mutation(m), nil
	}
}

func relationMut(op string, withMeta bool) builtinFunc {
	return func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var from, to entityID
		var rel string
		var meta mapV
		params := []any{"from_id", &from, "rel_type", &rel, "to_id", &to}
		if withMeta {
			params = append(params, "meta?", &meta)
		}
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, params...); err != nil {
			return nil, err
		}
		return mutation(abi.Mutation{Op: op, Relation: &abi.RelationDelta{FromID: string(from), RelType: rel, ToID: string(to), Meta: meta}}), nil
	}
}

// lockable gives a mut.* builtin the keyword lock_key: actions of one
// simultaneous step that use the same key are in conflict, whatever they change.
func lockable(f builtinFunc) builtinFunc {
	return func(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		i := slices.IndexFunc(kwargs, func(kv starlark.Tuple) bool { return kv[0] == starlark.String("lock_key") })
		if i < 0 {
			return f(t, b, args, kwargs)
		}
		rest := slices.Delete(slices.Clone(kwargs), i, i+1)
		if kwargs[i][1] == starlark.None {
			return f(t, b, args, rest)
		}
		key, ok := starlark.AsString(kwargs[i][1])
		if !ok || key == "" {
			return nil, fmt.Errorf("%s: lock_key: want a string that is not empty", b.Name())
		}
		v, err := f(t, b, args, rest)
		if err != nil {
			return nil, err
		}
		first := v
		if several, ok := v.(starlark.Tuple); ok {
			first = several[0]
		}
		first.(record).raw.(*abi.Mutation).LockKey = key // nobody else has seen it yet
		return v, nil
	}
}

var mutModule = module("mut", mutBuiltins())

func mutBuiltins() map[string]builtinFunc {
	m := maps.Clone(unlocked)
	for name, f := range m {
		m[name] = lockable(f)
	}
	return m
}

var unlocked = map[string]builtinFunc{
	"create": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var id, kind, owner string
		var props mapV
		var tags stringsV
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "id", &id, "kind", &kind, "props?", &props, "tags?", &tags, "owner_role?", &owner); err != nil {
			return nil, err
		}
		out := starlark.Tuple{mutation(abi.Mutation{Op: "create", EntityID: id, Kind: kind, OwnerRole: owner, Value: abi.Map(props)})}
		for _, t := range tags {
			out = append(out, mutation(abi.Mutation{Op: "add_tag", EntityID: id, Tag: t}))
		}
		return out, nil
	},
	"delete":    entityMut("delete", func(*abi.Mutation) []any { return nil }),
	"del_prop":  entityMut("del_prop", func(m *abi.Mutation) []any { return []any{"path", &m.Path} }),
	"add":       entityMut("add", func(m *abi.Mutation) []any { return []any{"path", &m.Path, "delta", &m.AddDelta} }),
	"add_tag":   entityMut("add_tag", func(m *abi.Mutation) []any { return []any{"tag", &m.Tag} }),
	"del_tag":   entityMut("del_tag", func(m *abi.Mutation) []any { return []any{"tag", &m.Tag} }),
	"set_owner": entityMut("set_owner", func(m *abi.Mutation) []any { return []any{"owner_role", &m.OwnerRole} }),
	"set_prop": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var id entityID
		var path string
		var value starlark.Value
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "id", &id, "path", &path, "value", &value); err != nil {
			return nil, err
		}
		v, err := toValue(value)
		if err != nil {
			return nil, fmt.Errorf("%s: %q: %w", b.Name(), path, err)
		}
		return mutation(abi.Mutation{Op: "set_prop", EntityID: string(id), Path: path, Value: v}), nil
	},
	"link":         relationMut("link", true),
	"unlink":       relationMut("unlink", false),
	"set_rel_meta": relationMut("set_rel_meta", true),
	"spawn_actor": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var id, role string
		var entity entityID
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "actor_id", &id, "role", &role, "entity_id?", &entity); err != nil {
			return nil, err
		}
		return mutation(abi.Mutation{Op: "spawn_actor", Actor: &abi.ActorRecord{ActorID: id, Role: role, EntityID: string(entity)}}), nil
	},
	"retire_actor": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var id string
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "actor_id", &id); err != nil {
			return nil, err
		}
		return mutation(abi.Mutation{Op: "retire_actor", Actor: &abi.ActorRecord{ActorID: id}}), nil
	},
	"schedule_event": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var hook, eventID string
		var due timeV
		var target entityID
		var payload mapV
		var causes stringsV
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "hook", &hook, "due_time", &due, "target_id?", &target,
			"payload?", &payload, "caused_by?", &causes, "event_id?", &eventID); err != nil {
			return nil, err
		}
		return mutation(abi.Mutation{Op: "schedule_event", Scheduled: &abi.ScheduledEvent{EventID: eventID, DueTime: uint64(due),
			HookName: hook, TargetEntityID: string(target), Payload: payload, CausedBy: causes}}), nil
	},
	"cancel_event": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var id string
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "event_id", &id); err != nil {
			return nil, err
		}
		return mutation(abi.Mutation{Op: "cancel_event", Scheduled: &abi.ScheduledEvent{EventID: id}}), nil
	},
}

// ---- evt ----

const defaultSalience = 25

// event unpacks the parameters shared by evt.*; scope adds those that decide
// who sees the event, and returns the scopes.
func event(params func() (pairs []any, scope func() []string)) builtinFunc {
	return func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var kind, id string
		var payload mapV
		var causes stringsV
		salience := int64(defaultSalience)
		pairs, scope := params()
		all := append([]any{"kind", &kind, "payload?", &payload}, pairs...)
		all = append(all, "salience?", &salience, "caused_by?", &causes, "event_id?", &id)
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, all...); err != nil {
			return nil, err
		}
		vis := scope()
		if len(vis) == 0 {
			return nil, fmt.Errorf("%s: nobody would see this event", b.Name())
		}
		return record{eventKind, &abi.Event{EventID: id, Type: kind, Visibility: vis, Salience: salience, CausedBy: causes, Payload: payload}}, nil
	}
}

var evtModule = module("evt", map[string]builtinFunc{
	"emit": event(func() ([]any, func() []string) {
		vis := stringsV{"public"}
		return []any{"visibility?", &vis}, func() []string { return vis }
	}),
	"public": event(func() ([]any, func() []string) { return nil, func() []string { return []string{"public"} } }),
	"scoped": event(func() ([]any, func() []string) {
		var actors, roles stringsV
		return []any{"actors?", &actors, "roles?", &roles}, func() []string {
			var vis []string
			for _, a := range actors {
				vis = append(vis, "actor:"+a)
			}
			for _, r := range roles {
				vis = append(vis, "role:"+r)
			}
			return vis
		}
	}),
})

// ---- param ----

type paramSpec struct{ spec abi.ParamSpec }

func (p *paramSpec) String() string        { return "<param " + p.spec.Name + ">" }
func (p *paramSpec) Type() string          { return "param" }
func (p *paramSpec) Freeze()               {}
func (p *paramSpec) Truth() starlark.Bool  { return true }
func (p *paramSpec) Hash() (uint32, error) { return 0, errors.New("unhashable: param") }

func param(typ string, extra func(p *abi.ParamSpec) (pairs []any, finish func() error)) builtinFunc {
	return func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		p := abi.ParamSpec{Type: typ, Required: true}
		pairs, finish := []any(nil), func() error { return nil }
		if extra != nil {
			pairs, finish = extra(&p)
		}
		all := append([]any{"name", &p.Name}, pairs...)
		all = append(all, "description?", &p.Description, "required?", &p.Required)
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, all...); err != nil {
			return nil, err
		}
		if p.Name == "" {
			return nil, fmt.Errorf("%s: name is empty", b.Name())
		}
		if err := finish(); err != nil {
			return nil, fmt.Errorf("%s: %w", b.Name(), err)
		}
		return &paramSpec{p}, nil
	}
}

var paramModule = module("param", map[string]builtinFunc{
	"int": param("int", func(p *abi.ParamSpec) ([]any, func() error) {
		var lo, hi starlark.Value
		bound := func(v starlark.Value) (*int64, error) {
			if v == nil || v == starlark.None {
				return nil, nil
			}
			var n int64
			err := starlark.AsInt(v, &n)
			return &n, err
		}
		return []any{"min?", &lo, "max?", &hi}, func() (err error) {
			if p.Min, err = bound(lo); err == nil {
				p.Max, err = bound(hi)
			}
			return err
		}
	}),
	"string": param("string", nil),
	"bool":   param("bool", nil),
	"enum": param("enum", func(p *abi.ParamSpec) ([]any, func() error) {
		return []any{"choices", (*stringsV)(&p.Enum)}, func() error {
			if len(p.Enum) == 0 {
				return errors.New("choices is empty")
			}
			return nil
		}
	}),
	"dynamic_enum": param("dynamic_enum", func(p *abi.ParamSpec) ([]any, func() error) {
		return []any{"resolver", &p.ResolverName}, func() error { return nil }
	}),
})

// ---- rng ----

const rngLocal = "rng"

func random(f func(r *rng, name string, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error)) builtinFunc {
	return func(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		r, ok := t.Local(rngLocal).(*rng)
		if !ok {
			return nil, fmt.Errorf("%s: only verbs, hooks, arbitrate, conflict resolvers and bots have a seed", b.Name())
		}
		return f(r, b.Name(), args, kwargs)
	}
}

var rngModule = module("rng", map[string]builtinFunc{
	// int returns a number in lo..hi, both included.
	"int": random(func(r *rng, name string, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var lo, hi int64
		if err := starlark.UnpackArgs(name, args, kwargs, "lo", &lo, "hi", &hi); err != nil {
			return nil, err
		}
		if lo > hi {
			return nil, fmt.Errorf("%s: empty range %d..%d", name, lo, hi)
		}
		return starlark.MakeInt64(int64(uint64(lo) + r.below(uint64(hi)-uint64(lo)+1))), nil
	}),
	"choice": random(func(r *rng, name string, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var seq starlark.Value
		if err := starlark.UnpackArgs(name, args, kwargs, "seq", &seq); err != nil {
			return nil, err
		}
		if s, ok := seq.(starlark.Indexable); ok && s.Len() > 0 {
			return s.Index(int(r.below(uint64(s.Len())))), nil
		}
		return nil, fmt.Errorf("%s: want a list with at least one element", name)
	}),
	// shuffle returns a new list.
	"shuffle": random(func(r *rng, name string, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var seq starlark.Iterable
		if err := starlark.UnpackArgs(name, args, kwargs, "seq", &seq); err != nil {
			return nil, err
		}
		s, err := elements(seq)
		if err != nil {
			return nil, err
		}
		for i := len(s) - 1; i > 0; i-- {
			j := r.below(uint64(i) + 1)
			s[i], s[j] = s[j], s[i]
		}
		return starlark.NewList(s), nil
	}),
})

// ---- gate, reject ----

type awaitedV []abi.AwaitedActor // a dict of actor ID to allowed verbs

func (p *awaitedV) Unpack(v starlark.Value) error {
	if v == starlark.None {
		return nil
	}
	d, ok := v.(*starlark.Dict)
	if !ok {
		return fmt.Errorf("got %s, want a dict of actor id to verbs", v.Type())
	}
	for _, kv := range d.Items() {
		id, ok := kv[0].(starlark.String)
		if !ok {
			return fmt.Errorf("actor id %s is not a string", kv[0])
		}
		verbs, err := toStrings(kv[1])
		if err != nil {
			return err
		}
		*p = append(*p, abi.AwaitedActor{ActorID: string(id), AllowedVerbs: verbs})
	}
	return nil
}

type requestsV []string // a list of requests

func (p *requestsV) Unpack(v starlark.Value) error {
	vs, err := elements(v)
	for _, e := range vs {
		q, ok := asRequest(e, requestKind)
		if !ok {
			return fmt.Errorf("got %s, want request", e.Type())
		}
		*p = append(*p, engine.RequestRef(q.ActorID, q.RequestID))
	}
	return err
}

func asRequest(v starlark.Value, kind *recordKind) (*abi.ActionRequest, bool) {
	r, ok := v.(record)
	if !ok || r.kind != kind {
		return nil, false
	}
	return r.raw.(*abi.ActionRequest), true
}

func decision(status abi.GateStatus, params func(d *abi.GateDecision) []any) builtinFunc {
	return func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		d := &abi.GateDecision{Status: status}
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, params(d)...); err != nil {
			return nil, err
		}
		return record{gateKind, d}, nil
	}
}

var gateModule = module("gate", map[string]builtinFunc{
	"wait": decision(abi.GateWait, func(d *abi.GateDecision) []any {
		return []any{"awaited", (*awaitedV)(&d.AwaitedActors)}
	}),
	"run": decision(abi.GateRun, func(d *abi.GateDecision) []any {
		return []any{"step_kind", &d.StepKind, "time_delta", (*timeV)(&d.TimeDelta), "requests?", (*requestsV)(&d.RunRequestIDs),
			"awaited?", (*awaitedV)(&d.AwaitedActors), "exec_mode?", &d.ExecMode}
	}),
	"jump": decision(abi.GateJump, func(d *abi.GateDecision) []any {
		return []any{"step_kind?", &d.StepKind, "awaited?", (*awaitedV)(&d.AwaitedActors)}
	}),
	"ended": decision(abi.GateEnded, func(d *abi.GateDecision) []any { return []any{"reason", &d.EndReason} }),
	// cancel marks a request that arbitrate overrides.
	"cancel": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var v starlark.Value
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "request", &v); err != nil {
			return nil, err
		}
		q, ok := asRequest(v, requestKind)
		if !ok {
			return nil, fmt.Errorf("%s: got %s, want request", b.Name(), v.Type())
		}
		return record{cancelKind, q}, nil
	},
})

// reject refuses an action. The message is shown to the acting player.
var reject = starlark.NewBuiltin("reject", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var msg string
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "message", &msg); err != nil {
		return nil, err
	}
	if msg == "" {
		return nil, errors.New("reject: message is empty")
	}
	return record{rejectKind, &msg}, nil
})

type batchIDsV []string // a list of batches or their IDs

func (p *batchIDsV) Unpack(v starlark.Value) error {
	vs, err := elements(v)
	for _, e := range vs {
		id, ok := starlark.AsString(e)
		if r, isRec := e.(record); isRec && r.kind == batchKind {
			id, ok = r.raw.(*abi.CandidateBatch).BatchID, true
		}
		if !ok {
			return fmt.Errorf("got %s, want batch", e.Type())
		}
		*p = append(*p, id)
	}
	return err
}

// resolve is the answer of a conflict resolver. Every batch in a conflict must be
// accepted or dropped, as a whole; the others are accepted unless dropped.
// mutations and events are added on top.
var resolveBuiltin = starlark.NewBuiltin("resolve", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	out := &abi.ConflictOutput{}
	var muts, evs starlark.Value = starlark.None, starlark.None
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "accept?", (*batchIDsV)(&out.AcceptedBatchIDs), "drop?", (*batchIDsV)(&out.DroppedBatchIDs),
		"mutations?", &muts, "events?", &evs); err != nil {
		return nil, err
	}
	m, err := output(muts)
	if err == nil && len(m.Events) > 0 {
		err = errors.New("holds an event")
	}
	if err != nil {
		return nil, fmt.Errorf("resolve: mutations: %w", err)
	}
	e, err := output(evs)
	if err == nil && len(e.Mutations) > 0 {
		err = errors.New("holds a mutation")
	}
	if err != nil {
		return nil, fmt.Errorf("resolve: events: %w", err)
	}
	out.Mutations, out.Events = m.Mutations, e.Events
	return record{resolveKind, out}, nil
})

// action is the choice of a bot or of default_action.
var actionBuiltin = starlark.NewBuiltin("action", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	a := &abi.ActionRequest{}
	var params mapV
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "verb", &a.Verb, "args?", &params, "rationale?", &a.Rationale); err != nil {
		return nil, err
	}
	a.Args = params
	return record{actionKind, a}, nil
})

// ---- lens ----

type entitiesV []abi.Entity

func (p *entitiesV) Unpack(v starlark.Value) error {
	vs, err := elements(v)
	for _, v := range vs {
		r, _ := v.(record)
		e, ok := r.raw.(*abi.Entity)
		if !ok {
			return fmt.Errorf("got %s, want entity", v.Type())
		}
		*p = append(*p, *e) // ProjectView copies what this shares with the world
	}
	return err
}

type relationsV []abi.Relation

func (p *relationsV) Unpack(v starlark.Value) error {
	vs, err := elements(v)
	for _, v := range vs {
		r, _ := v.(record)
		rel, ok := r.raw.(*abi.Relation)
		if !ok {
			return fmt.Errorf("got %s, want relation", v.Type())
		}
		*p = append(*p, *rel)
	}
	return err
}

type actorsV []abi.ActorRecord

func (p *actorsV) Unpack(v starlark.Value) error {
	vs, err := elements(v)
	for _, v := range vs {
		r, _ := v.(record)
		a, ok := r.raw.(*abi.ActorRecord)
		if !ok {
			return fmt.Errorf("got %s, want actor", v.Type())
		}
		*p = append(*p, *a)
	}
	return err
}

var lensModule = module("lens", map[string]builtinFunc{
	// view is what project_view returns. An entity or relation taken straight
	// from the world is shown whole; use lens.entity to show part of one.
	"view": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		v := &abi.StateSnapshot{Entities: []abi.Entity{}, Relations: []abi.Relation{}}
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "entities?", (*entitiesV)(&v.Entities), "relations?", (*relationsV)(&v.Relations),
			"actors?", (*actorsV)(&v.Actors)); err != nil {
			return nil, err
		}
		return record{viewKind, v}, nil
	},
	// entity shows only the props and tags named here.
	"entity": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var id, kind, owner string
		var props mapV
		var tags stringsV
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "id", &id, "kind", &kind, "props?", &props, "tags?", &tags, "owner_role?", &owner); err != nil {
			return nil, err
		}
		slices.Sort(tags)
		return wrapEntity(&abi.Entity{ID: id, Kind: kind, OwnerRole: owner, Props: props, Tags: slices.Compact(tags)}), nil
	},
	"relation": func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var r abi.Relation
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "from_id", &r.FromID, "rel_type", &r.RelType, "to_id", &r.ToID,
			"meta?", (*mapV)(&r.Meta)); err != nil {
			return nil, err
		}
		return wrapRelation(&r), nil
	},
})
