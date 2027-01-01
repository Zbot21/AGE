package archive

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// ViewStatus says how well it is proven what an actor saw before it acted.
type ViewStatus string

const (
	// ViewReconstructed: rebuilding the world and applying the rules again gives the
	// very view whose hash is in the input log.
	ViewReconstructed ViewStatus = "verified_reconstructed"
	// ViewRecorded: the view that the save file keeps has that hash.
	ViewRecorded ViewStatus = "verified_recorded"
	// ViewNotReproduced: the view was rebuilt for every order of events that the log
	// allows, up to a limit, and none has that hash. That is no proof of tampering.
	ViewNotReproduced ViewStatus = "not_reproduced"
	// ViewUnverifiable: there is nothing to compare with, or the rules cannot be run
	// as they ran then.
	ViewUnverifiable ViewStatus = "unverifiable"
	// ViewMismatch: the save file contradicts itself, as a stored view does not have
	// the hash stored with it.
	ViewMismatch ViewStatus = "mismatch"
)

// VerifyView checks the view that an action was based on. With reconstruct the
// world is rebuilt and only that counts; otherwise only what --record-views kept
// does. A contradiction in what was kept is a mismatch either way.
func (r *Reader) VerifyView(a *store.InputRow, reconstruct bool) (ViewStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	stored, _, sound, err := r.storedView(a.BasisStep, a.ActorID)
	if err != nil {
		return "", err
	}
	if !sound {
		return ViewMismatch, nil
	}
	if len(a.ObservedViewHash) == 0 {
		return ViewUnverifiable, nil
	}
	if reconstruct {
		return r.reconstruct(a)
	}
	if stored != nil && bytes.Equal(stored, a.ObservedViewHash) {
		return ViewRecorded, nil
	}
	return ViewUnverifiable, nil
}

var zstdDecoder = sync.OnceValues(func() (*zstd.Decoder, error) { return zstd.NewReader(nil, zstd.WithDecoderConcurrency(1)) })

// storedView returns the view kept for a step and actor with its hash, or nil, and
// whether the view really has that hash.
func (r *Reader) storedView(step uint64, actorID string) (hash, body []byte, sound bool, err error) {
	if has, err := r.hasTable("actor_views"); err != nil || !has {
		return nil, nil, true, err
	}
	var packed []byte
	err = r.db.QueryRow(`SELECT view_hash, snapshot_zstd FROM actor_views WHERE step = ? AND actor_id = ?`, int64(clamp(step)), actorID).Scan(&hash, &packed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, true, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	dec, err := zstdDecoder()
	if err != nil {
		return nil, nil, false, err
	}
	if body, err = dec.DecodeAll(packed, nil); err != nil {
		return hash, nil, false, nil
	}
	sum := sha256.Sum256(body)
	return hash, body, bytes.Equal(sum[:], hash), nil
}

// What bounds the search for a view: how many of the moments between two steps
// are tried for one action, at either end of those it could have seen.
const momentsTried = 128

// reconstruct tells whether the view of an action can be had again.
func (r *Reader) reconstruct(a *store.InputRow) (ViewStatus, error) {
	last, err := r.b.LastStep()
	if err != nil {
		return "", err
	}
	if a.BasisStep > last.Step {
		return ViewNotReproduced, nil
	}
	if a.ArrivalSeq > r.log.through { // an interval at hand may lack what came before it
		if err := r.follow(); err != nil {
			return "", err
		}
	}
	iv, err := r.interval(a.BasisStep)
	if errors.Is(err, ErrVersion) {
		return ViewUnverifiable, nil
	}
	if err != nil {
		return "", err
	}
	v, missing := iv.search(a)
	switch {
	case v != nil:
		return ViewReconstructed, nil
	case missing:
		return ViewUnverifiable, nil
	}
	return ViewNotReproduced, nil
}

// search looks for the moment at which the actor was served the view it based an
// action on. While step S was the last one, the engine was in the state after S with
// the inputs that had arrived by then: always the first few, in order of arrival, of
// those that the log has for step S+1. So there is no need to try other combinations.
// missing says that the rules cannot be run as they ran then.
func (iv *interval) search(a *store.InputRow) (found *engine.ServedView, missing bool) {
	n := 0 // inputs that arrived before the action
	for n < len(iv.inputs) && iv.inputs[n].ArrivalSeq < a.ArrivalSeq {
		n++
	}
	seen := map[string]bool{}
	for i := 0; i <= n; i++ {
		if i == momentsTried && n-i >= momentsTried {
			i = n - momentsTried + 1
		}
		v, hash, err := iv.moment(i).viewOf(a.ActorID, seen)
		switch {
		case errors.Is(err, ErrVersion):
			missing = true
		case err != nil: // the rules fail here, so nobody was served this
		case hash != nil && bytes.Equal(hash, a.ObservedViewHash):
			return v, false
		}
	}
	return nil, missing
}

// ActorView is what an actor was shown after a step.
type ActorView struct {
	engine.ServedView
	Role string // at that step
	// Status is ViewRecorded for a view from the save file and ViewReconstructed for
	// one made again from the rules.
	Status ViewStatus
	// Proven says that the view has the hash of the one that the actor looked at.
	Proven bool
	// Damaged says that the save file has a view for this step, which was not used as
	// it does not have the hash stored with it.
	Damaged bool
}

// ServedView returns what an actor was shown, or would have been, while a step was
// the last one, with the role that it had then. The view that --record-views kept
// goes first. Without that the rules are applied again: to the moment at which the
// actor looked, if it then acted on what it saw, else to the start of that time.
func (r *Reader) ServedView(step uint64, actorID string) (*ActorView, error) {
	role, err := r.ActorRoleAt(step, actorID)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := &ActorView{Role: role}
	_, body, sound, err := r.storedView(step, actorID)
	if err != nil {
		return nil, err
	}
	if out.Damaged = !sound; sound && body != nil {
		out.Status, out.Proven = ViewRecorded, true
		return out, json.Unmarshal(body, &out.ServedView)
	}
	if err := r.follow(); err != nil {
		return nil, err
	}
	iv, err := r.interval(step)
	if err != nil {
		return nil, err
	}
	out.Status = ViewReconstructed
	for i := range iv.inputs {
		if a := &iv.inputs[i]; a.ActorID == actorID && isAction(a) && a.BasisStep == step && len(a.ObservedViewHash) > 0 {
			if v, _ := iv.search(a); v != nil {
				out.ServedView, out.Proven = *v, true
				return out, nil
			}
			break
		}
	}
	v, _, err := iv.moment(0).viewOf(actorID, map[string]bool{})
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, fmt.Errorf("%w: %q at step %d", ErrNoActor, actorID, step)
	}
	out.ServedView = *v
	return out, nil
}

