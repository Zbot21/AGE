package engine

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

const logChunk = 1000

// Resume continues a stopped run from the live tables, restoring pending
// inputs, queued controls, prompt steps and connections without replaying
// history. If upgrade is non-nil and differs from the stored cartridge, the
// change is recorded at the current step and its migrate hook runs.
func Resume(b store.Backend, load Loader, upgrade *Cartridge, opts Options) (*Engine, error) {
	versions, err := b.Versions()
	if err != nil {
		return nil, err
	}
	if len(versions) == 0 {
		return nil, store.ErrNoSteps
	}
	current := versions[len(versions)-1]
	st, err := b.LoadState()
	if errors.Is(err, store.ErrNoDeltas) { // from a store that keeps no live tables
		var last store.StepRow
		if last, err = b.LastStep(); err == nil {
			st, err = stateAt(b, load, last.Step)
		}
	}
	if err != nil {
		return nil, err
	}
	pending, err := b.PendingInputs()
	if err != nil {
		return nil, err
	}
	conns, err := b.ConnectionInputs()
	if err != nil {
		return nil, err
	}
	arrival, err := b.LastArrival()
	if err != nil {
		return nil, err
	}
	e, err := newEngine(b, opts)
	if err != nil {
		return nil, err
	}
	changed := upgrade != nil && upgrade.Hash() != current.CartridgeHash
	cart := Cartridge{}
	if changed {
		cart = *upgrade
	} else if cart, err = loadCartridge(load, current); err != nil {
		return nil, err
	}
	if err := e.setCartridge(cart); err != nil {
		return nil, err
	}
	e.restore(st, pending, conns, arrival)
	if changed || current.EngineVersion != EngineVersion || current.StarlarkVersion != cart.StarlarkVersion {
		if err := e.upgrade(cart, changed); err != nil {
			return nil, err
		}
	}
	return e, nil
}

func loadCartridge(load Loader, v store.CartridgeVersion) (Cartridge, error) {
	if load == nil {
		return Cartridge{}, errors.New("engine: a cartridge loader is required")
	}
	c, err := load(v.Bundle)
	if err != nil {
		return c, fmt.Errorf("engine: loading cartridge %s: %w", v.CartridgeHash, err)
	}
	c.Bundle = v.Bundle
	return c, nil
}

func (e *Engine) restore(st *store.State, pending, conns []store.InputRow, arrival uint64) {
	e.started = true
	e.graph, e.promptVerbs, e.row, e.arrival = st.Graph, st.PromptVerbs, st.Row, arrival
	if e.hasher != nil {
		e.hasher = store.HashWorld(st.Graph)
	}
	for _, row := range pending {
		in := &input{row: row}
		if row.Kind == store.KindAction || row.Kind == store.KindBotAction {
			e.addPending(in)
			e.byKey[reqKey{row.ActorID, row.RequestID}] = in
		} else {
			e.controls = append(e.controls, in)
		}
	}
	for i := range conns {
		e.applyConnection(&conns[i])
	}
}

// upgrade switches to a new cartridge at the current step. The logged control
// row fixes its place among the inputs for replay.
func (e *Engine) upgrade(cart Cartridge, migrate bool) error {
	if err := e.setCartridge(cart); err != nil {
		return err
	}
	for _, ev := range e.committedWorld().ScheduledEvents() {
		if !e.hooks[ev.HookName] {
			return fmt.Errorf("engine: cartridge upgrade: queued event %q needs hook %q, which the new cartridge does not have", ev.EventID, ev.HookName)
		}
	}
	e.log(store.InputRow{Kind: store.KindControl, Verb: verbUpgrade, Status: store.StatusCommitted,
		Args:   map[string]abi.Value{"cartridge_hash": abi.Str(cart.Hash()), "migrate": abi.Bool(migrate)},
		Result: mustJSON(Result{Status: store.StatusCommitted, Step: e.nextStep()})}, e.nextStep())
	e.versions = append(e.versions, e.versionRow(e.row.Step))
	hook := e.manifest.MigrateHook
	if !migrate || hook == "" {
		return e.flush()
	}
	// The run carries the upgrade's log rows into its own commit, so a failed
	// migration leaves the save file on the old cartridge.
	r := e.newRun("migrate", e.nextStep())
	r.keepControls = true
	r.logRows, r.versions = e.dirty, e.versions
	e.dirty, e.versions = nil, nil
	if err := r.callHook(hook, "migrate", hook, nil); err != nil {
		return err
	}
	return r.finish()
}

