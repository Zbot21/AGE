package archive

import (
	"errors"
	"fmt"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

const (
	stepChunk    = 32  // steps whose changes are read at once
	keepEvery    = 16  // distance of the states kept on the way to one asked for
	keepWithin   = 256 // only this close to it
	remeasure    = 256 // steps after which the size of a state is estimated afresh
	uncheckedMax = 64  // steps from a state in the cache after which the hash is checked
	liveWithin   = 64  // steps up to the last one that are cheaper to walk than to load it
)

// stateCache keeps rebuilt states, the most recently used first, within a budget.
type stateCache struct {
	budget, used int64
	frames       []*frame
	dropped      func(*store.State) // is told what has left the cache
}

// frame is a state that never changes any more, because every walk starts from a
// clone. Clones share most of their memory, so the sum of the sizes is too high.
type frame struct {
	st   *store.State
	size sizing
}

// sizing is an estimate of the memory a state takes, measured at some step and
// since then scaled with the number of entities.
type sizing struct {
	bytes    int64
	entities int
	step     uint64
}

func (z sizing) now(st *store.State) int64 {
	n := st.Graph.EntityCount()
	if z.entities == 0 || n <= z.entities {
		return z.bytes
	}
	return int64(float64(z.bytes) * float64(n) / float64(z.entities))
}

func measure(st *store.State) sizing {
	const (
		record = 400 // structs, map slots and index entries of an entity or relation
		field  = 90  // key header and Value
	)
	var n int64 = 4096
	var value func(v *abi.Value) int64
	fields := func(m map[string]abi.Value) (n int64) {
		if len(m) == 0 {
			return 0
		}
		n = field * int64(max(8, len(m)*4/3)) // a map has room for 8 at least
		for k, v := range m {
			n += int64(len(k)) + value(&v)
		}
		return n
	}
	value = func(v *abi.Value) int64 {
		n := int64(len(v.String))
		for i := range v.List {
			n += field + value(&v.List[i])
		}
		return n + fields(v.Map)
	}
	st.Graph.Records(func(rec any) {
		n += record
		switch r := rec.(type) {
		case *abi.Entity:
			n += int64(2*len(r.ID)+len(r.Kind)+len(r.OwnerRole)) + fields(r.Props)
			for _, t := range r.Tags {
				n += field + int64(len(t))
			}
		case *abi.Relation:
			n += int64(3*(len(r.FromID)+len(r.RelType)+len(r.ToID))) + fields(r.Meta)
		case *abi.ScheduledEvent:
			n += int64(len(r.EventID)+len(r.HookName)+len(r.TargetEntityID)) + fields(r.Payload)
			for _, c := range r.CausedBy {
				n += field + int64(len(c))
			}
		}
	})
	return sizing{n, st.Graph.EntityCount(), st.Row.Step}
}

// nearest returns the cached state of step, or of the closest one before it.
func (c *stateCache) nearest(step uint64) *frame {
	best := -1
	for i, f := range c.frames {
		if s := f.st.Row.Step; s <= step && (best < 0 || s > c.frames[best].st.Row.Step) {
			best = i
		}
	}
	if best < 0 {
		return nil
	}
	f := c.frames[best]
	c.frames = slices.Insert(slices.Delete(c.frames, best, best+1), 0, f)
	return f
}

// room makes place for a state, so that memory does not exceed the budget while
// that is built.
func (c *stateCache) room(bytes int64) {
	for len(c.frames) > 0 && c.used+bytes > c.budget {
		last := c.frames[len(c.frames)-1]
		c.used -= last.size.bytes
		c.frames[len(c.frames)-1] = nil
		c.frames = c.frames[:len(c.frames)-1]
		c.dropped(last.st)
	}
}

func (c *stateCache) add(st *store.State, size sizing) *frame {
	size.bytes, size.entities = size.now(st), st.Graph.EntityCount()
	c.room(size.bytes)
	f := &frame{st, size}
	c.frames, c.used = slices.Insert(c.frames, 0, f), c.used+size.bytes
	return f
}

// StateAt returns the state after a step was committed, and what the gate decided
// then, before any further input. The state is shared with the cache and must not be
// changed; its Clone may be. The decision is empty if this binary does not have the
// versions of the engine and Starlark that the step was recorded with.
func (r *Reader) StateAt(step uint64) (*store.State, abi.GateDecision, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stateAt(step)
}

func (r *Reader) stateAt(step uint64) (*store.State, abi.GateDecision, error) {
	iv, err := r.interval(step)
	if err != nil {
		return nil, abi.GateDecision{}, err
	}
	m := iv.moment(0)
	if m.err != nil && !errors.Is(m.err, ErrVersion) {
		return nil, m.gate, m.err
	}
	return iv.st, m.gate, nil
}

func notYet(step, last uint64) error {
	return fmt.Errorf("archive: step %d has not happened: the run is at step %d", step, last)
}

// state rebuilds the state as of a step from whatever is nearest.
func (r *Reader) state(step uint64) (*store.State, error) {
	near := r.states.nearest(step)
	if near != nil && near.st.Row.Step == step {
		return near.st, nil
	}
	last, err := r.b.LastStep()
	if err != nil {
		return nil, err
	}
	if step > last.Step {
		return nil, notYet(step, last.Step)
	}
	checkpoints, err := r.b.CheckpointSteps()
	if err != nil {
		return nil, err
	}
	base, known := uint64(0), false // the step of the best checkpoint
	for _, s := range checkpoints {
		if s <= step && (!known || s > base) {
			base, known = s, true
		}
	}
	fromCache := near != nil && (!known || near.st.Row.Step >= base)
	if fromCache {
		base, known = near.st.Row.Step, true
	}
	if step == last.Step && (!known || step-base > liveWithin) {
		// A run that goes on may commit while its tables are read. The hash tells, and
		// then the state is rebuilt like any other.
		if st, err := r.b.LoadState(); err == nil && st.Row.Step == step {
			return r.states.add(st, measure(st)).st, nil
		}
	}

	var st *store.State
	var size sizing
	switch {
	case fromCache:
		size = near.size
		r.states.room(size.bytes) // near itself may have to go, once it is copied
		st = near.st.Clone()
	case known:
		if len(r.states.frames) > 0 {
			r.states.room(r.states.frames[0].size.bytes) // this one will be about as large
		}
		if st, err = store.NearestCheckpoint(r.b, step); err != nil {
			return nil, err
		}
		size = measure(st)
	default:
		st = &store.State{Graph: store.NewWorldGraph(), PromptVerbs: map[string][]string{}}
	}
	next := uint64(0)
	if known {
		next = base + 1
	}
	if st, err = r.walk(st, &size, next, step); err != nil {
		if errors.Is(err, ErrVersion) && step == last.Step { // it is in the save file whole
			if st, err := r.b.LoadState(); err == nil && st.Row.Step == step {
				return r.states.add(st, measure(st)).st, nil
			}
		}
		return nil, err
	}
	if !fromCache && next <= step || step-base > uncheckedMax {
		if got := store.HashWorld(st.Graph).Root(st.Row.Time); got != st.Row.StateHash {
			return nil, fmt.Errorf("archive: the state rebuilt for step %d hashes to %s, recorded %s", step, got, st.Row.StateHash)
		}
	}
	if size.entities == 0 {
		size = measure(st)
	}
	return r.states.add(st, size).st, nil
}

// walk takes a state of its own from before step next to step to.
func (r *Reader) walk(st *store.State, size *sizing, next, to uint64) (*store.State, error) {
	replayed := false
	for next <= to {
		end := min(to, next+stepChunk-1)
		rows, err := r.b.Steps(next, end)
		if err != nil {
			return nil, err
		}
		if uint64(len(rows)) != end-next+1 {
			return nil, fmt.Errorf("archive: steps between %d and %d are missing", next, end)
		}
		audit, err := r.b.Audit(next, end)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			n := 0
			for n < len(audit) && audit[n].Step == row.Step {
				n++
			}
			err := engine.StepForwardFromAudit(st, engine.AuditStepDelta{Row: row, Audit: audit[:n]})
			audit = audit[n:]
			if errors.Is(err, store.ErrNoDeltas) {
				if !replayed {
					if err := r.follow(); err != nil {
						return nil, err
					}
					replayed = true
				}
				err = r.replayStep(st, row)
			}
			if err != nil {
				return nil, fmt.Errorf("archive: rebuilding step %d: %w", row.Step, err)
			}
			if row.Step-size.step >= remeasure || size.entities == 0 {
				*size = measure(st)
			}
			if row.Step%keepEvery == 0 && row.Step < to && to-row.Step <= keepWithin && size.now(st) <= r.states.budget/8 {
				r.states.add(st.Clone(), *size)
			}
		}
		next = end + 1
	}
	return st, nil
}

// replayStep runs the rules again for a step whose changes were not recorded.
func (r *Reader) replayStep(st *store.State, row store.StepRow) error {
	in := engine.StepReplayInputs{Seed: r.meta.WorldSeed, Row: row}
	var err error
	if in.Inputs, err = r.inputsOf(row.Step); err != nil {
		return err
	}
	version := 0
	if row.Step > 0 {
		before := row.Step - 1
		version = r.versionAt(before)
		if in.Pending, err = r.pendingAt(before); err != nil {
			return err
		}
		in.Connected = r.log.connectedAt(before)
	}
	cart, err := r.runnable(version)
	if err != nil {
		return err
	}
	for i := range in.Inputs {
		if isUpgrade(&in.Inputs[i]) {
			if version++; version >= len(r.versions) {
				return errors.New("archive: a cartridge upgrade has no cartridge_versions row")
			}
			c, err := r.runnable(version)
			if err != nil {
				return err
			}
			in.Upgrades = append(in.Upgrades, c)
		}
	}
	return engine.ReplayStepFromInputs(cart.Runtime, st, in)
}
