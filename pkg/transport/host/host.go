// Package host is what the network transports share: it drives a run whose
// actors act from outside, and implements the action contract that MCP and HTTP
// both offer. Every answer it gives to an actor comes through that actor's lens.
package host

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// RoleDM is the role that may send controls.
const RoleDM = "dm"

const (
	// DefaultActionTimeout is how long a call blocks unless told otherwise.
	DefaultActionTimeout = 30 * time.Second

	eventsPerAnswer = 100 // chronicle events embedded in an answer
	maxPage         = 1000
)

// Remote is an actor who acts over the network or over stdio.
type Remote struct {
	ActorID string
	Token   string // bearer token; empty for an actor bound to mcp-stdio
	ModelID string // logged as input_log.model_id
}

// Options configures a Host.
type Options struct {
	ActionTimeout    time.Duration     // 0 means DefaultActionTimeout
	RequireRationale bool              // refuse actions without a rationale
	Remotes          []Remote          // who may come in
	Bots             map[string]string // actor to the cartridge bot that plays it; "" if somebody else in this process does
	Log              io.Writer         // diagnostics for the operator; may quote cartridge errors

	// OnToken learns the bearer token made for an actor whom nobody plays: one
	// that the rules spawned, or that was there without a driver. Without OnToken
	// no tokens are made. Run calls it, before it runs another step.
	OnToken func(Credential)

	// OnAssign, when non-nil, is invoked at startup, on resume, and whenever
	// spawn_actor commits for every active actor not yet seated. It runs under
	// the engine/host locks and must only return the SeatAssignment (never call
	// into the engine or host). The host immediately binds the returned token,
	// bot, or canonical ModelID before the actor's first turn.
	OnAssign func(abi.ActorRecord) SeatAssignment

	// OnSeated is called from Run (outside locks) after OnAssign seats an actor.
	OnSeated func(AssignedSeat)

	// OnRetire is called from Run (outside locks) after an actor is retired.
	OnRetire func(actorID string)

	// ShouldStop, when non-nil, is checked before committing each step; returning
	// true pauses Run cleanly (used for stop.max_steps / stop.max_time / stop.max_cost_usd).
	ShouldStop func() bool
}

// Credential lets a client act for an actor over the network. The token is
// secret: it goes to the operator and nowhere else, and is never saved.
type Credential struct {
	ActorID, Role, Token string
}

