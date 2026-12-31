package engine

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// Step evaluates the gate and commits at most one step.
func (e *Engine) Step() (StepReport, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.step()
}

// RunUntilBlocked commits steps until the gate waits or ends, or max steps have
// been committed (0 means no limit). It returns the last report.
func (e *Engine) RunUntilBlocked(max uint64) (rep StepReport, steps uint64, err error) {
	for max == 0 || steps < max {
		rep, err = e.Step()
		if err != nil || !rep.Committed {
			break
		}
		steps++
	}
	return rep, steps, err
}

func (e *Engine) step() (StepReport, error) {
	if e.err != nil {
		return StepReport{Row: e.row}, e.err
	}
	e.phase(1)
	gate, err := e.gate()
	if err != nil {
		return StepReport{Row: e.row}, err
	}
	rep := StepReport{Status: gate.Status, Row: e.row, EndReason: gate.EndReason}
	switch gate.Status {
	case abi.GateWait, abi.GateEnded:
		return rep, e.flush() // idle: inputs still pending become durable
	case abi.GateRun, abi.GateJump:
	default:
		return rep, e.halt("CheckGate returned an unknown status", fmt.Errorf("%q", gate.Status))
	}
	if err := e.runStep(gate); err != nil {
		return StepReport{Status: gate.Status, Row: e.row}, err
	}
	rep.Committed, rep.Row = true, e.row
	return rep, nil
}

// gate returns CheckGate's decision for the current state and queued inputs.
func (e *Engine) gate() (abi.GateDecision, error) {
	if e.decision == nil {
		controls := make([]abi.ControlInput, len(e.controls))
		for i, in := range e.controls {
			r := &in.row
			controls[i] = abi.ControlInput{ControlID: r.RequestID, Kind: r.Verb, ActorID: r.ActorID, Payload: r.Args}
		}
		d, err := e.checkGate(e.committedWorld(), e.requests, controls)
		if err != nil {
			return d, e.halt("CheckGate failed", err)
		}
		e.decision = &d
	}
	return *e.decision, nil
}

func (e *Engine) checkGate(w *world, pending []abi.ActionRequest, controls []abi.ControlInput) (abi.GateDecision, error) {
	reqs := slices.Clip(pending)
	return guard(func() (abi.GateDecision, error) { return e.cart.Runtime.CheckGate(w, reqs, controls) })
}

// run is the staging area of one step. Nothing in it touches the engine until
// finish, so abandoning a run leaves the last committed step intact.
type run struct {
	e            *Engine
	ov           *store.Overlay
	step         uint64 // committed step this run builds on; what scripts see and seeds use
	next         uint64 // number this run commits as
	time         uint64
	startTime    uint64
	kind         string
	startSeq     uint64 // scheduled_seq before the step; larger ones were scheduled by it
	sameStep     int
	events       []store.EventRow
	audit        []store.AuditRow
	settled      []settlement
	keepControls bool     // leave queued controls for the next step
	logRows      []*input // log rows that must be written only if this run commits
	versions     []store.CartridgeVersion
}

type settlement struct {
	in  *input
	res Result
}

func (e *Engine) newRun(kind string, next uint64) *run {
	ov := store.NewOverlay(e.graph)
	return &run{e: e, ov: ov, step: e.row.Step, next: next, time: e.row.Time, startTime: e.row.Time, kind: kind, startSeq: ov.ScheduledSeq()}
}

func (r *run) world() *world {
	return &world{ov: r.ov, step: r.step, time: r.time, kind: r.kind, connected: r.e.connected, genesis: !r.e.started}
}

func (r *run) seed(phase, key string) uint64 { return subSeed(r.e.seed, r.step, phase, key) }

