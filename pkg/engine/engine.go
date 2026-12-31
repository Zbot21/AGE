// Package engine runs cartridges: it admits inputs, drives the 6-phase step
// pipeline, sequential or simultaneous, over an in-memory world, and records, resumes,
// verifies and forks runs.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/conflict"
	"github.com/Zbot21/AGE/pkg/store"
)

// EngineVersion pins the rules of this package. Bump it whenever a change could
// alter a state hash, an events hash or an input result.
const EngineVersion = "0.3.2-m5.1"

const (
	defaultRequestCache = 4096
	maxSameStepTriggers = 1000
	maxStepsPerSubmit   = 1000 // a free-running gate must not hold the engine lock forever
)

// Cartridge is a loaded rule set plus the bytes it was loaded from.
type Cartridge struct {
	Runtime         abi.Runtime
	Bundle          []byte // self-contained snapshot stored in the save file
	StarlarkVersion string // empty for runtimes that are not Starlark
	Rules           string // rulebook for the actors, in Markdown; may be empty
}

// Hash identifies the bundle.
func (c Cartridge) Hash() string {
	sum := sha256.Sum256(c.Bundle)
	return hex.EncodeToString(sum[:])
}

// Loader turns a stored bundle back into a runnable cartridge.
type Loader func(bundle []byte) (Cartridge, error)

// Options tunes a run. The zero value persists every step as it commits.
type Options struct {
	// CheckpointEvery stores a full snapshot every N steps; 0 disables them.
	CheckpointEvery uint64
	// FlushEvery groups up to N steps in one transaction. Anything about to be
	// shown to an actor is flushed first, so no observed step can be lost.
	FlushEvery int
	// RequestCache is how many settled request_id results stay in RAM.
	RequestCache int
	// AuditMode says how the audit log keeps mutations; empty means compressed.
	AuditMode store.AuditMode
	// RecordViews stores every view served to an actor in actor_views, and what
	// RecordRead is told in actor_resource_reads.
	RecordViews bool
	// JSONL receives one line per durable step.
	JSONL io.Writer
	// OnPhase is called as the engine enters each phase (1-6).
	OnPhase func(phase int)
}

// HaltError reports why a run stopped. The last committed step is intact. Its
// text quotes cartridge errors verbatim: it is for the operator and must never
// be forwarded to an actor.
type HaltError struct {
	Step   uint64 // the step that could not be committed
	Reason string
	Err    error
}

func (e *HaltError) Error() string {
	s := fmt.Sprintf("engine: run halted at step %d: %s", e.Step, e.Reason)
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *HaltError) Unwrap() error { return e.Err }

// ErrClosed is returned after Close.
var ErrClosed = errors.New("engine: closed")

// Result is the lens-safe outcome of an input, as first returned and as
// returned again to every retry of the same request_id.
type Result struct {
	Status  string `json:"status"` // pending | committed | rejected | fizzled | dropped
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Step    uint64 `json:"step,omitempty"` // step that settled the input
	Time    uint64 `json:"time,omitempty"`
}

// StepReport describes one call to Step.
type StepReport struct {
	Status    abi.GateStatus // what the gate decided
	Committed bool           // whether a step was committed
	Row       store.StepRow  // latest committed step
	EndReason string
}

// Wake tells a subscriber that a step concerned its actor.
type Wake struct {
	Step, Time uint64
	Awaited    bool // the gate is now waiting for this actor
}

// servedView is the hash of the last view served to an actor at one step.
type servedView struct {
	step uint64
	hash []byte
	used bool // an action based on it is in the log
}

const servedViewsKept = 64 // per actor

type reqKey struct{ actor, request string }

// input is a logged input that is not settled yet, or not yet written.
type input struct {
	row   store.InputRow
	dirty bool // queued in Engine.dirty
}

// request is the action as rules see it: without the observer metadata.
func (in *input) request() abi.ActionRequest {
	r := &in.row
	return abi.ActionRequest{RequestID: r.RequestID, BasisStep: r.BasisStep, ActorID: r.ActorID, Role: r.Role, Verb: r.Verb, Args: r.Args}
}