// Awaited is an actor that the gate lets act.
type Awaited struct {
	abi.AwaitedActor
	Submitted bool // an action of this actor is waiting to be run
}

// GateNow returns what the gate decides after a step, and whom it waits for. While the
// step is the last one that takes in all that has arrived since. For an earlier step,
// where all of it let the next one start, it is as the step was committed, and
// Submitted tells who acted before the next one.
func (r *Reader) GateNow(step uint64) (abi.GateDecision, []Awaited, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	last, err := r.b.LastStep()
	if err != nil {
		return abi.GateDecision{}, nil, err
	}
	if step > last.Step {
		return abi.GateDecision{}, nil, notYet(step, last.Step)
	}
	if err := r.follow(); err != nil {
		return abi.GateDecision{}, nil, err
	}
	iv, err := r.interval(step)
	if err != nil {
		return abi.GateDecision{}, nil, err
	}
	m := iv.moment(len(iv.inputs))
	acting := m.acting
	if step < last.Step {
		m = iv.moment(0)
	}
	out := make([]Awaited, len(m.gate.AwaitedActors))
	for i, a := range m.gate.AwaitedActors {
		out[i] = Awaited{a, slices.Contains(acting, a.ActorID)}
	}
	return m.gate, out, m.err
}

// interval is the time from the commit of one step to that of the next.
type interval struct {
	r         *Reader
	st        *store.State
	pending   []store.InputRow // waiting at the start
	inputs    []store.InputRow // that arrived in it
	connected []string         // at the start
	version   int              // likewise
	moments   map[int]*moment
}

const intervalsKept = 2

// forget drops the interval that holds a state which has left the cache, so that
// the budget bounds these as well.
func (r *Reader) forget(st *store.State) {
	r.between = slices.DeleteFunc(r.between, func(iv *interval) bool { return iv.st == st })
}

func (r *Reader) interval(step uint64) (*interval, error) {
	for i, iv := range r.between {
		if iv.st.Row.Step == step {
			r.between[0], r.between[i] = r.between[i], r.between[0]
			return iv, nil
		}
	}
	if len(r.between) >= intervalsKept {
		r.between[intervalsKept-1] = nil
		r.between = r.between[:intervalsKept-1]
	}
	st, err := r.state(step)
	if err != nil {
		return nil, err
	}
	if err := r.follow(); err != nil {
		return nil, err
	}
	iv := &interval{r: r, st: st, version: r.versionAt(step), connected: r.log.connectedAt(step), moments: map[int]*moment{}}
	if iv.pending, err = r.pendingAt(step); err != nil {
		return nil, err
	}
	if iv.inputs, err = r.inputsOf(step + 1); err != nil {
		return nil, err
	}
	r.between = slices.Insert(r.between, 0, iv)
	return iv, nil
}

// moment is what the engine knew at some time in an interval.
type moment struct {
	iv        *interval
	version   int
	connected []string
	acting    []string // actors whose action is waiting
	gate      abi.GateDecision
	err       error // of the gate
}

