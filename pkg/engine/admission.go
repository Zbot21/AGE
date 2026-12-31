package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// ErrMalformed marks a request that cannot be logged faithfully: it has no
// request_id or one reserved for the engine, or holds text that is not UTF-8. It
// is refused without a trace.
var ErrMalformed = errors.New("engine: malformed request")

// verbUpgrade is the logged control row that marks a cartridge change.
const verbUpgrade = "cartridge_upgrade"

// Submit admits actions and makes them durable, without running a step. The
// result of each is pending or rejected, or the original result of a retry. A
// request without a role gets the one its actor has now.
func (e *Engine) Submit(reqs ...abi.ActionRequest) ([]Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.admitAll(reqs); err != nil {
		return nil, err
	}
	if err := e.flush(); err != nil {
		return nil, err
	}
	return e.results(reqs)
}

// SubmitAndRun admits actions, then commits steps until all of them are settled
// or the gate stops, for at most maxStepsPerSubmit steps. Inputs settled at once are written only by their step's
// transaction; inputs left waiting are made durable before returning.
func (e *Engine) SubmitAndRun(reqs ...abi.ActionRequest) ([]Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.admitAll(reqs); err != nil {
		return nil, err
	}
	for range maxStepsPerSubmit {
		open := slices.ContainsFunc(reqs, func(r abi.ActionRequest) bool { return e.byKey[reqKey{r.ActorID, r.RequestID}] != nil })
		if !open {
			break
		}
		rep, err := e.step()
		if err != nil {
			return nil, err
		}
		if !rep.Committed {
			break
		}
	}
	if err := e.flush(); err != nil {
		return nil, err
	}
	return e.results(reqs)
}

func (e *Engine) admitAll(reqs []abi.ActionRequest) error {
	if e.err != nil {
		return e.err
	}
	e.phase(1)
	for i := range reqs {
		if a, ok := store.NewOverlay(e.graph).GetActor(reqs[i].ActorID); ok && reqs[i].Role == "" {
			reqs[i].Role = a.Role
		}
		if err := checkRequest(&reqs[i]); err != nil {
			return err
		}
	}
	for i := range reqs {
		if err := e.admit(store.KindAction, reqs[i]); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) results(reqs []abi.ActionRequest) ([]Result, error) {
	out := make([]Result, len(reqs))
	for i, r := range reqs {
		res, _, err := e.lookup(reqKey{r.ActorID, r.RequestID})
		if err != nil {
			return nil, err
		}
		out[i] = res
	}
	return out, nil
}

// Control logs a clock tick, force_advance_step, or transport connection event
// and queues it for the gate. force_advance_step also logs the cartridge's
// default action for every awaited actor that has not acted; the next Step runs
// them.
func (e *Engine) Control(c abi.ControlInput) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.control(c, "")
}

func (e *Engine) control(c abi.ControlInput, model string) (Result, error) {
	if e.err != nil {
		return Result{}, e.err
	}
	for _, s := range []string{c.ControlID, c.Kind, c.ActorID, model} {
		if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
			return Result{}, ErrMalformed
		}
	}
	if err := abi.ValidateMap(c.Payload); err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	e.phase(1)
	res, _, err := e.admitControl(c, model)
	if err != nil {
		return res, err
	}
	return res, e.flush()
}

// ErrEnded is returned by ControlAndRun when the gate has ended the run.
var ErrEnded = errors.New("engine: the run has ended")

// ControlAndRun is Control for a client: at most one step follows, which consumes
// the control if the gate can run now. The result is then committed, else
// pending. A repeated ControlID does nothing and gets the result as it is now.
// model goes to the log's observer column.
func (e *Engine) ControlAndRun(c abi.ControlInput, model string) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return Result{}, e.err
	}
	if c.ControlID != "" {
		if err := e.flush(); err != nil {
			return Result{}, err
		}
		row, ok, err := e.backend.FindControl(c.ActorID, c.ControlID)
		if err != nil {
			return Result{}, err
		}
		if ok {
			res := Result{Status: row.Status}
			if len(row.Result) > 0 {
				err = json.Unmarshal(row.Result, &res)
			}
			return res, err
		}
	}
	if gate, err := e.gate(); err != nil {
		return Result{}, err
	} else if gate.Status == abi.GateEnded {
		return Result{}, ErrEnded
	}
	res, err := e.control(c, model)
	if err != nil || res.Status != store.StatusPending {
		return res, err
	}
	rep, err := e.step()
	if err == nil && rep.Committed {
		res = Result{Status: store.StatusCommitted, Step: rep.Row.Step, Time: rep.Row.Time}
		err = e.flush()
	}
	return res, err
}

