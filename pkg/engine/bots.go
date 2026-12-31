package engine

import (
	"fmt"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// reservedPrefix starts the request IDs the engine makes up itself. No client
// may use it, so a client cannot occupy the ID of a future bot or default action.
const reservedPrefix = "engine:"

// ModelDefault is the model_id logged for actions of Runtime.DefaultAction.
const ModelDefault = "engine:default_action"

// RunBot asks a cartridge bot to act for an actor and admits its choice as a
// bot_action input. The bot sees only the actor's own lens view and a seed. Like
// Submit it runs no step; unlike Submit it leaves the input to be written with
// the next commit, because no one outside the engine has seen it.
//
// A bot decides once per step: asking again returns the first result.
func (e *Engine) RunBot(actorID, bot string) (Result, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runBot(actorID, bot)
}

// RunBotIfAbsent is RunBot if the actor is still in Absent, for drivers that
// share the engine with others: a step or an action may have come between their
// two calls. called is false if nothing was asked of the bot.
func (e *Engine) RunBotIfAbsent(actorID, bot string) (res Result, called bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return res, false, e.err
	}
	// Asked for every bot of a round, so it looks for this one actor only.
	gate, err := e.gate()
	if err != nil || gate.Status != abi.GateWait ||
		!slices.ContainsFunc(gate.AwaitedActors, func(a abi.AwaitedActor) bool { return a.ActorID == actorID }) ||
		slices.ContainsFunc(e.pending, func(p *input) bool { return p.row.ActorID == actorID }) {
		return res, false, err
	}
	res, err = e.runBot(actorID, bot)
	return res, true, err
}

func (e *Engine) runBot(actorID, bot string) (Result, error) {
	if e.err != nil {
		return Result{}, e.err
	}
	k := reqKey{actorID, fmt.Sprintf("%sbot@%d", reservedPrefix, e.row.Step)}
	if res, seen, err := e.lookup(k); seen || err != nil {
		return res, err
	}
	actor, ok := e.committedWorld().ov.GetActor(actorID)
	if !ok {
		return Result{}, fmt.Errorf("engine: no actor %q", actorID)
	}
	view, err := e.serve(actorID)
	if err != nil {
		return Result{}, err
	}
	req, err := guard(func() (abi.ActionRequest, error) {
		return e.cart.Runtime.CallBot(bot, abi.BotInput{Step: view.Step, Time: view.Time,
			Seed: subSeed(e.seed, e.row.Step, "bot", actorID), ActorID: actorID, Role: actor.Role, View: view})
	})
	if err != nil {
		return Result{}, fmt.Errorf("engine: bot %q of actor %q: %w", bot, actorID, err)
	}
	req.RequestID, req.ActorID, req.Role = k.request, actorID, actor.Role
	req.BasisStep, req.ModelID = e.row.Step, "bot:"+bot
	if err := checkText(&req); err != nil {
		return Result{}, fmt.Errorf("engine: bot %q of actor %q: %w", bot, actorID, err)
	}
	e.phase(1)
	if err := e.admit(store.KindBotAction, req); err != nil {
		return Result{}, err
	}
	res, _, err := e.lookup(k)
	return res, err
}

// absent lists the awaited actors that have not submitted an action.
func (e *Engine) absent() ([]string, error) {
	gate, err := e.gate()
	if err != nil || gate.Status != abi.GateWait {
		return nil, err
	}
	acted := make(map[string]bool, len(e.pending))
	for _, p := range e.pending {
		acted[p.row.ActorID] = true
	}
	var out []string
	for _, a := range gate.AwaitedActors {
		if !acted[a.ActorID] {
			out = append(out, a.ActorID)
		}
	}
	return sortedSet(out), nil
}

// Absent lists, sorted, the actors the gate is waiting for that have no pending
// action. It is empty when the gate is ready to run or the run has ended.
func (e *Engine) Absent() ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return nil, e.err
	}
	return e.absent()
}

// Actors returns every actor record, sorted by ID.
func (e *Engine) Actors() []abi.ActorRecord {
	e.mu.Lock()
	defer e.mu.Unlock()
	return store.NewOverlay(e.graph).Actors()
}

// Actor returns one actor record.
func (e *Engine) Actor(id string) (abi.ActorRecord, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := store.NewOverlay(e.graph).GetActor(id)
	if !ok {
		return abi.ActorRecord{}, false
	}
	return *a, true
}

// Rules returns the rulebook of the cartridge in effect, or "".
func (e *Engine) Rules() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cart.Rules
}

// Verbs returns the verbs a role may ever use.
func (e *Engine) Verbs(role string) ([]abi.VerbSpec, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return guard(func() ([]abi.VerbSpec, error) { return e.cart.Runtime.ListVerbs(role), nil })
}

// Manifest returns the static declaration of the cartridge in effect.
func (e *Engine) Manifest() abi.CartridgeManifest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.manifest
}

// forceDefaults logs an action chosen by Runtime.DefaultAction for every absent
// awaited actor. The rows follow the force_advance_step control row in the input
// log; a replay derives them again and compares.
func (e *Engine) forceDefaults(absent []string) ([]*input, error) {
	if len(absent) == 0 {
		return nil, nil
	}
	// All of them answer the gate that was waiting, whatever a gate would say once
	// some of them have.
	waiting, err := e.gate()
	if err != nil {
		return nil, err
	}
	defer func() { e.decision = nil }()
	var out []*input
	control := e.arrival
	for _, id := range absent {
		w := e.committedWorld()
		actor, ok := w.ov.GetActor(id)
		if !ok {
			continue
		}
		def, err := guard(func() (*abi.ActionRequest, error) { return e.cart.Runtime.DefaultAction(id, actor.Role, w) })
		req := abi.ActionRequest{RequestID: fmt.Sprintf("%sdefault@%d", reservedPrefix, control), BasisStep: e.row.Step,
			ActorID: id, Role: actor.Role, ModelID: ModelDefault}
		if err == nil && def != nil {
			req.Verb, req.Args = def.Verb, def.Args
			err = checkText(&req)
		}
		if err != nil {
			e.buffer = append(e.buffer, &store.Commit{Audit: []store.AuditRow{{Step: e.nextStep(), Kind: "script_error",
				ActorID: id, Detail: "default action: " + err.Error()}}})
			continue
		}
		if def == nil {
			continue
		}
		before := len(e.dirty)
		e.decision = &waiting
		if err := e.admit(store.KindAction, req); err != nil {
			return out, err
		}
		// Under replace_pending nothing can be replaced here: the actor was absent.
		out = append(out, e.dirty[before:]...)
	}
	return out, nil
}