// Error is a refusal that never reached the input log. Its text is safe to show
// to the caller.
type Error struct {
	HTTPStatus int    `json:"-"`
	Code       string `json:"error"`
	Message    string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func refuse(status int, code, format string, a ...any) *Error {
	return &Error{status, code, fmt.Sprintf(format, a...)}
}

func stopped() *Error {
	return refuse(http.StatusServiceUnavailable, "run_stopped", "the run has stopped")
}

// Host serves one engine to its remote actors.
type Host struct {
	e        *engine.Engine
	opts     Options
	marks    marks
	kick     chan struct{} // something was submitted
	activity chan struct{} // action submitted, step committed, or control executed
	ctx      context.Context
	stop     context.CancelFunc
	logMu    sync.Mutex

	ended   chan struct{} // closed when Run finds that the run has ended
	endOnce sync.Once

	stdio   map[string]Remote // whose client comes back with the actor; fixed by New
	logging sync.Mutex        // held while the engine logs who attaches and leaves

	// The engine changes these while it holds its own lock, so nobody may call it
	// with this one held.
	mu          sync.Mutex
	tokens      map[[sha256.Size]byte]*remote // by hash of the token
	remotes     map[string]*remote            // who may act now
	bots        map[string]string             // actor -> cartridge bot name ("" if driven in-process)
	dynamicBots map[string]string             // dynamically assigned bots via OnAssign
	spawned     []Credential                  // for OnToken
	assigned    []AssignedSeat                // for OnSeated
	retired     []*remote                     // to be logged as disconnected
	retiredBots []retiredBot                  // dynamically assigned bots to disconnect
	retiredIDs  []string                      // for OnRetire
	turnGates   map[string]*turnGateState     // optional single-action turn gate for harness seats
}

type turnGateState struct {
	armed bool
	spent bool
}

type retiredBot struct {
	actorID string
	bot     string
}

// New prepares to serve e. Close releases it.
func New(e *engine.Engine, opts Options) (*Host, error) {
	if opts.ActionTimeout <= 0 {
		opts.ActionTimeout = DefaultActionTimeout
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	ctx, stop := context.WithCancel(context.Background())
	bots := make(map[string]string, len(opts.Bots))
	for k, v := range opts.Bots {
		bots[k] = v
	}
	h := &Host{e: e, opts: opts, tokens: map[[sha256.Size]byte]*remote{}, remotes: map[string]*remote{},
		bots: bots, dynamicBots: map[string]string{}, stdio: map[string]Remote{}, turnGates: map[string]*turnGateState{},
		kick: make(chan struct{}, 1), activity: make(chan struct{}, 1), ctx: ctx, stop: stop, ended: make(chan struct{})}
	for _, r := range opts.Remotes {
		sum := sha256.Sum256([]byte(r.Token))
		a, ok := e.Actor(r.ActorID)
		if !ok {
			stop()
			return nil, fmt.Errorf("the run has no actor %q", r.ActorID)
		}
		if !a.Active {
			stop()
			return nil, fmt.Errorf("actor %q has been retired", r.ActorID)
		}
		if h.remotes[r.ActorID] != nil {
			stop()
			return nil, fmt.Errorf("actor %q is seated twice", r.ActorID)
		}
		if r.Token != "" {
			if other, taken := h.tokens[sum]; taken {
				stop()
				return nil, fmt.Errorf("actors %q and %q have the same token", other.actor, r.ActorID)
			}
		} else {
			h.stdio[r.ActorID] = r
		}
		h.admit(h.newRemote(r))
	}
	for _, r := range h.remotes {
		go r.follow(r.subscribe())
	}
	// From here on the engine may change who is remote.
	context.AfterFunc(ctx, e.WatchActors(h.roster))
	return h, nil
}

// Close ends every call that still blocks.
func (h *Host) Close() { h.stop() }

// Done is closed by Close, and when Run fails.
func (h *Host) Done() <-chan struct{} { return h.ctx.Done() }

// Ended is closed when Run finds that the run has ended.
func (h *Host) Ended() <-chan struct{} { return h.ended }

func (h *Host) logf(format string, a ...any) {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	fmt.Fprintf(h.opts.Log, format+"\n", a...)
}

// ---- running ----

// Kick tells Run that an input arrived. It never blocks.
func (h *Host) Kick() {
	select {
	case h.kick <- struct{}{}:
	default:
	}
}

// Run commits steps as the gate allows and plays the bots, until the run ends,
// fails or ctx is done. Actions of remote actors only queue; this runs them. A
// failure ends every call that still blocks, as nothing will happen any more.
func (h *Host) Run(ctx context.Context) (engine.StepReport, error) {
	rep, err := h.run(ctx)
	if err != nil && ctx.Err() == nil {
		h.stop()
	}
	return rep, err
}

func (h *Host) run(ctx context.Context) (engine.StepReport, error) {
	waited := ""
	for {
		if err := h.tellRoster(); err != nil {
			return engine.StepReport{}, err
		}
		if err := ctx.Err(); err != nil {
			return engine.StepReport{}, err
		}
		if h.opts.ShouldStop != nil && h.opts.ShouldStop() {
			return engine.StepReport{Row: h.e.Last()}, context.Canceled
		}
		rep, err := h.e.Step()
		if err == nil && rep.Status == abi.GateEnded {
			h.endOnce.Do(func() { close(h.ended) })
			return rep, nil
		}
		if err != nil {
			return rep, err
		}
		if rep.Committed {
			h.notifyActivity()
			continue
		}
		acted, vacant, err := h.playBots()
		if err != nil {
			return rep, err
		}
		if acted {
			continue
		}
		if s := strings.Join(vacant, ", "); s != waited {
			if waited = s; s != "" {
				h.logf("the run is waiting for %s, who has no driver", s)
			}
		}
		select {
		case <-h.kick:
		case <-ctx.Done():
		}
	}
}

// playBots lets every absent bot choose. vacant lists absent actors whom this
// host cannot speak for; somebody else may.
func (h *Host) playBots() (acted bool, vacant []string, err error) {
	absent, err := h.e.Absent()
	if err != nil {
		return false, nil, err
	}
	for _, id := range absent {
		h.mu.Lock()
		bot, ok := h.bots[id]
		h.mu.Unlock()
		if !ok {
			if _, err := h.remote(id); err != nil {
				vacant = append(vacant, id)
			}
			continue
		}
		if bot == "" {
			continue
		}
		res, called, err := h.e.RunBotIfAbsent(id, bot)
		if err != nil {
			return false, nil, err
		}
		if called && res.Status == store.StatusRejected {
			return false, nil, fmt.Errorf("bot %q of actor %q chose an illegal action: %s: %s", bot, id, res.Code, res.Message)
		}
		acted = true // or the run went on meanwhile
	}
	return acted, vacant, nil
}

// ---- who is asking ----

// remote returns what the host knows about an actor who acts through it.
func (h *Host) remote(actorID string) (*remote, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.remotes[actorID]; r != nil {
		return r, nil
	}
	return nil, noAccess()
}

type actorKey struct{}

// Authenticate is HTTP middleware that admits only requests with the bearer
// token of an actor, and remembers which actor that is.
func (h *Host) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		h.mu.Lock()
		who := h.tokens[sha256.Sum256([]byte(strings.TrimSpace(token)))]
		h.mu.Unlock()
		if !strings.EqualFold(scheme, "Bearer") || who == nil {
			unauthorized(w)
			return
		}
		if err := h.attach(who); err != nil {
			known := h.hide(err).(*Error)
			WriteJSON(w, known.HTTPStatus, known)
			return
		}
		if now, _ := h.remote(who.actor); now != who { // retired since
			unauthorized(w)
			return
		}
		ctx, cancel := context.WithCancel(context.WithValue(r.Context(), actorKey{}, who))
		defer cancel()
		defer context.AfterFunc(who.ctx, func() { time.AfterFunc(farewell, cancel) })()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	WriteJSON(w, http.StatusUnauthorized, refuse(0, "unauthorized", "a valid bearer token is required"))
}

// ActorOf returns the actor Authenticate found.
func ActorOf(ctx context.Context) string {
	if who, ok := ctx.Value(actorKey{}).(*remote); ok {
		return who.actor
	}
	return ""
}

// Actors lists the remote actors, sorted.
func (h *Host) Actors() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.remotes))
	for id := range h.remotes {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// Role is the role the actor has now: the rules may change it.
func (h *Host) Role(actorID string) string {
	a, _ := h.e.Actor(actorID)
	return a.Role
}

// Verbs returns the verbs a role may ever use.
func (h *Host) Verbs(role string) ([]abi.VerbSpec, error) { return h.e.Verbs(role) }

// Name returns the name and version of the cartridge.
func (h *Host) Name() (name, version string) {
	m := h.e.Manifest()
	return m.Name, m.Version
}

// Affordances returns what the actor could do now, for compiling schemas.
func (h *Host) Affordances(actorID string) ([]abi.Affordance, error) {
	v, err := h.e.Peek(actorID)
	return v.Affordances, h.hide(err)
}

// RequireRationale reports whether actions need a rationale.
func (h *Host) RequireRationale() bool { return h.opts.RequireRationale }

// hide replaces an engine or cartridge error, whose text may quote hidden state,
// by one the actor may see.
func (h *Host) hide(err error) error {
	var known *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &known):
		return known
	case errors.Is(err, engine.ErrMalformed):
		return refuse(http.StatusBadRequest, "malformed_request", "%s", strings.TrimPrefix(err.Error(), engine.ErrMalformed.Error()+": "))
	}
	if h.e.Err() != nil {
		h.Kick() // Run may not know yet
		if !errors.Is(err, engine.ErrClosed) {
			h.logf("%v", err)
		}
		return stopped()
	}
	h.logf("%v", err)
	return refuse(http.StatusInternalServerError, "internal", "the request could not be processed")
}

