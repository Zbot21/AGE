package starlark

import (
	"errors"
	"fmt"
	"slices"

	"go.starlark.net/starlark"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
)

// ErrStepBudget is wrapped by the error of a script that ran for too long.
var ErrStepBudget = errors.New("starlark: step budget exhausted")

// Runtime implements abi.Runtime for one loaded cartridge. Everything in it is
// frozen after loading, so it may serve several engines at once.
type Runtime struct {
	manifest     abi.CartridgeManifest
	maxSteps     uint64
	initMaxSteps uint64

	verbs     map[string]*verbDecl
	verbOrder []*verbDecl
	hooks     map[string]starlark.Callable
	resolvers map[string]starlark.Callable
	bots      map[string]starlark.Callable

	checkGate, projectView             starlark.Callable
	arbitrate, validate, defaultAction starlark.Callable // nil when not declared
	resolveConflicts                   starlark.Callable // likewise, or under a builtin policy
}

var _ abi.Runtime = (*Runtime)(nil)

// freeze makes functions that no module global refers to immutable as well.
func (r *Runtime) freeze() {
	fs := []starlark.Callable{r.checkGate, r.projectView, r.arbitrate, r.validate, r.defaultAction, r.resolveConflicts}
	for _, d := range r.verbOrder {
		fs = append(fs, d.run, d.canUse)
	}
	for _, m := range []map[string]starlark.Callable{r.hooks, r.resolvers, r.bots} {
		for _, f := range m {
			fs = append(fs, f)
		}
	}
	for _, f := range fs {
		if f != nil {
			f.Freeze()
		}
	}
}

// call runs one script function in a fresh thread with its own budget. A nil
// seed means the function may not use rng.
func call(fn starlark.Callable, budget uint64, seed *uint64, args ...starlark.Value) (starlark.Value, error) {
	t := &starlark.Thread{Name: fn.Name()}
	t.SetMaxExecutionSteps(budget)
	if seed != nil {
		t.SetLocal(rngLocal, &rng{*seed})
	}
	v, err := starlark.Call(t, fn, args, nil)
	if err != nil {
		if t.ExecutionSteps() >= budget {
			return nil, fmt.Errorf("%w (%d steps): %w", ErrStepBudget, budget, describe(err))
		}
		return nil, describe(err)
	}
	return v, nil
}

func (r *Runtime) Manifest() abi.CartridgeManifest { return r.manifest }

func (r *Runtime) ListVerbs(role string) []abi.VerbSpec {
	out := []abi.VerbSpec{}
	for _, d := range r.verbOrder {
		if slices.Contains(d.spec.Roles, role) {
			out = append(out, d.spec)
		}
	}
	return out
}

func (r *Runtime) CheckGate(w abi.WorldReadOnly, pending []abi.ActionRequest, controls []abi.ControlInput) (abi.GateDecision, error) {
	v, err := call(r.checkGate, r.maxSteps, nil, record{worldKind, w}, newList(pending, wrapRequest), newList(controls, wrapControl))
	if err != nil {
		return abi.GateDecision{}, err
	}
	rec, _ := v.(record)
	d, ok := rec.raw.(*abi.GateDecision)
	if !ok {
		return abi.GateDecision{}, fmt.Errorf("check_gate returned %s, want gate.*", v.Type())
	}
	// The script may have built this decision when it was loaded.
	out := *d
	out.RunRequestIDs = slices.Clone(d.RunRequestIDs)
	out.AwaitedActors = slices.Clone(d.AwaitedActors)
	for i := range out.AwaitedActors {
		out.AwaitedActors[i].AllowedVerbs = slices.Clone(out.AwaitedActors[i].AllowedVerbs)
	}
	return out, nil
}

func (r *Runtime) CanUse(actorID, role, verb string, w abi.WorldReadOnly) (bool, error) {
	d := r.verbs[verb]
	if d == nil || !slices.Contains(d.spec.Roles, role) {
		return false, nil
	}
	if d.canUse == nil {
		return true, nil
	}
	v, err := call(d.canUse, r.maxSteps, nil, worldCtx(w, actorID, role), record{worldKind, w})
	if err != nil {
		return false, err
	}
	ok, isBool := v.(starlark.Bool)
	if !isBool {
		return false, fmt.Errorf("can_use of %q returned %s, want bool", verb, v.Type())
	}
	return bool(ok), nil
}

func worldCtx(w abi.WorldReadOnly, actorID, role string) starlark.Value {
	return record{ctxKind, &callCtx{step: w.Step(), time: w.Time(), kind: w.StepKind(), actor: actorID, role: role}}
}