func (e *Engine) runStep(gate abi.GateDecision) error {
	mode := gate.ExecMode
	switch mode {
	case "":
		mode = e.manifest.ExecMode
	case abi.ExecSequential, abi.ExecSimultaneous:
	default:
		return e.halt("CheckGate returned an unknown exec_mode", fmt.Errorf("%q", mode))
	}
	if !utf8.ValidString(gate.StepKind) {
		return e.halt("CheckGate returned an invalid step_kind", nil)
	}
	r := e.newRun(gate.StepKind, e.nextStep())
	chosen, err := e.choose(gate.RunRequestIDs)
	if err != nil {
		return e.halt("CheckGate chose an invalid request", err)
	}

	e.phase(2)
	target := r.time + gate.TimeDelta
	if gate.Status == abi.GateJump {
		due, ok := r.ov.NextScheduledTime()
		if !ok {
			return e.halt("GateJump with an empty scheduled event queue", nil)
		}
		target = max(r.time, due)
		if r.kind == "" {
			r.kind = "scheduled"
		}
	} else if gate.TimeDelta > math.MaxUint64-r.time {
		return e.halt("game time overflow", nil)
	}
	if err := r.advance(target); err != nil {
		return err
	}
	ordered, err := r.arbitrate(chosen)
	if err != nil {
		return err
	}

	e.phase(3)
	if mode == abi.ExecSimultaneous {
		return r.simultaneous(ordered)
	}
	for _, in := range ordered {
		if err := r.action(in); err != nil {
			return err
		}
	}
	if err := r.endHooks(); err != nil {
		return err
	}
	return r.finish()
}

// endHooks is Phase 4: the end-of-step hooks of this kind of step, and the
// events that they or the actions made due at once.
func (r *run) endHooks() error {
	e := r.e
	e.phase(4)
	for _, h := range e.manifest.OnStepEnd {
		if len(h.StepKinds) == 0 || slices.Contains(h.StepKinds, r.kind) {
			if err := r.callHook(h.Name, "hook", h.Name, nil); err != nil {
				return err
			}
		}
	}
	return r.advance(r.time)
}

// RequestRef names a pending request unambiguously in GateDecision.RunRequestIDs
// when two actors happen to use the same request_id.
func RequestRef(actorID, requestID string) string { return actorID + "\x00" + requestID }

// choose resolves RunRequestIDs to pending inputs in arrival order. A bare
// request_id selects every pending request with that ID.
func (e *Engine) choose(ids []string) ([]*input, error) {
	want := make(map[string]bool, len(ids)) // value: matched
	for _, id := range ids {
		want[id] = false
	}
	var out []*input
	for _, in := range e.pending {
		_, bare := want[in.row.RequestID]
		ref := RequestRef(in.row.ActorID, in.row.RequestID)
		_, full := want[ref]
		if bare {
			want[in.row.RequestID] = true
		}
		if full {
			want[ref] = true
		}
		if bare || full {
			out = append(out, in)
		}
	}
	for _, id := range ids {
		if !want[id] {
			return nil, fmt.Errorf("request %q is not pending", id)
		}
	}
	return out, nil
}

// advance moves game time to target, stopping at every due event on the way so
// each fires at its exact due time.
func (r *run) advance(target uint64) error {
	for {
		ev := r.ov.PeekScheduled()
		if ev == nil || ev.DueTime > target {
			r.time = target
			return nil
		}
		r.time = max(r.time, ev.DueTime)
		if ev.ScheduledSeq > r.startSeq {
			if r.sameStep++; r.sameStep > maxSameStepTriggers {
				return r.e.halt(fmt.Sprintf("more than %d events scheduled and fired within one step", maxSameStepTriggers),
					fmt.Errorf("hook %q, event %q", ev.HookName, ev.EventID))
			}
		}
		r.ov.PopScheduled()
		r.audit = append(r.audit, store.AuditRow{Step: r.next, Kind: store.AuditFire, BatchID: ev.EventID})
		if err := r.callHook(ev.HookName, "sched", ev.EventID, ev); err != nil {
			return err
		}
	}
}