// ---- answers ----

// Answer is what an actor gets back from an action, a control or a wait: the
// outcome, and its own view of the world right after.
type Answer struct {
	Status    string `json:"status"` // of the action; for a wait: ready, pending or ended
	RequestID string `json:"request_id,omitempty"`
	Code      string `json:"code,omitempty"`
	Message   string `json:"message,omitempty"`
	Step      uint64 `json:"resolved_step,omitempty"` // step that settled the action

	State       abi.StateSnapshot  `json:"state"`
	Affordances []abi.Affordance   `json:"affordances"`
	Chronicle   []store.ActorEvent `json:"chronicle"`                // what the actor saw happen since the step it named
	More        bool               `json:"chronicle_more,omitempty"` // read the rest from the chronicle, after the last seq here
}

// Refused reports that an action was not accepted. One that fizzled was, and is
// a turn taken.
func (a *Answer) Refused() bool {
	return a.Status == store.StatusRejected || a.Status == store.StatusDropped
}

func (h *Host) answer(actorID string, since uint64, a Answer) (*Answer, error) {
	v, evs, more, err := h.e.Observe(actorID, since, eventsPerAnswer)
	if err != nil {
		return nil, h.hide(err)
	}
	a.State, a.Affordances, a.Chronicle, a.More = v, orEmpty(v.Affordances), orEmpty(evs), more
	return &a, nil
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// Action is what a remote actor submits. There is no way to claim an identity,
// a model or an observed view: the host knows them.
type Action struct {
	RequestID string
	BasisStep uint64
	Verb      string
	Args      map[string]abi.Value
	Rationale string
}

// Act submits an action and blocks until it is settled, for at most the action
// timeout. A retry with the same request_id submits nothing: it gets the
// original outcome, or goes on waiting for it.
func (h *Host) Act(ctx context.Context, actorID string, a Action) (*Answer, error) {
	r, err := h.asking(ctx, actorID)
	if err != nil {
		return nil, err
	}
	if a.RequestID == "" {
		return nil, refuse(http.StatusBadRequest, "malformed_request", "request_id is required")
	}
	_, known, err := h.e.Lookup(actorID, a.RequestID)
	if err != nil {
		return nil, h.hide(err)
	}
	if !known {
		if h.ctx.Err() != nil {
			return nil, stopped()
		}
		h.mu.Lock()
		gate := h.turnGates[actorID]
		alreadySpent := gate != nil && gate.armed && gate.spent
		h.mu.Unlock()
		if alreadySpent {
			return nil, refuse(http.StatusConflict, "turn_already_taken", "you already submitted an action for this turn; finish and exit")
		}
		verbs, err := h.e.Verbs(h.Role(actorID))
		if err != nil {
			return nil, h.hide(err)
		}
		if !slices.ContainsFunc(verbs, func(v abi.VerbSpec) bool { return v.Name == a.Verb }) {
			return nil, refuse(http.StatusForbidden, "forbidden_verb", "your role has no verb %q", a.Verb)
		}
		if h.opts.RequireRationale && strings.TrimSpace(a.Rationale) == "" {
			return nil, refuse(http.StatusBadRequest, "rationale_required", "this run requires a rationale with every action; send it again with one")
		}
	}
	// The engine fills in the role: it may have changed since.
	results, err := h.e.Submit(abi.ActionRequest{RequestID: a.RequestID, BasisStep: a.BasisStep, ActorID: actorID,
		Verb: a.Verb, Args: a.Args, Rationale: a.Rationale, ModelID: r.model})
	if err != nil {
		return nil, h.hide(err)
	}
	res := results[0]
	if res.Status == store.StatusPending || res.Status == store.StatusCommitted || res.Status == store.StatusFizzled {
		h.mu.Lock()
		if gate := h.turnGates[actorID]; gate != nil && gate.armed {
			gate.spent = true
		}
		h.mu.Unlock()
	}
	if res.Status == store.StatusPending {
		h.Kick()
		h.notifyActivity()
		ctx, cancel := h.deadline(ctx, r)
		defer cancel()
		if res, err = h.e.Await(ctx, actorID, a.RequestID); err != nil {
			return nil, h.hide(err)
		}
		if res.Status == store.StatusPending && r.gone() {
			return nil, noAccess()
		}
	}
	out := Answer{Status: res.Status, RequestID: a.RequestID, Code: res.Code, Message: res.Message, Step: res.Step}
	if res.Status == store.StatusPending {
		out.Message = "waiting for others; call wait_for_turn, or repeat this call with the same request_id"
	}
	return h.answer(actorID, a.BasisStep, out)
}

// deadline bounds ctx by the action timeout, the life of the host and the
// actor's access.
func (h *Host) deadline(ctx context.Context, r *remote) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, h.opts.ActionTimeout)
	unhook := context.AfterFunc(r.ctx, cancel)
	return ctx, func() { unhook(); cancel() }
}