func (r *Runtime) ResolveEnum(actorID, role, resolver string, view abi.StateSnapshot) ([]string, error) {
	f := r.resolvers[resolver]
	if f == nil {
		return nil, fmt.Errorf("there is no resolver %q", resolver)
	}
	ctx := record{ctxKind, &callCtx{step: view.Step, time: view.Time, kind: view.StepKind, actor: actorID, role: role}}
	v, err := call(f, r.maxSteps, nil, ctx, record{viewKind, &view})
	if err != nil {
		return nil, err
	}
	out, err := toStrings(v)
	if err != nil {
		return nil, fmt.Errorf("resolver %q: %w", resolver, err)
	}
	return out, nil
}

func (r *Runtime) CallVerb(name string, in abi.ExecInput) (abi.ExecOutput, error) {
	d := r.verbs[name]
	if d == nil {
		return abi.ExecOutput{}, fmt.Errorf("there is no verb %q", name)
	}
	v, err := call(d.run, r.maxSteps, &in.Seed, execCtx(&in), record{worldKind, in.World}, toDict(in.Args))
	if err != nil {
		return abi.ExecOutput{}, err
	}
	if rec, ok := v.(record); ok && rec.kind == rejectKind {
		return abi.ExecOutput{Error: *rec.raw.(*string)}, nil
	}
	return output(v)
}

func (r *Runtime) CallHook(name string, in abi.ExecInput) (abi.ExecOutput, error) {
	f := r.hooks[name]
	if f == nil {
		return abi.ExecOutput{}, fmt.Errorf("there is no hook %q", name)
	}
	budget := r.maxSteps
	if name == r.manifest.InitHook || name == r.manifest.MigrateHook {
		budget = r.initMaxSteps
	}
	v, err := call(f, budget, &in.Seed, execCtx(&in), record{worldKind, in.World})
	if err != nil {
		return abi.ExecOutput{}, err
	}
	return output(v)
}

func execCtx(in *abi.ExecInput) starlark.Value {
	c := &callCtx{step: in.Step, time: in.Time, kind: in.StepKind, actor: in.ActorID, role: in.Role, event: in.ScheduledEvent}
	c.ids, _ = in.World.(abi.IDAllocator)
	return record{ctxKind, c}
}

// output collects the mut.* and evt.* values a script returned, in order.
// Lists may be nested, and None is skipped, so that helpers compose.
func output(v starlark.Value) (abi.ExecOutput, error) {
	var out abi.ExecOutput
	err := flatten(v, 0, func(v starlark.Value) error {
		if r, ok := v.(record); ok {
			switch raw := r.raw.(type) {
			case *abi.Mutation:
				out.Mutations = append(out.Mutations, *raw)
				return nil
			case *abi.Event:
				out.Events = append(out.Events, *raw)
				return nil
			}
		}
		return fmt.Errorf("returned a %s, want mut.* and evt.* values", v.Type())
	})
	return out, err
}

func flatten(v starlark.Value, depth int, leaf func(starlark.Value) error) error {
	if depth > abi.MaxDepth {
		return errors.New("returned lists are nested too deeply")
	}
	switch v := v.(type) {
	case starlark.NoneType:
		return nil
	case *starlark.List, starlark.Tuple, *lazyList:
		seq := v.(starlark.Indexable)
		for i := range seq.Len() {
			if err := flatten(seq.Index(i), depth+1, leaf); err != nil {
				return err
			}
		}
		return nil
	}
	return leaf(v)
}

// ArbitrateIntents keeps arrival order unless the cartridge declares arbitrate.
func (r *Runtime) ArbitrateIntents(in abi.ArbitrateInput) (abi.ArbitrateOutput, error) {
	if r.arbitrate == nil {
		return abi.ArbitrateOutput{OrderedRequests: in.Requests}, nil
	}
	ctx := record{ctxKind, &callCtx{step: in.Step, time: in.Time, kind: in.StepKind}}
	v, err := call(r.arbitrate, r.maxSteps, &in.Seed, ctx, record{worldKind, in.World}, newList(in.Requests, wrapRequest))
	if err != nil {
		return abi.ArbitrateOutput{}, err
	}
	var out abi.ArbitrateOutput
	err = flatten(v, 0, func(v starlark.Value) error {
		if q, ok := asRequest(v, requestKind); ok {
			out.OrderedRequests = append(out.OrderedRequests, *q)
		} else if q, ok := asRequest(v, cancelKind); ok {
			out.Cancelled = append(out.Cancelled, engine.RequestRef(q.ActorID, q.RequestID))
		} else if ev, ok := v.(record); ok && ev.kind == eventKind {
			out.Events = append(out.Events, *ev.raw.(*abi.Event))
		} else {
			return fmt.Errorf("arbitrate returned a %s, want requests, gate.cancel(...) and evt.* values", v.Type())
		}
		return nil
	})
	return out, err
}

