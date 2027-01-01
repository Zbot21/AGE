// Package archive reads the save files of runs, finished, crashed or still going
// on, and never changes one. It rebuilds past states within a memory budget, tells
// what an actor was shown, and follows causes and effects. Everything that looks
// back at a run, such as pkg/story, goes through it.
package archive

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

const defaultCacheBudget = 512 << 20

// Options tunes a Reader.
type Options struct {
	// CacheBudgetBytes bounds the memory that rebuilt states may take, by estimate;
	// 0 means 512 MiB. The state in use is kept even if it alone is larger.
	CacheBudgetBytes int64
	// Load makes the stored cartridges runnable. Nil means starlark.Load.
	Load engine.Loader
}

// Reader is an open save file. It is safe for concurrent use.
type Reader struct {
	path string
	b    *store.ReadOnly
	db   *sql.DB
	meta store.Meta
	load engine.Loader

	mu       sync.Mutex // guards all below
	versions []store.CartridgeVersion
	carts    map[string]cartridge // by hash
	states   stateCache
	log      inputLog
	between  []*interval // recently used, the latest first
	ix       *index      // nil until something needs it
	sources  map[uint64]map[string]ActionRef
	triggers map[string][]ActionRef
}

// Open opens a save file for reading.
func Open(dbPath string, opts Options) (*Reader, error) {
	if opts.CacheBudgetBytes <= 0 {
		opts.CacheBudgetBytes = defaultCacheBudget
	}
	if opts.Load == nil {
		opts.Load = starlark.Load
	}
	b, err := store.OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	r := &Reader{path: dbPath, b: b, db: b.DB, load: opts.Load, carts: map[string]cartridge{},
		states: stateCache{budget: opts.CacheBudgetBytes}, sources: map[uint64]map[string]ActionRef{}, triggers: map[string][]ActionRef{}}
	r.states.dropped = r.forget
	if r.meta, err = b.Meta(); err == nil {
		err = r.loadVersions()
	}
	if err == nil {
		_, err = b.LastStep()
	}
	if err != nil {
		return nil, errors.Join(err, b.Close())
	}
	return r, nil
}

// Close closes the save file and its index.
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var err error
	if r.ix != nil {
		err = r.ix.db.Close()
		r.ix = nil
	}
	return errors.Join(err, r.b.Close())
}

// Refresh takes in what a run that is still going on has written since the last
// call. Only the new rows are read.
func (r *Reader) Refresh() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.follow(); err != nil {
		return err
	}
	return r.openIndex()
}

// follow takes in new inputs and cartridges. It has to be called after the last step
// was read, so that it knows all that led up to that.
func (r *Reader) follow() error {
	through := r.log.through
	if err := r.log.update(r.db); err != nil {
		return err
	}
	if r.log.through != through {
		r.between = nil // the newest one may have got more inputs
	}
	n := 0
	if err := r.db.QueryRow(`SELECT count(*) FROM cartridge_versions`).Scan(&n); err != nil || n == len(r.versions) {
		return err
	}
	r.between = nil
	return r.loadVersions()
}

func (r *Reader) loadVersions() error {
	versions, err := r.b.Versions()
	if err == nil && len(versions) == 0 {
		err = errors.New("archive: the save file has no cartridge")
	}
	if err != nil {
		return err
	}
	r.versions = versions
	return nil
}

// LastStep is the latest committed step.
func (r *Reader) LastStep() (store.StepRow, error) { return r.b.LastStep() }

// Steps returns the rows of a range of steps.
func (r *Reader) Steps(from, to uint64) ([]store.StepRow, error) { return r.b.Steps(from, clamp(to)) }

// clamp makes an upper bound fit SQLite's signed integers.
func clamp(n uint64) uint64 { return min(n, math.MaxInt64) }

// ---- cartridges ----

// ErrVersion is wrapped where the rules of a run would have to run again, and were
// recorded with another engine or Starlark version than this binary has.
var ErrVersion = errors.New("archive: recorded with another engine or starlark version")