// moment returns the one after the first n inputs. It does again what their
// admission did.
func (iv *interval) moment(n int) *moment {
	if m := iv.moments[n]; m != nil {
		return m
	}
	m := &moment{iv: iv, version: iv.version, connected: iv.connected}
	iv.moments[n] = m
	var waiting []*store.InputRow
	var controls []abi.ControlInput
	of := map[string]int{} // index in waiting by actor, who has one action at most
	queue := func(in *store.InputRow) {
		switch {
		case isAction(in):
			if in.Status == store.StatusRejected && !strings.Contains(string(in.Result), `"code":"rule_rejected"`) {
				return // refused at admission, not when it ran
			}
			if i, ok := of[in.ActorID]; ok {
				waiting[i] = nil
			}
			of[in.ActorID] = len(waiting)
			waiting = append(waiting, in)
		case isUpgrade(in):
			m.version++
		case in.Status != store.StatusRejected:
			controls = append(controls, abi.ControlInput{ControlID: in.RequestID, Kind: in.Verb, ActorID: in.ActorID, Payload: in.Args})
			if in.Kind == store.KindConnection {
				m.connected = connect(m.connected, in.ActorID, in.Verb == "connect")
			}
		}
	}
	for i := range iv.pending { // iv.connected already counts these
		queue(&iv.pending[i])
	}
	for i := range iv.inputs[:n] {
		queue(&iv.inputs[i])
	}
	pending := make([]abi.ActionRequest, 0, len(waiting))
	for _, in := range waiting {
		if in != nil {
			pending, m.acting = append(pending, request(in)), append(m.acting, in.ActorID)
		}
	}
	if m.version >= len(iv.r.versions) {
		m.err = errors.New("archive: a cartridge upgrade has no cartridge_versions row")
		return m
	}
	var cart engine.Cartridge
	if cart, m.err = iv.r.runnable(m.version); m.err == nil {
		m.gate, m.err = guard(func() (abi.GateDecision, error) { return cart.Runtime.CheckGate(m.world(), pending, controls) })
	}
	return m
}

func (m *moment) world() *world {
	return &world{ov: store.NewOverlay(m.iv.st.Graph), row: m.iv.st.Row, connected: m.connected}
}

// viewOf returns the view that an actor would have been served and its hash, or nil
// if it is the same as in another moment, which is noted in seen.
func (m *moment) viewOf(actorID string, seen map[string]bool) (*engine.ServedView, []byte, error) {
	if m.err != nil {
		return nil, nil, m.err
	}
	gate, w := m.gate, m.world()
	actor, ok := w.GetActor(actorID)
	if !ok {
		return nil, nil, nil
	}
	// All that a view depends on besides the state. What is awaited of others does
	// not show in it.
	verbs := "-"
	if i := slices.IndexFunc(gate.AwaitedActors, func(a abi.AwaitedActor) bool { return a.ActorID == actorID }); i >= 0 {
		verbs = fmt.Sprintf("%q", gate.AwaitedActors[i].AllowedVerbs)
	}
	key := fmt.Sprintf("%d %s %s %q", m.version, gate.Status, verbs, m.connected)
	if seen[key] {
		return nil, nil, nil
	}
	seen[key] = true
	cart, err := m.iv.r.runnable(m.version)
	if err != nil {
		return nil, nil, err
	}
	v, hash, err := engine.ReconstructServedView(cart.Runtime, w, gate, actorID, actor.Role)
	if err != nil {
		return nil, nil, err
	}
	return &v, hash[:], nil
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

// world is a past world as the engine showed it to cartridge code.
type world struct {
	ov        *store.Overlay // never written to
	row       store.StepRow
	connected []string
}

var _ abi.WorldReadOnly = (*world)(nil)

func (w *world) Step() uint64                                { return w.row.Step }
func (w *world) Time() uint64                                { return w.row.Time }
func (w *world) StepKind() string                            { return w.row.StepKind }
func (w *world) GetEntity(id string) (*abi.Entity, bool)     { return w.ov.GetEntity(id) }
func (w *world) GetActor(id string) (*abi.ActorRecord, bool) { return w.ov.GetActor(id) }
func (w *world) EntitiesByKind(kind string) []*abi.Entity    { return w.ov.EntitiesByKind(kind) }
func (w *world) EntitiesByTag(tag string) []*abi.Entity      { return w.ov.EntitiesByTag(tag) }
func (w *world) OutEdges(fromID, relType string) []abi.Relation {
	return w.ov.OutEdges(fromID, relType)
}
func (w *world) InEdges(toID, relType string) []abi.Relation { return w.ov.InEdges(toID, relType) }
func (w *world) Actors() []abi.ActorRecord                   { return w.ov.Actors() }
func (w *world) ConnectedActors() []string                   { return slices.Clone(w.connected) }
func (w *world) NextScheduledTime() (uint64, bool)           { return w.ov.NextScheduledTime() }
func (w *world) ScheduledEvents() []abi.ScheduledEvent       { return w.ov.ScheduledEvents() }
func (w *world) Genesis() bool                               { return false }