func isUpgrade(r *store.InputRow) bool {
	return r.Kind == store.KindControl && r.Verb == verbUpgrade && r.Status == store.StatusCommitted
}

// VerifyOptions selects what Verify replays.
type VerifyOptions struct {
	// StarlarkVersion is the Starlark version linked into this binary.
	StarlarkVersion string
	// FromCheckpoint starts at the nearest checkpoint at or before this step
	// instead of step 0.
	FromCheckpoint *uint64
}

// VerifyReport summarizes a successful verification.
type VerifyReport struct {
	FirstStep, LastStep uint64
	Steps, Inputs       uint64
}

// Divergence reports the first difference between a replay and its record.
type Divergence struct {
	Step   uint64
	Detail string
}

func (d *Divergence) Error() string {
	return fmt.Sprintf("engine: replay diverges at step %d: %s", d.Step, d.Detail)
}

// Verify re-executes the logged inputs under the recorded cartridges and checks
// every step's state_hash and events_hash, and every input's result, bit for bit.
func Verify(b store.Backend, load Loader, opts VerifyOptions) (VerifyReport, error) {
	var rep VerifyReport
	versions, err := b.Versions()
	if err != nil {
		return rep, err
	}
	if len(versions) == 0 {
		return rep, store.ErrNoSteps
	}
	for _, v := range versions {
		if v.EngineVersion != EngineVersion || v.StarlarkVersion != opts.StarlarkVersion {
			return rep, fmt.Errorf("engine: refusing to verify: cartridge from step %d was recorded with engine %q and starlark %q, this binary has %q and %q",
				v.FromStep, v.EngineVersion, v.StarlarkVersion, EngineVersion, opts.StarlarkVersion)
		}
	}
	last, err := b.LastStep()
	if err != nil {
		return rep, err
	}
	var from *store.State
	if opts.FromCheckpoint != nil {
		if from, err = store.NearestCheckpoint(b, *opts.FromCheckpoint); err != nil {
			return rep, err
		}
		if from == nil {
			return rep, fmt.Errorf("engine: no checkpoint at or before step %d", *opts.FromCheckpoint)
		}
	}
	_, rep, err = replay(b, versions, load, from, last.Step)
	return rep, err
}

// stateAt rebuilds the state at step. A run recorded with AuditOff has no deltas
// to rebuild it from, so there the input log is replayed from the nearest
// checkpoint, or from step 0, checking every hash on the way.
func stateAt(b store.Backend, load Loader, step uint64) (*store.State, error) {
	st, err := store.Reconstruct(b, step)
	if !errors.Is(err, store.ErrNoDeltas) {
		return st, err
	}
	versions, err := b.Versions()
	if err != nil {
		return nil, err
	}
	from, err := store.NearestCheckpoint(b, step)
	if err != nil {
		return nil, err
	}
	// A version that has no part in the steps to replay does not matter. One that was
	// replaced right at the checkpoint has: it admitted what came before the upgrade.
	for i, v := range versions {
		replaced := from != nil && i+1 < len(versions) && versions[i+1].FromStep < from.Row.Step
		if replaced || (i > 0 && v.FromStep >= step) {
			continue
		}
		cart, err := loadCartridge(load, v)
		if err != nil {
			return nil, err
		}
		if v.EngineVersion != EngineVersion || v.StarlarkVersion != cart.StarlarkVersion {
			return nil, fmt.Errorf("engine: step %d can only be reached by a replay, as this run has no audit deltas (--audit-mode=off), but its steps after %d were recorded with engine %q and starlark %q, and this binary has %q and %q",
				step, v.FromStep, v.EngineVersion, v.StarlarkVersion, EngineVersion, cart.StarlarkVersion)
		}
	}
	e, _, err := replay(b, versions, load, from, step)
	if err != nil {
		return nil, err
	}
	return &store.State{Graph: e.graph, PromptVerbs: e.promptVerbs, Row: e.row}, nil
}