type cartridge struct {
	engine.Cartridge
	err error // it does not load
}

func (r *Reader) cartridge(v store.CartridgeVersion) (engine.Cartridge, error) {
	c, ok := r.carts[v.CartridgeHash]
	if !ok {
		if c.Cartridge, c.err = r.load(v.Bundle); c.err == nil {
			c.Bundle = v.Bundle
		}
		r.carts[v.CartridgeHash] = c
	}
	return c.Cartridge, c.err
}

// runnable is cartridge for running the rules as they ran then.
func (r *Reader) runnable(version int) (engine.Cartridge, error) {
	v := r.versions[version]
	if v.EngineVersion != engine.EngineVersion {
		return engine.Cartridge{}, fmt.Errorf("%w: engine %q, this one is %q", ErrVersion, v.EngineVersion, engine.EngineVersion)
	}
	c, err := r.cartridge(v)
	if err != nil {
		return c, fmt.Errorf("%w: %w", ErrVersion, err)
	}
	if c.StarlarkVersion != v.StarlarkVersion {
		return c, fmt.Errorf("%w: starlark %q, this one is %q", ErrVersion, v.StarlarkVersion, c.StarlarkVersion)
	}
	return c, nil
}

// versionAt is the index of the cartridge in effect when step was committed, and
// from then on until an input of the next step replaces it.
func (r *Reader) versionAt(step uint64) int {
	i := 0
	for i+1 < len(r.versions) && r.versions[i+1].FromStep < step {
		i++
	}
	return i
}

// ---- what the run is ----

// RunMeta describes a run as a whole.
type RunMeta struct {
	store.Meta
	Versions    []Version
	First, Last store.StepRow
	Actors      []Actor // sorted by ID
}

// Version is a cartridge that was in effect after FromStep, and at step 0.
type Version struct {
	FromStep                       uint64
	Name, Version                  string // empty if this binary cannot load it
	CartridgeHash                  string
	EngineVersion, StarlarkVersion string
}

// Actor is one actor over the whole run.
type Actor struct {
	abi.ActorRecord // as of the last step
	FromStep        uint64
	InitialRole     string
	Changes         []RoleChange // after FromStep
	// RolesInferred says that the audit log was kept without changes, so that
	// FromStep and Changes tell when the input log first shows a role.
	RolesInferred bool
	Models        []ModelSpan
	Seats         []Seat     // from runner_seats, if the file has it
	Telemetry     *Telemetry // from runner_telemetry, if the file has any for this actor
}

// RoleChange is a step at which an actor got a role, or was retired.
type RoleChange struct {
	Step   uint64 `json:"step"`
	Role   string `json:"role"`
	Active bool   `json:"active"`
}

// ModelSpan is a stretch of steps in which an actor's actions came from one model.
// Default actions of the cartridge do not count. ModelID is empty for a person, or
// where none was named.
type ModelSpan struct {
	FromStep uint64 `json:"from_step"`
	ToStep   uint64 `json:"to_step"`
	ModelID  string `json:"model_id"`
}

// Seat is what a runner was set to for an actor from a step on.
type Seat struct {
	FromStep       uint64 `json:"from_step"`
	RunnerKind     string `json:"runner_kind"`
	RequestedModel string `json:"requested_model"`
}

// Telemetry sums up the model calls made for an actor.
type Telemetry struct {
	Calls            int64 `json:"calls"`
	Retries          int64 `json:"retries"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CachedTokens     int64 `json:"cached_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	LatencyMS        int64 `json:"latency_ms"`
	// CostMicroUSD is nil if the price of any call is unknown.
	CostMicroUSD *int64 `json:"estimated_cost_microusd"`
}