// arbitrate orders the chosen requests; the returned order is their priority.
func (r *run) arbitrate(chosen []*input) ([]*input, error) {
	if len(chosen) == 0 {
		return nil, nil
	}
	reqs := make([]abi.ActionRequest, len(chosen))
	left := make(map[reqKey]*input, len(chosen))
	for i, in := range chosen {
		reqs[i] = in.request()
		left[reqKey{in.row.ActorID, in.row.RequestID}] = in
	}
	out, err := guard(func() (abi.ArbitrateOutput, error) {
		return r.e.cart.Runtime.ArbitrateIntents(abi.ArbitrateInput{Step: r.step, Time: r.time, StepKind: r.kind,
			Seed: r.seed("arbitrate", ""), Requests: reqs, World: r.world()})
	})
	if err != nil {
		return nil, r.e.halt("ArbitrateIntents failed", err)
	}
	ordered := make([]*input, 0, len(chosen))
	for _, req := range out.OrderedRequests {
		k := reqKey{req.ActorID, req.RequestID}
		if left[k] == nil {
			return nil, r.e.halt("ArbitrateIntents returned a request it was not given, or twice", fmt.Errorf("%q", req.RequestID))
		}
		ordered = append(ordered, left[k])
		delete(left, k)
	}
	for _, in := range chosen {
		k := reqKey{in.row.ActorID, in.row.RequestID}
		if left[k] == nil {
			continue
		}
		if !slices.Contains(out.Cancelled, k.request) && !slices.Contains(out.Cancelled, RequestRef(k.actor, k.request)) {
			return nil, r.e.halt("ArbitrateIntents neither ordered nor cancelled a request", fmt.Errorf("%q", k.request))
		}
		r.settle(in, store.StatusDropped, "cancelled", "the action was overridden")
	}
	evs, err := r.stampEvents(out.Events, nil, nil)
	if err != nil {
		return nil, r.e.halt("ArbitrateIntents emitted an invalid event", err)
	}
	if len(evs) > 0 {
		r.record(batch{id: "arbitrate"}, evs)
	}
	return ordered, nil
}

// retired returns the actors that this step has retired, also those that it has
// spawned again since.
func (r *run) retired() map[string]bool {
	var out map[string]bool
	if len(r.ov.DirtyActors()) == 0 {
		return out
	}
	for i := range r.audit {
		for _, m := range r.audit[i].Mutations {
			if m.Op == "retire_actor" {
				if out == nil {
					out = map[string]bool{}
				}
				out[m.Actor.ActorID] = true
			}
		}
	}
	return out
}

func (r *run) settle(in *input, status, code, msg string) {
	r.settled = append(r.settled, settlement{in, Result{Status: status, Code: code, Message: msg, Step: r.next}})
}

// callVerb asks once more whether the actor may use the verb, and runs it on the
// world as it is staged now. It changes nothing but the ID counters.
func (r *run) callVerb(in *input) (w *execWorld, out abi.ExecOutput, can bool, err error) {
	req := in.request()
	rt := r.e.cart.Runtime
	a, ok := r.ov.GetActor(req.ActorID)
	if !ok || !a.Active || a.Role != req.Role {
		return nil, out, false, nil
	}
	if can, err = guard(func() (bool, error) { return rt.CanUse(req.ActorID, req.Role, req.Verb, r.world()) }); err != nil || !can {
		return nil, out, can, err
	}
	w = &execWorld{world: *r.world()}
	out, err = guard(func() (abi.ExecOutput, error) {
		return rt.CallVerb(req.Verb, abi.ExecInput{Step: r.step, Time: r.time, StepKind: r.kind, Seed: r.seed("verb", req.ActorID),
			ActorID: req.ActorID, Role: req.Role, Verb: req.Verb, Args: abi.CloneMap(req.Args), World: w})
	})
	return w, out, true, err
}