// replay re-executes the logged inputs up to and including step last, starting
// after the state from, or at step 0 if that is nil. It checks every step and
// every input settled on the way against the record.
func replay(b store.Backend, versions []store.CartridgeVersion, load Loader, from *store.State, last uint64) (*Engine, VerifyReport, error) {
	var rep VerifyReport
	chk := &checker{src: b, expect: map[uint64]store.InputRow{}}
	e, err := newEngine(chk, Options{})
	if err != nil {
		return nil, rep, err
	}
	err = e.replay(chk, &rep, b, versions, load, from, last)
	return e, rep, err
}

func (e *Engine) replay(chk *checker, rep *VerifyReport, b store.Backend, versions []store.CartridgeVersion, load Loader, from *store.State, last uint64) error {
	log := &logReader{b: b}
	version := 0 // index into versions of the cartridge in effect
	if from != nil {
		at := from.Row.Step
		var pending, conns []store.InputRow
		arrival := uint64(0)
		for {
			row, err := log.peek()
			if err != nil {
				return err
			}
			if row == nil || row.Step > at {
				break
			}
			if isUpgrade(row) {
				version++
			}
			if row.Kind == store.KindConnection && row.Status != store.StatusRejected {
				conns = append(conns, *row)
			}
			if was := row.AsOf(at); was.Status == store.StatusPending {
				chk.expect[row.ArrivalSeq] = *row
				pending = append(pending, was)
			}
			arrival = row.ArrivalSeq
			log.next()
		}
		cart, err := loadCartridge(load, versions[version])
		if err != nil {
			return err
		}
		if err := e.setCartridge(cart); err != nil {
			return err
		}
		e.restore(from, pending, conns, arrival)
		rep.FirstStep = at + 1
	} else {
		var actors []abi.ActorRecord
		for {
			row, err := log.peek()
			if err != nil {
				return err
			}
			if row == nil || row.Step > 0 {
				break
			}
			chk.expect[row.ArrivalSeq] = *row
			actors = append(actors, abi.ActorRecord{ActorID: row.ActorID, Role: row.Role, EntityID: row.Args["entity_id"].String})
			log.next()
		}
		cart, err := loadCartridge(load, versions[0])
		if err != nil {
			return err
		}
		if err := e.genesis(cart, actors); err != nil {
			return chk.explain(err)
		}
	}

	runTo := func(step uint64) error {
		for e.row.Step < step {
			r, err := e.step()
			if err != nil {
				return chk.explain(err)
			}
			if !r.Committed {
				return &Divergence{e.nextStep(), fmt.Sprintf("the gate returned %q where a step was recorded", r.Status)}
			}
		}
		return nil
	}
	for {
		row, err := log.peek()
		if err != nil {
			return err
		}
		if row == nil || row.Step > last {
			break
		}
		if err := runTo(row.Step - 1); err != nil {
			return err
		}
		chk.expect[row.ArrivalSeq] = *row
		e.arrival = row.ArrivalSeq - 1
		switch {
		case isUpgrade(row):
			if version++; version >= len(versions) || versions[version].CartridgeHash != row.Args["cartridge_hash"].String {
				return &Divergence{row.Step, "a cartridge upgrade has no matching cartridge_versions row"}
			}
			cart, err := loadCartridge(load, versions[version])
			if err == nil {
				err = e.upgrade(cart, row.Args["migrate"].Bool)
			}
			if err != nil {
				return chk.explain(err)
			}
		case row.Kind == store.KindAction || row.Kind == store.KindBotAction:
			// Recorded default actions are consumed by the control that made them.
			if row.Kind == store.KindAction && strings.HasPrefix(row.RequestID, reservedPrefix) {
				return &Divergence{row.Step, fmt.Sprintf("the recorded default action of actor %q was not made again", row.ActorID)}
			}
			in := input{row: *row}
			if err := e.admit(row.Kind, in.request()); err != nil {
				return chk.explain(err)
			}
		default:
			_, defaults, err := e.admitControl(abi.ControlInput{ControlID: row.RequestID, Kind: row.Verb, ActorID: row.ActorID, Payload: row.Args}, "")
			if err != nil {
				return chk.explain(err)
			}
			for i, in := range defaults {
				rep.Inputs++
				log.next()
				got := &in.row
				if row, err = log.peek(); err != nil {
					return err
				}
				if row == nil || got.ArrivalSeq != row.ArrivalSeq || got.Kind != row.Kind || got.RequestID != row.RequestID ||
					got.ActorID != row.ActorID || got.Verb != row.Verb || !abi.Map(got.Args).Equal(abi.Map(row.Args)) {
					return &Divergence{got.Step, fmt.Sprintf("default action %d of actor %q was not recorded like that", i+1, got.ActorID)}
				}
				chk.expect[row.ArrivalSeq] = *row
			}
		}
		if e.arrival != row.ArrivalSeq {
			return &Divergence{row.Step, fmt.Sprintf("input %d was not logged again", row.ArrivalSeq)}
		}
		rep.Inputs++
		log.next()
	}
	if err := runTo(last); err != nil {
		return err
	}
	if err := e.flush(); err != nil {
		return chk.explain(err)
	}
	for _, row := range chk.expect {
		if row = row.AsOf(last); row.Status != store.StatusPending {
			return &Divergence{row.ResolvedStep, fmt.Sprintf("input %d was recorded as %s but is still pending", row.ArrivalSeq, row.Status)}
		}
	}
	rep.LastStep, rep.Steps = last, chk.steps
	return nil
}