// Engine is a single-writer run. All methods are safe for concurrent use.
type Engine struct {
	mu      sync.Mutex
	opts    Options
	backend store.Backend
	seed    uint64

	cart     Cartridge
	manifest abi.CartridgeManifest
	hooks    map[string]bool
	kinds    map[string]bool

	graph       *store.WorldGraph
	hasher      *store.WorldHasher // nil only in ReplayStepFromInputs
	started     bool               // step 0 has been committed
	row         store.StepRow      // latest committed step
	promptVerbs map[string][]string

	arrival   uint64
	pending   []*input            // actions, arrival order; see setPending
	pendingBy map[string]*input   // the same by actor, who has one at most
	requests  []abi.ActionRequest // the same as the gate sees them
	byKey     map[reqKey]*input
	controls  []*input // arrival order; consumed by the next step
	connected []string // sorted

	decision *abi.GateDecision // CheckGate for the current state, nil if stale

	dirty    []*input // rows to write with the next commit or flush
	versions []store.CartridgeVersion
	buffer   []*store.Commit

	cache     map[reqKey]Result
	cacheKeys []reqKey // insertion order

	served map[string][]servedView // recent views per actor, oldest first
	views  []store.ViewRow         // to write with the next commit or flush, one per step and actor
	reads  []store.ReadRow         // likewise

	waiters        map[reqKey][]chan Result
	settled        []reqKey // awaited requests settled but not yet durable
	subs           map[*subscription]struct{}
	roster         map[*RosterFunc]struct{} // see WatchActors
	lastActionStep map[string]uint64        // observer-only RAM tracking of last settled action step per actor

	err    error // non-nil once halted or closed
	broken bool  // persistence failed: RAM may be ahead of the save file
}

type subscription struct {
	actor  string
	events bool
	ch     chan Wake
}

func newEngine(b store.Backend, opts Options) (*Engine, error) {
	meta, err := b.Meta()
	if err != nil {
		return nil, err
	}
	if !opts.AuditMode.Valid() {
		return nil, fmt.Errorf("engine: unknown audit mode %q", opts.AuditMode)
	}
	if opts.RequestCache <= 0 {
		opts.RequestCache = defaultRequestCache
	}
	return &Engine{
		opts: opts, backend: b, seed: meta.WorldSeed,
		graph: store.NewWorldGraph(), hasher: store.NewWorldHasher(), promptVerbs: map[string][]string{},
		byKey: map[reqKey]*input{}, pendingBy: map[string]*input{}, cache: map[reqKey]Result{},
		served: map[string][]servedView{}, waiters: map[reqKey][]chan Result{}, subs: map[*subscription]struct{}{},
		roster: map[*RosterFunc]struct{}{}, lastActionStep: map[string]uint64{},
	}, nil
}

// New starts a run in an empty backend. It seeds the initial actors, runs the
// cartridge's init hook, and commits the result as step 0.
func New(b store.Backend, cart Cartridge, actors []abi.ActorRecord, opts Options) (*Engine, error) {
	if _, err := b.LastStep(); !errors.Is(err, store.ErrNoSteps) {
		if err == nil {
			err = errors.New("engine: save file already contains a run; use Resume")
		}
		return nil, err
	}
	e, err := newEngine(b, opts)
	if err != nil {
		return nil, err
	}
	if err := e.genesis(cart, actors); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *Engine) genesis(cart Cartridge, actors []abi.ActorRecord) error {
	if err := e.setCartridge(cart); err != nil {
		return err
	}
	e.versions = append(e.versions, e.versionRow(0))
	muts := make([]abi.Mutation, len(actors))
	for i, a := range actors {
		muts[i] = abi.Mutation{Op: "spawn_actor", Actor: &a}
		in := e.log(store.InputRow{ActorID: a.ActorID, Role: a.Role, Kind: store.KindControl, Verb: "spawn_actor",
			Args: map[string]abi.Value{"entity_id": abi.Str(a.EntityID)}, Status: store.StatusCommitted}, 0)
		in.row.Result = mustJSON(Result{Status: store.StatusCommitted})
	}
	r := e.newRun("init", 0)
	if err := r.applyBatch(batch{id: "genesis:actors", muts: muts}); err != nil {
		return e.halt("initial actors are invalid", err)
	}
	if hook := e.manifest.InitHook; hook != "" {
		if err := r.callHook(hook, "init", hook, nil); err != nil {
			return err
		}
	}
	return r.finish()
}