// action runs one arbitrated action of a sequential step. Any failure discards only this action's
// changes; the error is non-nil only if the whole run must halt.
func (r *run) action(in *input) error {
	sp := r.ov.Savepoint()
	crash := func(err error) {
		r.ov.Rollback(sp)
		r.diagnose(in, "script_error", err.Error())
		r.settle(in, store.StatusDropped, "script_error", "the action could not be processed")
	}
	w, out, can, err := r.callVerb(in)
	if err != nil {
		crash(err)
		return nil
	}
	if !can {
		r.diagnose(in, "action_fizzled", "")
		r.settle(in, store.StatusFizzled, "action_fizzled", "the action is no longer possible")
		return nil
	}
	if out.Error != "" {
		r.ov.Rollback(sp)
		r.settle(in, store.StatusRejected, "rule_rejected", strings.ToValidUTF8(out.Error, "�"))
		return nil
	}
	b := batch{id: in.row.RequestID, actor: in.row.ActorID, muts: out.Mutations}
	if err := r.stage(&b); err != nil {
		crash(err)
		return nil
	}
	evs, err := r.stampEvents(out.Events, w, nil)
	if err != nil {
		crash(err)
		return nil
	}
	ok, reason, err := r.validate(r.ov.DirtySince(sp))
	if err != nil {
		return r.e.halt("ValidateInvariants failed", err)
	}
	if !ok {
		r.ov.Rollback(sp)
		r.diagnose(in, "invariant_violation", reason)
		r.settle(in, store.StatusDropped, "invariant_violation", "the action would break a rule of the world")
		return nil
	}
	r.record(b, evs)
	r.settle(in, store.StatusCommitted, "", "")
	return nil
}

func (r *run) validate(d abi.DirtySet) (ok bool, reason string, err error) {
	ok, err = guard(func() (bool, error) {
		var ok bool
		var err error
		ok, reason, err = r.e.cart.Runtime.ValidateInvariants(r.world(), d)
		return ok, err
	})
	return ok, reason, err
}

// diagnose emits an engine event visible to the actor and the DM, keeping the
// raw detail in the audit log only.
func (r *run) diagnose(in *input, typ, detail string) {
	ev := abi.Event{EventID: r.ov.NextEventID(), Type: typ,
		Visibility: sortedSet([]string{"actor:" + in.row.ActorID, "role:dm"}),
		Payload:    map[string]abi.Value{"request_id": abi.Str(in.row.RequestID), "verb": abi.Str(in.row.Verb)}}
	r.emit(ev)
	r.audit = append(r.audit, store.AuditRow{Step: r.next, Kind: typ, BatchID: in.row.RequestID, ActorID: in.row.ActorID,
		Events: []store.EventRef{{EventID: ev.EventID}}, Detail: detail})
}

// callHook runs an init, scheduled, step-end or migrate hook. World hooks are
// all-or-nothing for the run itself: any failure halts it.
func (r *run) callHook(name, phase, key string, ev *abi.ScheduledEvent) error {
	w := &execWorld{world: *r.world()}
	in := abi.ExecInput{Step: r.step, Time: r.time, StepKind: r.kind, Seed: r.seed(phase, key), World: w}
	b := batch{id: "hook:" + name}
	if ev != nil {
		c := *ev
		c.Payload = abi.CloneMap(ev.Payload)
		in.ScheduledEvent = &c
		c.CausedBy = slices.Clone(ev.CausedBy)
		b.id, b.causes = "sched:"+ev.EventID, ev.CausedBy
	}
	out, err := guard(func() (abi.ExecOutput, error) { return r.e.cart.Runtime.CallHook(name, in) })
	if err == nil && out.Error != "" {
		err = errors.New(out.Error)
	}
	if err != nil {
		return r.e.halt(fmt.Sprintf("hook %q failed", name), err)
	}
	b.muts = out.Mutations
	if err := r.stage(&b); err != nil {
		return r.e.halt(fmt.Sprintf("hook %q returned an invalid mutation", name), err)
	}
	evs, err := r.stampEvents(out.Events, w, b.causes)
	if err != nil {
		return r.e.halt(fmt.Sprintf("hook %q emitted an invalid event", name), err)
	}
	if len(b.muts) > 0 || len(evs) > 0 {
		r.record(b, evs)
	}
	return nil
}