// ValidateInvariants reads a returned string as the reason of a violation;
// None or True mean the world is sound.
func (r *Runtime) ValidateInvariants(w abi.WorldReadOnly, dirty abi.DirtySet) (bool, string, error) {
	if r.validate == nil {
		return true, "", nil
	}
	budget := r.maxSteps
	if g, ok := w.(interface{ Genesis() bool }); ok && g.Genesis() {
		budget = r.initMaxSteps // every record init made is dirty
	}
	v, err := call(r.validate, budget, nil, record{worldKind, w}, record{dirtyKind, &dirty})
	if err != nil {
		return false, "", err
	}
	switch v := v.(type) {
	case starlark.NoneType:
		return true, "", nil
	case starlark.Bool:
		if v {
			return true, "", nil
		}
		return false, "an invariant is broken", nil
	case starlark.String:
		return false, string(v), nil
	}
	return false, "", fmt.Errorf("validate returned %s, want None or a reason", v.Type())
}

func (r *Runtime) ProjectView(actorID, role string, w abi.WorldReadOnly) (abi.StateSnapshot, error) {
	v, err := call(r.projectView, r.maxSteps, nil, worldCtx(w, actorID, role), record{worldKind, w})
	if err != nil {
		return abi.StateSnapshot{}, err
	}
	rec, _ := v.(record)
	view, ok := rec.raw.(*abi.StateSnapshot)
	if !ok {
		return abi.StateSnapshot{}, fmt.Errorf("project_view returned %s, want lens.view(...)", v.Type())
	}
	// The script may have built this view, or parts of it, when it was loaded.
	out := *view
	out.Step, out.Time, out.StepKind = w.Step(), w.Time(), w.StepKind()
	out.Entities = cloneAll(view.Entities, cloneEntity)
	out.Relations = cloneAll(view.Relations, cloneRelation)
	out.Actors = slices.Clone(view.Actors)
	return out, nil
}

func cloneAll[T any](s []T, clone func(T) T) []T {
	out := make([]T, len(s))
	for i, v := range s {
		out[i] = clone(v)
	}
	return out
}

func cloneEntity(e abi.Entity) abi.Entity {
	e.Tags, e.Props = append([]string{}, e.Tags...), abi.CloneMap(e.Props)
	return e
}

func cloneRelation(r abi.Relation) abi.Relation {
	r.Meta = abi.CloneMap(r.Meta)
	return r
}

// CallBot runs a bot, which is given its actor's view and dice, and no world.
func (r *Runtime) CallBot(name string, in abi.BotInput) (abi.ActionRequest, error) {
	f := r.bots[name]
	if f == nil {
		return abi.ActionRequest{}, fmt.Errorf("there is no bot %q", name)
	}
	ctx := record{ctxKind, &callCtx{step: in.Step, time: in.Time, kind: in.View.StepKind, actor: in.ActorID, role: in.Role}}
	v, err := call(f, r.maxSteps, &in.Seed, ctx, record{viewKind, &in.View})
	if err != nil {
		return abi.ActionRequest{}, err
	}
	a, ok := asRequest(v, actionKind)
	if !ok {
		return abi.ActionRequest{}, fmt.Errorf("bot %q returned %s, want action(...)", name, v.Type())
	}
	out := *a // the engine fills in who acts
	out.Args = abi.CloneMap(a.Args)
	return out, nil
}

// DefaultAction returns nil when the cartridge has no default for the actor.
func (r *Runtime) DefaultAction(actorID, role string, w abi.WorldReadOnly) (*abi.ActionRequest, error) {
	if r.defaultAction == nil {
		return nil, nil
	}
	v, err := call(r.defaultAction, r.maxSteps, nil, worldCtx(w, actorID, role), record{worldKind, w})
	if err != nil || v == starlark.None {
		return nil, err
	}
	a, ok := asRequest(v, actionKind)
	if !ok {
		return nil, fmt.Errorf("default_action returned %s, want action(...) or None", v.Type())
	}
	out := *a // the engine fills in who acts
	out.Args = abi.CloneMap(a.Args)
	return &out, nil
}

// ResolveConflicts calls the function named by conflict_policy, which sees the
// world as all batches saw it and answers with resolve(...).
func (r *Runtime) ResolveConflicts(in abi.ConflictInput) (abi.ConflictOutput, error) {
	if r.resolveConflicts == nil {
		return abi.ConflictOutput{}, errors.New("the cartridge declares no function to resolve conflicts")
	}
	c := &callCtx{step: in.Step, time: in.Time, kind: in.StepKind}
	c.ids, _ = in.World.(abi.IDAllocator)
	v, err := call(r.resolveConflicts, r.maxSteps, &in.Seed, record{ctxKind, c}, record{worldKind, in.World},
		newList(in.Batches, wrapBatch), newList(in.Conflicts, wrapConflict))
	if err != nil {
		return abi.ConflictOutput{}, err
	}
	rec, _ := v.(record)
	out, ok := rec.raw.(*abi.ConflictOutput)
	if !ok {
		return abi.ConflictOutput{}, fmt.Errorf("%s returned %s, want resolve(...)", r.resolveConflicts.Name(), v.Type())
	}
	return *out, nil
}