func (e *Engine) setCartridge(c Cartridge) error {
	if c.Runtime == nil {
		return errors.New("engine: cartridge has no runtime")
	}
	m, err := guard(func() (abi.CartridgeManifest, error) { return c.Runtime.Manifest(), nil })
	if err != nil {
		return fmt.Errorf("engine: cartridge manifest: %w", err)
	}
	if m.ExecMode == "" {
		m.ExecMode = abi.ExecSequential
	}
	if m.ExecMode != abi.ExecSequential && m.ExecMode != abi.ExecSimultaneous {
		return fmt.Errorf("engine: cartridge manifest: unknown exec_mode %q", m.ExecMode)
	}
	if err := conflict.CheckPolicy(m.ConflictPolicy); err != nil {
		return fmt.Errorf("engine: cartridge manifest: %w", err)
	}
	e.cart, e.manifest, e.decision = c, m, nil
	e.hooks, e.kinds = map[string]bool{}, map[string]bool{}
	for _, h := range m.Hooks {
		e.hooks[h] = true
	}
	for _, h := range m.OnStepEnd {
		e.hooks[h.Name] = true
	}
	for _, k := range m.EntityKinds {
		e.kinds[k] = true
	}
	return nil
}

// setPending replaces the queue of pending actions.
func (e *Engine) setPending(pending []*input) {
	e.pending, e.pendingBy, e.requests = nil, make(map[string]*input, len(pending)), nil
	for _, in := range pending {
		e.addPending(in)
	}
}

func (e *Engine) addPending(in *input) {
	e.pending = append(e.pending, in)
	e.pendingBy[in.row.ActorID] = in
	e.requests = append(e.requests, in.request())
}

func (e *Engine) versionRow(from uint64) store.CartridgeVersion {
	return store.CartridgeVersion{FromStep: from, CartridgeHash: e.cart.Hash(), EngineVersion: EngineVersion,
		StarlarkVersion: e.cart.StarlarkVersion, Bundle: e.cart.Bundle}
}

// guard converts a panic in cartridge code into an error.
func guard[T any](f func() (T, error)) (out T, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return f()
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only called with plain structs of strings and integers
	}
	return b
}

func (e *Engine) phase(n int) {
	if e.opts.OnPhase != nil {
		e.opts.OnPhase(n)
	}
}

// halt stops the run, recording the diagnostic in the audit log.
func (e *Engine) halt(reason string, err error) error {
	h := &HaltError{Step: e.nextStep(), Reason: reason, Err: err}
	e.err = h
	e.buffer = append(e.buffer, &store.Commit{Audit: []store.AuditRow{{Step: h.Step, Kind: "fatal", Detail: h.Error()}}})
	if e.started { // before step 0 there is no run to annotate
		if ferr := e.flush(); ferr != nil {
			return errors.Join(h, ferr)
		}
	}
	e.releaseWaiters()
	return h
}

func (e *Engine) releaseWaiters() {
	for k, chans := range e.waiters {
		for _, c := range chans {
			close(c)
		}
		delete(e.waiters, k)
	}
}

// Err returns the reason the run stopped, or nil while it can continue.
func (e *Engine) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

// Last returns the latest committed step.
func (e *Engine) Last() store.StepRow {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.row
}

// nextStep is the number the next commit will get.
func (e *Engine) nextStep() uint64 {
	if !e.started {
		return 0
	}
	return e.row.Step + 1
}

// flush writes buffered steps and log rows in one transaction, if there are any.
func (e *Engine) flush() error {
	if e.broken {
		return e.err
	}
	if len(e.dirty) > 0 || len(e.versions) > 0 || len(e.views) > 0 || len(e.reads) > 0 {
		c := &store.Commit{}
		e.takeLogRows(c)
		e.buffer = append(e.buffer, c)
	}
	if len(e.buffer) == 0 {
		e.trimCache()
		return nil
	}
	commits := e.buffer
	e.buffer = nil
	err := e.backend.Write(commits...)
	if err == nil {
		err = e.writeJSONL(commits)
	}
	if err != nil {
		e.broken = true
		e.err = &HaltError{Step: e.row.Step, Reason: "persistence failed", Err: err}
		e.releaseWaiters()
		return e.err
	}
	for _, k := range e.settled {
		for _, ch := range e.waiters[k] {
			ch <- e.cache[k]
		}
		delete(e.waiters, k)
	}
	e.settled = e.settled[:0]
	e.trimCache()
	return nil
}

// trimCache bounds the request cache. It runs only when every cached result is
// also in the log.
func (e *Engine) trimCache() {
	n := len(e.cacheKeys) - e.opts.RequestCache
	if n <= 0 {
		return
	}
	for _, k := range e.cacheKeys[:n] {
		delete(e.cache, k)
	}
	e.cacheKeys = append(e.cacheKeys[:0], e.cacheKeys[n:]...)
}

func (e *Engine) takeLogRows(c *store.Commit) {
	for _, in := range e.dirty {
		in.dirty = false
		c.Inputs = append(c.Inputs, in.row)
	}
	e.dirty = e.dirty[:0]
	c.Versions, e.versions = e.versions, nil
	c.Views, e.views = e.views, nil
	c.Reads, e.reads = e.reads, nil
}