// Meta reads the identity of the run and its roster.
func (r *Reader) Meta() (RunMeta, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := RunMeta{Meta: r.meta}
	var err error
	if m.Last, err = r.b.LastStep(); err != nil {
		return m, err
	}
	if err := r.follow(); err != nil {
		return m, err
	}
	for _, v := range r.versions {
		out := Version{FromStep: v.FromStep, CartridgeHash: v.CartridgeHash, EngineVersion: v.EngineVersion, StarlarkVersion: v.StarlarkVersion}
		if c, err := r.cartridge(v); err == nil {
			out.Name, out.Version = c.Runtime.Manifest().Name, c.Runtime.Manifest().Version
		}
		m.Versions = append(m.Versions, out)
	}
	first, err := r.b.Steps(0, 0)
	if err != nil || len(first) == 0 {
		return m, errors.Join(errors.New("archive: the save file has no step 0"), err)
	}
	m.First = first[0]
	if m.Actors, err = r.actors(); err != nil {
		return m, err
	}
	return m, r.runners(m.Actors)
}

func (r *Reader) actors() ([]Actor, error) {
	if err := r.openIndex(); err != nil {
		return nil, err
	}
	records, err := r.b.Actors()
	if err != nil {
		return nil, err
	}
	known, whole, err := r.ix.roles()
	if err != nil {
		return nil, err
	}
	out := make([]Actor, len(records))
	for i, a := range records {
		seen := r.log.actors[a.ActorID]
		if seen == nil {
			seen = &seenActor{}
		}
		history := known[a.ActorID]
		if !whole {
			history = mergeRoles(history, seen.roles, a)
		}
		out[i] = Actor{ActorRecord: a, RolesInferred: !whole, Models: slices.Clone(seen.models), InitialRole: a.Role}
		if len(history) > 0 {
			out[i].FromStep, out[i].InitialRole, out[i].Changes = history[0].Step, history[0].Role, history[1:]
		}
	}
	return out, nil
}

// mergeRoles joins the changes of role that are on record with those that the input
// log shows, and with the role the actor ended up with.
func mergeRoles(recorded, seen []RoleChange, now abi.ActorRecord) []RoleChange {
	all := slices.Concat(recorded, seen)
	slices.SortStableFunc(all, func(a, b RoleChange) int { return cmp.Compare(a.Step, b.Step) })
	if n := len(all); n > 0 && (all[n-1].Role != now.Role || all[n-1].Active != now.Active) {
		all = append(all, RoleChange{all[n-1].Step, now.Role, now.Active})
	}
	return slices.CompactFunc(all, func(a, b RoleChange) bool { return a.Role == b.Role && a.Active == b.Active })
}

// runners adds what a runner of models noted in tables of its own.
func (r *Reader) runners(actors []Actor) error {
	byID := map[string]*Actor{}
	for i := range actors {
		byID[actors[i].ActorID] = &actors[i]
	}
	if has, err := r.hasTable("runner_seats"); err != nil {
		return err
	} else if has {
		err := each(r.db, func(rows *sql.Rows) error {
			var id string
			var s Seat
			if err := rows.Scan(&id, &s.FromStep, &s.RunnerKind, &s.RequestedModel); err != nil {
				return err
			}
			if a := byID[id]; a != nil {
				a.Seats = append(a.Seats, s)
			}
			return nil
		}, `SELECT actor_id, from_step, runner_kind, requested_model FROM runner_seats ORDER BY from_step`)
		if err != nil {
			return err
		}
	}
	if has, err := r.hasTable("runner_telemetry"); err != nil || !has {
		return err
	}
	return each(r.db, func(rows *sql.Rows) error {
		id, t, err := scanTelemetry(rows)
		if a := byID[id]; err == nil && a != nil {
			a.Telemetry = &t
		}
		return err
	}, `SELECT `+telemetryCols+` FROM runner_telemetry GROUP BY actor_id`)
}

const telemetryCols = `actor_id, COUNT(*), SUM(attempt > 0), SUM(prompt_tokens), SUM(cached_tokens), SUM(cache_write_tokens),
		SUM(completion_tokens), SUM(latency_ms), COUNT(estimated_cost_microusd), SUM(estimated_cost_microusd)`