// logReader streams the input log in chunks.
type logReader struct {
	b    store.Backend
	rows []store.InputRow
	seq  uint64
	done bool
}

func (l *logReader) peek() (*store.InputRow, error) {
	if len(l.rows) == 0 && !l.done {
		rows, err := l.b.InputsAfter(l.seq, logChunk)
		if err != nil {
			return nil, err
		}
		l.rows, l.done = rows, len(rows) == 0
	}
	if len(l.rows) == 0 {
		return nil, nil
	}
	return &l.rows[0], nil
}

func (l *logReader) next() {
	l.seq = l.rows[0].ArrivalSeq
	l.rows = l.rows[1:]
}

// checker is the backend of a replaying engine: instead of storing commits it
// compares them with the recorded run.
type checker struct {
	store.Backend // nil; the replaying engine only uses the methods below
	src           store.Backend
	expect        map[uint64]store.InputRow // fed inputs whose recorded outcome is still unconfirmed
	rows          []store.StepRow
	steps         uint64
	diverged      error
	unhashed      bool // the replaying engine leaves state hashes out
}

func (c *checker) Meta() (store.Meta, error) { return c.src.Meta() }

func (c *checker) FindRequest(string, string) (store.InputRow, bool, error) {
	return store.InputRow{}, false, nil // logged keys are unique, so every replayed key is new
}

func (c *checker) Write(commits ...*store.Commit) error {
	for _, cm := range commits {
		if err := c.check(cm); err != nil {
			c.diverged = err
			return err
		}
	}
	return nil
}

func (c *checker) check(cm *store.Commit) error {
	if got := cm.Step; got != nil {
		if len(c.rows) == 0 {
			rows, err := c.src.Steps(got.Step, got.Step+logChunk-1)
			if err != nil {
				return err
			}
			c.rows = rows
		}
		if len(c.rows) == 0 || c.rows[0].Step != got.Step {
			return &Divergence{got.Step, "this step was not recorded"}
		}
		want := c.rows[0]
		c.rows = c.rows[1:]
		if c.unhashed {
			want.StateHash = store.Digest{}
		}
		switch {
		case got.StateHash != want.StateHash:
			return &Divergence{got.Step, fmt.Sprintf("state_hash is %s, recorded %s", got.StateHash, want.StateHash)}
		case got.EventsHash != want.EventsHash:
			return &Divergence{got.Step, fmt.Sprintf("events_hash is %s, recorded %s", got.EventsHash, want.EventsHash)}
		case *got != want:
			return &Divergence{got.Step, fmt.Sprintf("step is %+v, recorded %+v", *got, want)}
		}
		c.steps++
	}
	for _, got := range cm.Inputs {
		if got.Status == store.StatusPending {
			continue
		}
		want, ok := c.expect[got.ArrivalSeq]
		if !ok || got.Status != want.Status || got.ResolvedStep != want.ResolvedStep || !bytes.Equal(got.Result, want.Result) {
			return &Divergence{got.ResolvedStep, fmt.Sprintf("input %d resolved as %s, recorded %s", got.ArrivalSeq, got.Result, want.Result)}
		}
		delete(c.expect, got.ArrivalSeq)
	}
	return nil
}