// Connect logs that an actor's driver is present. model is the actor's
// configured model_id; it goes to the log's observer column, never to the gate.
func (e *Engine) Connect(actorID, driver, model string) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.control(abi.ControlInput{Kind: "connect", ActorID: actorID, Payload: map[string]abi.Value{"driver": abi.Str(driver)}}, model)
}

// Lookup returns the current result of an action by its idempotency key.
func (e *Engine) Lookup(actorID, requestID string) (Result, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lookup(reqKey{actorID, requestID})
}

func checkRequest(r *abi.ActionRequest) error {
	if r.RequestID == "" {
		return fmt.Errorf("%w: request_id is required", ErrMalformed)
	}
	if strings.ContainsRune(r.RequestID, 0) { // see RequestRef
		return fmt.Errorf("%w: request_id contains NUL", ErrMalformed)
	}
	if strings.HasPrefix(r.RequestID, reservedPrefix) {
		return fmt.Errorf("%w: request_id may not start with %q", ErrMalformed, reservedPrefix)
	}
	return checkText(r)
}

func checkText(r *abi.ActionRequest) error {
	for _, s := range []string{r.RequestID, r.ActorID, r.Role, r.Verb, r.Rationale, r.ModelID} {
		if !utf8.ValidString(s) {
			return fmt.Errorf("%w: text is not UTF-8", ErrMalformed)
		}
	}
	if err := abi.ValidateMap(r.Args); err != nil {
		return fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	return nil
}

// log assigns the next arrival_seq and queues the row for writing.
func (e *Engine) log(row store.InputRow, step uint64) *input {
	e.arrival++
	row.ArrivalSeq, row.Step, row.Args = e.arrival, step, abi.CloneMap(row.Args)
	if row.Status != store.StatusPending {
		row.ResolvedStep = step
	}
	in := &input{row: row}
	e.markDirty(in)
	return in
}

func (e *Engine) markDirty(in *input) {
	if !in.dirty {
		in.dirty = true
		e.dirty = append(e.dirty, in)
	}
}

func (e *Engine) remember(k reqKey, r Result) {
	if _, ok := e.cache[k]; !ok {
		e.cacheKeys = append(e.cacheKeys, k)
	}
	e.cache[k] = r
}

// lookup finds the current result of an idempotency key: among pending inputs,
// then in the bounded cache, then in the log.
func (e *Engine) lookup(k reqKey) (Result, bool, error) {
	if e.byKey[k] != nil {
		return Result{Status: store.StatusPending}, true, nil
	}
	if r, ok := e.cache[k]; ok {
		return r, true, nil
	}
	row, ok, err := e.backend.FindRequest(k.actor, k.request)
	if err != nil || !ok {
		return Result{}, false, err
	}
	var r Result
	if err := json.Unmarshal(row.Result, &r); err != nil {
		return Result{}, false, fmt.Errorf("engine: stored result of request %q: %w", k.request, err)
	}
	e.remember(k, r)
	return r, true, nil
}

// admit is Phase 1 for one action. An error means the run halted or the log
// could not be read; rule failures become logged rejections.
func (e *Engine) admit(kind string, req abi.ActionRequest) error {
	k := reqKey{req.ActorID, req.RequestID}
	if _, seen, err := e.lookup(k); seen || err != nil {
		return err // idempotency comes before every other check
	}
	row := store.InputRow{RequestID: req.RequestID, BasisStep: req.BasisStep, ActorID: req.ActorID, Role: req.Role,
		Kind: kind, Verb: req.Verb, Args: req.Args, Status: store.StatusPending,
		Rationale: req.Rationale, ModelID: req.ModelID, ObservedViewHash: e.observedView(req.ActorID, req.BasisStep)}
	req.Rationale, req.ModelID = "", "" // nothing past the log may see them
	replaced, rej, err := e.checkAdmission(&req)
	if err != nil {
		return err
	}
	if rej != nil {
		rej.Status, rej.Step = store.StatusRejected, e.nextStep()
		row.Status, row.Result = store.StatusRejected, mustJSON(rej)
		e.log(row, e.nextStep())
		e.remember(k, *rej)
		return nil
	}
	if replaced != nil {
		e.setPending(slices.DeleteFunc(e.pending, func(p *input) bool { return p == replaced }))
		e.settle(replaced, Result{Status: store.StatusDropped, Code: "replaced", Step: e.nextStep()})
	}
	in := e.log(row, e.nextStep())
	e.addPending(in)
	e.byKey[k] = in
	e.decision = nil
	return nil
}

// settle records the final result of an action the caller took off the queue.
func (e *Engine) settle(in *input, res Result) {
	k := reqKey{in.row.ActorID, in.row.RequestID}
	in.row.Status, in.row.ResolvedStep, in.row.Result = res.Status, res.Step, mustJSON(res)
	e.markDirty(in)
	delete(e.byKey, k)
	e.remember(k, res)
	if len(e.waiters[k]) > 0 {
		e.settled = append(e.settled, k) // delivered by the flush that makes it durable
	}
	e.decision = nil
}

func (e *Engine) checkAdmission(req *abi.ActionRequest) (replaced *input, rej *Result, err error) {
	reject := func(code, format string, args ...any) (*input, *Result, error) {
		return nil, &Result{Code: code, Message: fmt.Sprintf(format, args...)}, nil
	}
	w := e.committedWorld()
	actor, ok := w.ov.GetActor(req.ActorID)
	if !ok || !actor.Active || actor.Role != req.Role {
		return reject("unknown_actor", "actor is not active in this run")
	}
	if replaced = e.pendingBy[req.ActorID]; replaced != nil && !e.manifest.ReplacePending {
		return reject("action_already_pending", "an earlier action is still pending")
	}
	gate, err := e.gate()
	if err != nil {
		return nil, nil, err
	}
	if gate.Status == abi.GateEnded {
		return reject("run_ended", "the run has ended")
	}
	prompt := awaited(&gate, req.ActorID)
	if prompt == nil {
		return reject("not_awaited", "it is not this actor's turn to act")
	}
	allowed := prompt.AllowedVerbs
	if !slices.Contains(allowed, req.Verb) {
		return reject("verb_not_allowed", "verb %q is not allowed now", req.Verb)
	}
	specs, err := guard(func() ([]abi.VerbSpec, error) { return e.cart.Runtime.ListVerbs(req.Role), nil })
	if err != nil {
		return e.scriptReject(req, err)
	}
	s := slices.IndexFunc(specs, func(v abi.VerbSpec) bool { return v.Name == req.Verb })
	if s < 0 {
		return reject("unknown_verb", "verb %q does not exist for this role", req.Verb)
	}
	spec := &specs[s]
	if req.BasisStep > e.row.Step {
		return reject("future_basis", "basis_step %d has not happened yet", req.BasisStep)
	}
	if spec.StalenessPolicy != abi.StalenessRevalidate {
		if at := e.promptStep(req.ActorID, allowed); req.BasisStep < at {
			return reject("stale_basis", "basis_step %d is older than the current prompt at step %d", req.BasisStep, at)
		}
	}
	msg, err := e.checkArgs(spec, req, w)
	if err != nil {
		return e.scriptReject(req, err)
	}
	if msg != "" {
		return reject("bad_args", "%s", msg)
	}
	can, err := guard(func() (bool, error) { return e.cart.Runtime.CanUse(req.ActorID, req.Role, req.Verb, w) })
	if err != nil {
		return e.scriptReject(req, err)
	}
	if !can {
		return reject("cannot_use", "verb %q cannot be used now", req.Verb)
	}
	return replaced, nil, nil
}

// awaited finds an actor in a gate decision, or returns nil. The list is new
// after every admission, so one scan of it costs less than the gate that made it.
func awaited(d *abi.GateDecision, actorID string) *abi.AwaitedActor {
	for i := range d.AwaitedActors {
		if d.AwaitedActors[i].ActorID == actorID {
			return &d.AwaitedActors[i]
		}
	}
	return nil
}

// scriptReject hides a cartridge crash from the caller and audits it.
func (e *Engine) scriptReject(req *abi.ActionRequest, err error) (*input, *Result, error) {
	e.buffer = append(e.buffer, &store.Commit{Audit: []store.AuditRow{{Step: e.nextStep(), Kind: "script_error",
		BatchID: req.RequestID, ActorID: req.ActorID, Detail: "admission: " + err.Error()}}})
	return nil, &Result{Code: "script_error", Message: "the action could not be processed"}, nil
}

// promptStep is the step at which the engine began awaiting the actor with this
// set of verbs. An actor not recorded with these verbs began being awaited now.
func (e *Engine) promptStep(actor string, allowed []string) uint64 {
	if p, ok := e.graph.PromptStep(actor); ok && slices.Equal(e.promptVerbs[actor], sortedSet(allowed)) {
		return p
	}
	return e.row.Step
}

func sortedSet(ss []string) []string {
	out := slices.Clone(ss)
	slices.Sort(out)
	return slices.Compact(out)
}

func (e *Engine) checkArgs(spec *abi.VerbSpec, req *abi.ActionRequest, w *world) (string, error) {
	known := map[string]bool{}
	for i := range spec.Params {
		p := &spec.Params[i]
		known[p.Name] = true
		v, ok := req.Args[p.Name]
		if !ok || v.Kind == abi.ValNull {
			if p.Required {
				return fmt.Sprintf("%s is required", p.Name), nil
			}
			continue
		}
		want := abi.ValString
		switch p.Type {
		case "int":
			want = abi.ValInt64
		case "bool":
			want = abi.ValBool
		case "string", "enum", "dynamic_enum":
		default:
			return "", fmt.Errorf("verb %q param %q has unknown type %q", spec.Name, p.Name, p.Type)
		}
		if v.Kind != want {
			return fmt.Sprintf("%s must be of type %s", p.Name, p.Type), nil
		}
		if (p.Min != nil && want == abi.ValInt64 && v.Int64 < *p.Min) || (p.Max != nil && want == abi.ValInt64 && v.Int64 > *p.Max) {
			return fmt.Sprintf("%s is out of range", p.Name), nil
		}
		choices := p.Enum
		if p.Type == "dynamic_enum" {
			view, err := project(e.cart.Runtime, req.ActorID, req.Role, w)
			if err != nil {
				return "", err
			}
			choices, err = guard(func() ([]string, error) {
				return e.cart.Runtime.ResolveEnum(req.ActorID, req.Role, p.ResolverName, view)
			})
			if err != nil {
				return "", err
			}
		}
		if (p.Type == "enum" || p.Type == "dynamic_enum") && !slices.Contains(choices, v.String) {
			return fmt.Sprintf("%s is not one of the legal choices", p.Name), nil
		}
	}
	unknown := []string{}
	for name := range req.Args {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		return fmt.Sprintf("unknown argument %s", slices.Min(unknown)), nil
	}
	return "", nil
}

// admitControl logs a control input. Connection events take effect at once, so
// the next gate sees them through ConnectedActors. defaults are the actions that
// a force_advance_step logged for absent actors.
func (e *Engine) admitControl(c abi.ControlInput, model string) (res Result, defaults []*input, err error) {
	row := store.InputRow{RequestID: c.ControlID, ActorID: c.ActorID, Kind: store.KindControl, Verb: c.Kind,
		Args: c.Payload, Status: store.StatusPending, ModelID: model}
	bad := ""
	switch c.Kind {
	case "advance", "force_advance_step":
	case "connect", "disconnect":
		row.Kind = store.KindConnection
		if _, ok := e.committedWorld().ov.GetActor(c.ActorID); !ok {
			bad = "unknown_actor"
		}
	default:
		bad = "unknown_control"
	}
	if bad != "" {
		res = Result{Status: store.StatusRejected, Code: bad, Step: e.nextStep()}
		row.Status, row.Result = res.Status, mustJSON(res)
		e.log(row, e.nextStep())
		return res, nil, nil
	}
	var absent []string
	if c.Kind == "force_advance_step" {
		if absent, err = e.absent(); err != nil {
			return res, nil, err
		}
	}
	in := e.log(row, e.nextStep())
	defaults, err = e.forceDefaults(absent)
	e.controls = append(e.controls, in) // only now, so that defaults were admitted by the waiting gate
	e.applyConnection(&row)
	e.decision = nil
	return Result{Status: store.StatusPending}, defaults, err
}

func (e *Engine) applyConnection(r *store.InputRow) {
	if r.Kind != store.KindConnection {
		return
	}
	i, on := slices.BinarySearch(e.connected, r.ActorID)
	if r.Verb == "connect" && !on {
		e.connected = slices.Insert(e.connected, i, r.ActorID)
	} else if r.Verb == "disconnect" && on {
		e.connected = slices.Delete(e.connected, i, i+1)
	}
}