// batch is one atomic group of mutations. causes is the caused_by list of the
// scheduled event that triggered it; it carries over to whatever the batch
// schedules or emits without naming causes of its own.
type batch struct {
	id     string
	actor  string
	causes []string
	muts   []abi.Mutation
}

// stage checks a batch against the manifest and applies it to the overlay.
func (r *run) stage(b *batch) error {
	muts := slices.Clone(b.muts)
	for i := range muts {
		m := &muts[i]
		if m.Op == "create" && len(r.e.kinds) > 0 && !r.e.kinds[m.Kind] {
			return fmt.Errorf("mutation %d: entity kind %q is not declared by the cartridge", i, m.Kind)
		}
		if m.Op == "schedule_event" && m.Scheduled != nil {
			if !r.e.hooks[m.Scheduled.HookName] {
				return fmt.Errorf("mutation %d: hook %q is not declared by the cartridge", i, m.Scheduled.HookName)
			}
			if len(m.Scheduled.CausedBy) == 0 && len(b.causes) > 0 {
				ev := *m.Scheduled
				ev.CausedBy = b.causes
				m.Scheduled = &ev
			}
		}
	}
	b.muts = muts
	return r.ov.Apply(muts)
}

func (r *run) applyBatch(b batch) error {
	if err := r.stage(&b); err != nil {
		return err
	}
	r.record(b, nil)
	return nil
}

// record commits a successful batch to the step's logs.
func (r *run) record(b batch, evs []abi.Event) {
	refs := make([]store.EventRef, len(evs))
	for i, ev := range evs {
		refs[i] = store.EventRef{EventID: ev.EventID, CausedBy: ev.CausedBy}
		r.emit(ev)
	}
	r.audit = append(r.audit, store.AuditRow{Step: r.next, Kind: store.AuditBatch, BatchID: b.id, ActorID: b.actor, Mutations: b.muts, Events: refs})
}

// emit appends to the chronicle at the current game time.
func (r *run) emit(ev abi.Event) {
	r.events = append(r.events, store.EventRow{Step: r.next, Time: r.time, Event: ev})
}

// stampEvents validates cartridge events and gives each a unique ID: one the
// batch took from NextEventID, or a fresh one. Events that declare no
// visibility are shown to the DM only.
func (r *run) stampEvents(evs []abi.Event, w *execWorld, causes []string) ([]abi.Event, error) {
	out := make([]abi.Event, 0, len(evs))
	for i, ev := range evs {
		if ev.EventID == "" {
			ev.EventID = r.ov.NextEventID()
		} else if w == nil || !w.issued[ev.EventID] {
			return nil, fmt.Errorf("event %d: event_id %q was not issued to this batch by NextEventID, or is used twice", i, ev.EventID)
		} else {
			delete(w.issued, ev.EventID)
		}
		if ev.Type == "" || !utf8.ValidString(ev.Type) {
			return nil, fmt.Errorf("event %d: bad type", i)
		}
		if ev.Salience < 0 || ev.Salience > 100 {
			return nil, fmt.Errorf("event %d: salience %d is outside 0..100", i, ev.Salience)
		}
		if len(ev.CausedBy) == 0 {
			ev.CausedBy = causes
		}
		ev.CausedBy = slices.Clone(ev.CausedBy)
		if slices.ContainsFunc(ev.CausedBy, func(id string) bool { return id == "" || !utf8.ValidString(id) }) {
			return nil, fmt.Errorf("event %d: bad caused_by", i)
		}
		if len(ev.Visibility) == 0 {
			ev.Visibility = []string{"role:dm"}
		}
		ev.Visibility = sortedSet(ev.Visibility)
		for _, v := range ev.Visibility {
			role, isRole := strings.CutPrefix(v, "role:")
			actor, isActor := strings.CutPrefix(v, "actor:")
			if !utf8.ValidString(v) || (v != "public" && (!isRole || role == "") && (!isActor || actor == "")) {
				return nil, fmt.Errorf("event %d: bad visibility scope %q", i, v)
			}
		}
		if err := abi.ValidateMap(ev.Payload); err != nil {
			return nil, fmt.Errorf("event %d: %w", i, err)
		}
		ev.Payload = abi.CloneMap(ev.Payload)
		out = append(out, ev)
	}
	return out, nil
}