func (e *Engine) writeJSONL(commits []*store.Commit) error {
	if e.opts.JSONL == nil {
		return nil
	}
	for _, c := range commits {
		if c.Step == nil {
			continue
		}
		evs := make([]abi.Event, len(c.Events))
		for i := range c.Events {
			evs[i] = c.Events[i].Event
		}
		line, err := json.Marshal(struct {
			Step       uint64      `json:"step"`
			Time       uint64      `json:"time"`
			StepKind   string      `json:"step_kind"`
			StateHash  string      `json:"state_hash"`
			EventsHash string      `json:"events_hash"`
			Events     []abi.Event `json:"events"`
		}{c.Step.Step, c.Step.Time, c.Step.StepKind, c.Step.StateHash.String(), c.Step.EventsHash.String(), evs})
		if err != nil {
			return err
		}
		if _, err := e.opts.JSONL.Write(append(line, '\n')); err != nil {
			return fmt.Errorf("jsonl: %w", err)
		}
	}
	return nil
}

// Flush makes everything committed or admitted so far durable.
func (e *Engine) Flush() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.flush()
}

// Close flushes and releases callers blocked in Await. It does not close the backend.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if errors.Is(e.err, ErrClosed) {
		return nil
	}
	err := e.flush()
	if e.err == nil {
		e.err = ErrClosed
	}
	e.releaseWaiters()
	return err
}

// Await blocks until a request is settled and returns its result. If ctx ends
// first it returns the pending result and no error.
func (e *Engine) Await(ctx context.Context, actorID, requestID string) (Result, error) {
	k := reqKey{actorID, requestID}
	e.mu.Lock()
	res, ok, err := e.lookup(k)
	if err == nil && ok && res.Status != store.StatusPending {
		err = e.flush()
	} else if err == nil && ok {
		err = e.err
	}
	if err != nil || !ok || res.Status != store.StatusPending {
		e.mu.Unlock()
		if err == nil && !ok {
			err = fmt.Errorf("engine: no request %q from actor %q", requestID, actorID)
		}
		return res, err
	}
	ch := make(chan Result, 1)
	e.waiters[k] = append(e.waiters[k], ch)
	e.mu.Unlock()
	select {
	case r, ok := <-ch:
		if !ok {
			return res, e.Err()
		}
		return r, nil
	case <-ctx.Done():
		e.mu.Lock()
		defer e.mu.Unlock()
		if i := slices.Index(e.waiters[k], ch); i >= 0 {
			if e.waiters[k] = slices.Delete(e.waiters[k], i, i+1); len(e.waiters[k]) == 0 {
				delete(e.waiters, k)
			}
		}
		select {
		case r, ok := <-ch: // settled just before the lock was free
			if ok {
				return r, nil
			}
			return res, e.err
		default:
			return res, nil
		}
	}
}

// Subscribe delivers a Wake when a step settles one of the actor's actions, or
// changes whether the gate awaits the actor or with which verbs. With events
// set, a step that emits an event visible to the actor wakes it too. Any other
// step stays silent, so an actor learns nothing from the timing of steps that
// do not concern it. That includes a step which advances time while the actor
// stays awaited with the same verbs: a match_prompt action based on an older
// step is then refused as stale_basis, and the actor should look again.
// A slow reader sees only the latest Wake.
func (e *Engine) Subscribe(actorID string, events bool) (<-chan Wake, func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.subscribe(actorID, events)
}

func (e *Engine) subscribeAll(actorID string) (<-chan Wake, func()) {
	return e.subscribe(actorID, true)
}

func (e *Engine) subscribe(actorID string, events bool) (<-chan Wake, func()) {
	s := &subscription{actorID, events, make(chan Wake, 1)}
	e.subs[s] = struct{}{}
	return s.ch, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.subs, s)
	}
}

// RosterFunc learns the new records of actors that changed at a step. subscribe is
// Subscribe with events; the actor then misses no step after this one.
type RosterFunc func(step uint64, changed []abi.ActorRecord, subscribe func(actorID string) (<-chan Wake, func()))

// WatchActors calls f with every actor there is now, and then after each step
// that spawned or retired actors. By then the step is durable, and no later one
// has begun. f runs under the engine's lock: it must return soon and not call the
// engine other than through subscribe.
func (e *Engine) WatchActors(f RosterFunc) (cancel func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roster[&f] = struct{}{}
	f(e.row.Step, store.NewOverlay(e.graph).Actors(), e.subscribeAll)
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.roster, &f)
	}
}