// explain prefers the divergence that made the replaying engine stop.
func (c *checker) explain(err error) error {
	if c.diverged != nil {
		return c.diverged
	}
	return fmt.Errorf("engine: replay failed: %w", err)
}

// Fork copies a run up to and including step into dst, an empty backend with
// the same Meta. Inputs that arrived after that step are left behind; inputs
// that were still pending at it are pending again. load is needed only if src was
// recorded with store.AuditOff.
func Fork(src store.Backend, load Loader, step uint64, dst store.Backend) error {
	if _, err := dst.LastStep(); !errors.Is(err, store.ErrNoSteps) {
		return errors.Join(errors.New("engine: fork destination is not an empty save file"), err)
	}
	last, err := src.LastStep()
	if err != nil {
		return err
	}
	if step > last.Step {
		return fmt.Errorf("engine: cannot fork at step %d: the run ends at step %d", step, last.Step)
	}
	st, err := stateAt(src, load, step)
	if err != nil {
		return err
	}
	versions, err := src.Versions()
	if err != nil {
		return err
	}
	checkpoints, err := src.CheckpointSteps()
	if err != nil {
		return err
	}

	log := &logReader{b: src}
	used := 1
	for {
		c := &store.Commit{}
		for len(c.Inputs) < logChunk {
			row, err := log.peek()
			if err != nil {
				return err
			}
			if row == nil || row.Step > step {
				break
			}
			if isUpgrade(row) {
				used++
			}
			c.Inputs = append(c.Inputs, row.AsOf(step))
			log.next()
		}
		if len(c.Inputs) == 0 {
			break
		}
		if err := dst.Write(c); err != nil {
			return err
		}
	}
	if used > len(versions) {
		return errors.New("engine: save file is missing cartridge_versions rows")
	}
	if err := dst.Write(&store.Commit{Versions: versions[:used]}); err != nil {
		return err
	}

	for from := uint64(0); from <= step; from += logChunk {
		to := min(step, from+logChunk-1)
		rows, err := src.Steps(from, to)
		if err != nil {
			return err
		}
		events, err := src.Events(from, to)
		if err != nil {
			return err
		}
		audit, err := src.Audit(from, to)
		if err != nil {
			return err
		}
		views, err := src.ActorViews(from, to)
		if err != nil {
			return err
		}
		reads, err := src.ResourceReads(from, to)
		if err != nil {
			return err
		}
		commits := []*store.Commit{{Views: views, Reads: reads}}
		for i := range rows {
			c := &store.Commit{Step: &rows[i]}
			n := 0
			for n < len(events) && events[n].Step == rows[i].Step {
				n++
			}
			c.Events, events = events[:n], events[n:]
			for n = 0; n < len(audit) && audit[n].Step == rows[i].Step; {
				n++
			}
			c.Audit, audit = audit[:n], audit[n:]
			if slices.Contains(checkpoints, rows[i].Step) {
				if c.Checkpoint, err = src.Checkpoint(rows[i].Step); err != nil {
					return err
				}
			}
			commits = append(commits, c)
		}
		if err := dst.Write(commits...); err != nil {
			return err
		}
	}
	if err := dst.Write(&store.Commit{Changes: store.AllChanges(st.Graph), PromptVerbs: st.PromptVerbs}); err != nil {
		return err
	}
	return store.CopyRunnerTables(src, dst, step)
}

// ForkSQLite forks a save file into a new self-contained save file at out,
// recording where it branched off and an optional note.
func ForkSQLite(db string, load Loader, step uint64, out, note string, opts store.SQLiteOptions) (err error) {
	from := opts
	from.ReadOnly = true
	src, err := store.OpenSQLite(db, from)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	meta, err := src.Meta()
	if err != nil {
		return err
	}
	dst, err := store.CreateSQLite(out, store.Meta{WorldSeed: meta.WorldSeed, ParentRunID: meta.RunID, ForkStep: &step, ForkNote: note}, opts)
	if err != nil {
		return err
	}
	err = errors.Join(Fork(src, load, step, dst), dst.Close())
	if err != nil {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			os.Remove(out + suffix)
		}
	}
	return err
}