// finish is Phases 5 and 6. A world that a hook left broken halts the run.
func (r *run) finish() error {
	e := r.e
	e.phase(5)
	ok, reason, err := r.validate(r.ov.Dirty())
	if err != nil {
		return e.halt("ValidateInvariants failed", err)
	}
	if !ok {
		return e.halt("an end-of-step invariant is broken", errors.New(reason))
	}
	return r.commit()
}

// commit completes a step whose final world is known to be sound: the prompt
// bookkeeping for the next gate, hashing, the atomic commit, and the wakes.
func (r *run) commit() error {
	e := r.e

	// Ask the gate who is awaited next, so prompt steps are part of this
	// step's hashed state.
	settled := make(map[*input]bool, len(r.settled))
	for _, s := range r.settled {
		settled[s.in] = true
	}
	// What a retired actor still wanted can never run, and must not stand in the
	// way of whoever plays the actor if it is spawned again.
	for _, id := range slices.Sorted(maps.Keys(r.retired())) {
		if in := e.pendingBy[id]; in != nil && !settled[in] {
			r.settle(in, store.StatusDropped, "actor_retired", "the actor was retired before its action could run")
			settled[in] = true
		}
	}
	var pending []*input
	var requests []abi.ActionRequest
	for i, in := range e.pending {
		if !settled[in] {
			pending, requests = append(pending, in), append(requests, e.requests[i])
		}
	}
	after := r.world()
	after.step = r.next
	gate, err := e.checkGate(after, requests, nil)
	if err != nil {
		return e.halt("CheckGate failed", err)
	}
	eng := r.ov.Engine()
	verbs := make(map[string][]string, len(gate.AwaitedActors))
	prompts := make(map[string]uint64, len(gate.AwaitedActors))
	for _, a := range gate.AwaitedActors {
		if !utf8.ValidString(a.ActorID) || slices.ContainsFunc(a.AllowedVerbs, func(v string) bool { return !utf8.ValidString(v) }) {
			return e.halt("CheckGate awaits an invalid actor or verb", nil)
		}
		verbs[a.ActorID] = sortedSet(a.AllowedVerbs)
		prompts[a.ActorID] = r.next
		if old, ok := eng.PromptSteps[a.ActorID]; ok && r.time == r.startTime && slices.Equal(verbs[a.ActorID], e.promptVerbs[a.ActorID]) {
			prompts[a.ActorID] = old
		}
	}
	eng.PromptSteps = prompts
	r.ov.SetEngine(eng)

	changes := r.ov.Changes()
	var stateHash store.Digest
	if e.hasher != nil {
		e.hasher.Update(changes)
		stateHash = e.hasher.Root(r.time)
	}
	events := make([]abi.Event, len(r.events))
	for i := range r.events {
		events[i] = r.events[i].Event
	}
	row := store.StepRow{Step: r.next, Time: r.time, StepKind: r.kind, StateHash: stateHash, EventsHash: store.EventsHash(events)}
	c := &store.Commit{Step: &row, Changes: changes, PromptVerbs: verbs, Events: r.events}
	c.AuditMode = e.opts.AuditMode
	if c.AuditMode == store.AuditOff {
		for i := range r.audit {
			a := &r.audit[i]
			a.Omitted, a.Mutations = len(a.Mutations) > 0, nil
		}
	}
	c.Audit = append(r.audit, store.AuditRow{Step: r.next, Kind: store.AuditEngine,
		Detail: string(mustJSON(store.EngineDetail{Engine: eng, PromptVerbs: verbs}))})

	awaitedBefore := e.promptVerbs
	r.ov.Commit()
	e.started, e.row, e.promptVerbs = true, row, verbs
	e.setPending(pending)
	e.dirty, e.versions = append(e.dirty, r.logRows...), append(e.versions, r.versions...)
	for _, s := range r.settled {
		s.res.Time = r.time
		if s.res.Status == store.StatusCommitted || s.res.Status == store.StatusFizzled {
			e.lastActionStep[s.in.row.ActorID] = r.next
		}
		e.settle(s.in, s.res)
	}
	if !r.keepControls {
		for _, in := range e.controls {
			in.row.Status, in.row.ResolvedStep = store.StatusCommitted, r.next
			in.row.Result = mustJSON(Result{Status: store.StatusCommitted, Step: r.next, Time: r.time})
			e.markDirty(in)
		}
		e.controls = nil
	}
	e.decision = nil
	if len(e.controls) == 0 {
		e.decision = &gate
	}
	if n := e.opts.CheckpointEvery; n > 0 && r.next%n == 0 {
		blob, err := store.EncodeSnapshot(e.graph, verbs)
		if err != nil {
			e.broken, e.err = true, &HaltError{Step: r.next, Reason: "checkpoint failed", Err: err}
			return e.err
		}
		c.Checkpoint = &store.Checkpoint{Step: r.next, Time: r.time, StateHash: row.StateHash, Blob: blob}
	}
	e.takeLogRows(c)
	e.buffer = append(e.buffer, c)

	wakes := r.wakes(&gate, awaitedBefore, verbs)
	var actors []abi.ActorRecord
	if len(e.roster) > 0 {
		for _, ch := range changes {
			if a, ok := ch.Rec.(*abi.ActorRecord); ok {
				actors = append(actors, *a)
			}
		}
	}
	observed := len(wakes) > 0 || len(e.settled) > 0 || len(actors) > 0
	if e.opts.FlushEvery <= 1 || observed || uint64(len(e.buffer)) >= uint64(e.opts.FlushEvery) {
		if err := e.flush(); err != nil {
			return err
		}
	}

	e.phase(6)
	for s, wake := range wakes {
		select {
		case <-s.ch: // replace a wake nobody has read yet
		default:
		}
		s.ch <- wake
	}
	if len(actors) > 0 {
		for f := range e.roster {
			(*f)(r.next, actors, e.subscribeAll)
		}
	}
	return nil
}

// wakes picks the subscribers this committed step concerns; see Subscribe.
func (r *run) wakes(gate *abi.GateDecision, before, after map[string][]string) map[*subscription]Wake {
	e := r.e
	if len(e.subs) == 0 {
		return nil
	}
	out := map[*subscription]Wake{}
	ov := store.NewOverlay(e.graph)
	for s := range e.subs {
		old, was := before[s.actor]
		now, awaited := after[s.actor]
		concerned := was != awaited || !slices.Equal(old, now) ||
			slices.ContainsFunc(r.settled, func(x settlement) bool { return x.in.row.ActorID == s.actor })
		if !concerned && s.events {
			if a, ok := ov.GetActor(s.actor); ok {
				scopes := scopesOf(a)
				concerned = slices.ContainsFunc(r.events, func(ev store.EventRow) bool {
					return slices.ContainsFunc(ev.Event.Visibility, func(v string) bool { return slices.Contains(scopes, v) })
				})
			}
		}
		if concerned {
			out[s] = Wake{Step: e.row.Step, Time: e.row.Time, Awaited: awaited && gate.Status == abi.GateWait}
		}
	}
	return out
}