func scanTelemetry(rows *sql.Rows) (id string, t Telemetry, err error) {
	var priced int64
	var cost sql.NullInt64
	err = rows.Scan(&id, &t.Calls, &t.Retries, &t.PromptTokens, &t.CachedTokens, &t.CacheWriteTokens, &t.CompletionTokens, &t.LatencyMS, &priced, &cost)
	if priced == t.Calls && cost.Valid {
		t.CostMicroUSD = &cost.Int64
	}
	return id, t, err
}

// TelemetryOf sums up the model calls that were made for one action. It is nil if
// the file has none.
func (r *Reader) TelemetryOf(a ActionRef) (out *Telemetry, err error) {
	if has, err := r.hasTable("runner_telemetry"); err != nil || !has {
		return nil, err
	}
	return out, each(r.db, func(rows *sql.Rows) error {
		_, t, err := scanTelemetry(rows)
		out = &t
		return err
	}, `SELECT `+telemetryCols+` FROM runner_telemetry WHERE actor_id = ? AND request_id = ? GROUP BY actor_id`, a.ActorID, a.RequestID)
}

func (r *Reader) hasTable(name string) (bool, error) {
	var n int
	err := r.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0, err
}

// each calls f for every row of a query.
func each(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, f func(*sql.Rows) error, q string, args ...any) error {
	rows, err := db.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := f(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// placeholders returns the text of an IN list, and its arguments.
func placeholders(ss []string) (string, []any) {
	args := make([]any, len(ss))
	for i, s := range ss {
		args[i] = s
	}
	return "(" + strings.TrimSuffix(strings.Repeat("?, ", len(ss)), ", ") + ")", args
}

// RunOutcome is how a run ended, or where it stands.
type RunOutcome struct {
	Source  string // "game_end" for an event of that type, else "gate"
	Status  abi.GateStatus
	Outcome string // of game_end
	Reason  string // of game_end, or the gate's end_reason
}

// Outcome reads the closing game_end event. In a run without one the gate is asked
// again at the last step; Status is empty if this binary does not have the versions
// to do that.
func (r *Reader) Outcome() (RunOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.openIndex(); err != nil {
		return RunOutcome{}, err
	}
	id, err := r.ix.gameEnd()
	if err != nil {
		return RunOutcome{}, err
	}
	if id != "" {
		ev, err := r.event(id)
		if err != nil {
			return RunOutcome{}, err
		}
		return RunOutcome{Source: gameEnd, Status: abi.GateEnded, Outcome: plain(ev.Event.Payload["outcome"]), Reason: plain(ev.Event.Payload["reason"])}, nil
	}
	last, err := r.b.LastStep()
	if err != nil {
		return RunOutcome{}, err
	}
	_, gate, err := r.stateAt(last.Step)
	return RunOutcome{Source: "gate", Status: gate.Status, Reason: gate.EndReason}, err
}

// plain shows a value as text: a string as it is, nothing for null, else JSON.
func plain(v abi.Value) string {
	switch v.Kind {
	case abi.ValNull:
		return ""
	case abi.ValString:
		return v.String
	}
	b, err := v.MarshalJSON()
	if err != nil {
		return ""
	}
	return string(b)
}

// ErrNoActor is wrapped where an actor is asked for that does not exist, or not yet.
var ErrNoActor = errors.New("archive: there is no such actor")

// ActorRoleAt returns the role in the actor's record as of a step.
func (r *Reader) ActorRoleAt(step uint64, actorID string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	last, err := r.b.LastStep()
	if err != nil {
		return "", err
	}
	if step > last.Step {
		return "", notYet(step, last.Step)
	}
	if err := r.openIndex(); err != nil {
		return "", err
	}
	role, whole, err := r.ix.roleAt(step, actorID)
	if err != nil {
		return "", err
	}
	if !whole {
		st, err := r.state(step)
		if err != nil {
			return "", err
		}
		if a, ok := store.NewOverlay(st.Graph).GetActor(actorID); ok {
			role = a.Role
		}
	}
	if role == "" {
		return "", fmt.Errorf("%w: %q at step %d", ErrNoActor, actorID, step)
	}
	return role, nil
}