// Statuses of Wait.
const (
	StatusReady = "ready"
	StatusEnded = "ended"
)

// Wait blocks until a step after since concerns the actor, by the engine's
// scoped wake rules, or the action timeout passes. Steps that do not concern the
// actor stay unmentioned. Without since it returns at once. A run that stopped
// before its end refuses, so that nobody keeps asking.
func (h *Host) Wait(ctx context.Context, actorID string, since *uint64) (*Answer, error) {
	r, err := h.asking(ctx, actorID)
	if err != nil {
		return nil, err
	}
	status := StatusReady
	from := h.e.Last().Step
	if since != nil {
		from = *since
		ctx, cancel := h.deadline(ctx, r)
		defer cancel()
		v, err := h.e.Peek(actorID)
		if err != nil {
			return nil, h.hide(err)
		}
		for status = ""; v.Status != abi.GateEnded; {
			woken, change := r.news(from)
			if woken {
				status = StatusReady
			}
			if status != "" {
				break
			}
			select {
			case <-change:
			case <-h.ended: // the last step may not concern everybody
				status = StatusEnded
			case <-ctx.Done():
				status = store.StatusPending
			}
		}
	}
	if h.ctx.Err() != nil || h.e.Err() != nil {
		if v, err := h.e.Peek(actorID); err != nil || v.Status != abi.GateEnded {
			return nil, stopped()
		}
	}
	if status != StatusReady && r.gone() {
		return nil, noAccess()
	}
	a, err := h.answer(actorID, from, Answer{Status: status})
	if err != nil {
		return nil, err
	}
	switch {
	case a.State.Status == abi.GateEnded:
		a.Status = StatusEnded
	case status == store.StatusPending:
		a.Message = "nothing that concerns you has happened yet; call wait_for_turn again"
	}
	return a, nil
}

// Control submits a privileged control input for a DM and runs the step it
// triggers. A repeated control_id gets the original outcome.
func (h *Host) Control(ctx context.Context, actorID string, c abi.ControlInput) (*Answer, error) {
	r, err := h.asking(ctx, actorID)
	if err != nil {
		return nil, err
	}
	if h.Role(actorID) != RoleDM {
		return nil, refuse(http.StatusForbidden, "forbidden", "only a dm may send controls")
	}
	if c.Kind != "force_advance_step" && c.Kind != "advance" {
		return nil, refuse(http.StatusBadRequest, "unknown_control", "kind must be force_advance_step or advance")
	}
	if h.ctx.Err() != nil {
		return nil, stopped()
	}
	c.ActorID = actorID
	since := h.e.Last().Step
	res, err := h.e.ControlAndRun(c, r.model)
	if errors.Is(err, engine.ErrEnded) {
		return nil, refuse(http.StatusConflict, "run_ended", "the run has ended")
	}
	if err != nil {
		return nil, h.hide(err)
	}
	h.Kick()
	h.notifyActivity()
	return h.answer(actorID, since, Answer{Status: res.Status, RequestID: c.ControlID, Code: res.Code, Message: res.Message, Step: res.Step})
}

// State returns the actor's view. Its canonical JSON is what json.Marshal makes
// of it, and what observed_view_hash and actor_views refer to.
func (h *Host) State(ctx context.Context, actorID string) (abi.StateSnapshot, error) {
	if _, err := h.asking(ctx, actorID); err != nil {
		return abi.StateSnapshot{}, err
	}
	v, err := h.e.View(actorID)
	return v, h.hide(err)
}

// Rules returns the cartridge's rulebook.
func (h *Host) Rules() (string, error) {
	if s := h.e.Rules(); s != "" {
		return s, nil
	}
	return "", refuse(http.StatusNotFound, "not_found", "this cartridge has no rulebook")
}

// Subscribe delivers the wakes of an actor; see engine.Engine.Subscribe.
func (h *Host) Subscribe(actorID string) (<-chan engine.Wake, func()) {
	return h.e.Subscribe(actorID, true)
}
