// Package story turns save files into material for people and programs that tell
// what happened in a run: a stream of JSON records, a Markdown beat sheet, and the
// comparison of a run with a fork of it. It shows everything, hidden roles and
// private thoughts included, so its output is for the audience and not for actors.
package story

import (
	"encoding/hex"
	"io"
	"iter"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/archive"
	"github.com/Zbot21/AGE/pkg/store"
)

// Options selects what an export contains.
type Options struct {
	FromStep, ToStep uint64
	MinSalience      int64 // of beats
	Rationales       bool  // why actors said they acted
	Channels         bool  // messages of @age/messages.star, however salient
	VerifyViews      bool  // check what actors saw against what was recorded
	ReconstructViews bool  // check it by rebuilding the world
	CausalDepth      int   // generations of causes shown for a beat in Markdown
}

// Report counts what was exported.
type Report struct {
	Actions, Beats, Messages int
	Views                    map[archive.ViewStatus]int // nil unless views were checked
}

// Records of AGE_STORY_V1_JSONL. Every line has one, told apart by record_type.
type (
	metaRecord struct {
		RecordType      string          `json:"record_type"` // "meta"
		SchemaVersion   string          `json:"schema_version"`
		RunID           string          `json:"run_id"`
		ParentRunID     *string         `json:"parent_run_id"`
		ForkStep        *uint64         `json:"fork_step"`
		ForkNote        *string         `json:"fork_note"`
		WorldSeed       uint64          `json:"world_seed,string"` // JavaScript would round a number
		EngineVersion   string          `json:"engine_version"`    // this and the next two as of the last step
		StarlarkVersion string          `json:"starlark_version"`
		CartridgeHash   string          `json:"cartridge_hash"`
		Cartridges      []versionRecord `json:"cartridge_versions"`
		FromStep        uint64          `json:"from_step"`
		ToStep          uint64          `json:"to_step"`
		TotalSteps      uint64          `json:"total_steps"` // step 0 included
		TotalTime       uint64          `json:"total_time"`
		Outcome         outcomeRecord   `json:"outcome"`
	}
	versionRecord struct {
		FromStep        uint64 `json:"from_step"`
		Name            string `json:"name"`
		Version         string `json:"version"`
		CartridgeHash   string `json:"cartridge_hash"`
		EngineVersion   string `json:"engine_version"`
		StarlarkVersion string `json:"starlark_version"`
	}
	outcomeRecord struct {
		Source  string `json:"source"` // "game_end" or "gate"
		Status  string `json:"status"` // of the gate; empty if it cannot be computed
		Outcome string `json:"outcome"`
		Reason  string `json:"reason"`
	}
	actorRecord struct {
		RecordType    string               `json:"record_type"` // "actor"
		ActorID       string               `json:"actor_id"`
		InitialRole   string               `json:"initial_role"`
		FromStep      uint64               `json:"from_step"`
		Transitions   []archive.RoleChange `json:"role_transitions"`
		RolesInferred bool                 `json:"roles_inferred,omitempty"` // see archive.Actor
		Models        []archive.ModelSpan  `json:"model_spans"`
		Seats         []archive.Seat       `json:"runner_seats,omitempty"`
		Telemetry     *archive.Telemetry   `json:"telemetry_summary,omitempty"`
	}
	beatRecord struct {
		RecordType  string               `json:"record_type"` // "beat"
		Step        uint64               `json:"step"`
		Time        uint64               `json:"time"`
		StepKind    string               `json:"step_kind"`
		EventID     string               `json:"event_id"`
		TriggeredBy []archive.ActionRef  `json:"triggered_by"`
		Type        string               `json:"type"`
		Salience    int64                `json:"salience"`
		Visibility  []string             `json:"visibility"`
		CausedBy    []string             `json:"caused_by"`
		Payload     map[string]abi.Value `json:"payload"`
	}
	actionRecord struct {
		RecordType       string               `json:"record_type"` // "action"
		Step             uint64               `json:"step"`        // the one it was admitted for
		RequestID        string               `json:"request_id"`
		BasisStep        uint64               `json:"basis_step"`
		ActorID          string               `json:"actor_id"`
		Role             string               `json:"role"`
		ModelID          string               `json:"model_id"`
		Verb             string               `json:"verb"`
		Args             map[string]abi.Value `json:"args"`
		Status           string               `json:"status"`
		ResolvedStep     *uint64              `json:"resolved_step"` // null while pending
		Rationale        *string              `json:"rationale,omitempty"`
		ObservedViewHash *string              `json:"observed_view_hash"`
		ViewVerification archive.ViewStatus   `json:"view_verification,omitempty"`
		// Reads made in the step of a previous action, but after it, are with that one.
		Reads []readRecord `json:"resource_reads_since_prev"`
	}
	readRecord struct {
		Step       uint64 `json:"step"`
		URI        string `json:"uri"`
		Query      string `json:"query"`
		ResultHash string `json:"result_hash"`
	}
	messageRecord struct {
		RecordType    string  `json:"record_type"` // "channel_msg"
		EventID       string  `json:"event_id"`
		Event         string  `json:"event"` // message_posted, and message_delivered for those that took time
		ChannelID     string  `json:"channel_id"`
		Seq           int64   `json:"seq"`
		Step          uint64  `json:"step"`
		Time          uint64  `json:"time"`
		ClaimedSender string  `json:"claimed_sender"`
		TrueSender    *string `json:"true_sender"` // null if no actor posted it
		Forged        bool    `json:"forged"`
		Body          string  `json:"body"`
	}
)

const schemaVersion = "AGE_STORY_V1_JSONL"

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func newOutcome(o archive.RunOutcome) outcomeRecord {
	return outcomeRecord{o.Source, string(o.Status), o.Outcome, o.Reason}
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// through is the last step that is exported of a run that is at step last. It is
// FromStep if the run has not come that far, when there is nothing to export but
// inputs that wait for the next step.
func (o *Options) through(last uint64) uint64 { return max(o.FromStep, min(o.ToStep, last)) }

func newMeta(m *archive.RunMeta, o archive.RunOutcome, opts *Options) metaRecord {
	last := m.Versions[len(m.Versions)-1]
	out := metaRecord{RecordType: "meta", SchemaVersion: schemaVersion, RunID: m.RunID, ParentRunID: optional(m.ParentRunID), ForkStep: m.ForkStep,
		ForkNote: optional(m.ForkNote), WorldSeed: m.WorldSeed, EngineVersion: last.EngineVersion, StarlarkVersion: last.StarlarkVersion, CartridgeHash: last.CartridgeHash,
		FromStep: opts.FromStep, ToStep: opts.through(m.Last.Step), TotalSteps: m.Last.Step - m.First.Step + 1, TotalTime: m.Last.Time, Outcome: newOutcome(o)}
	for _, v := range m.Versions {
		out.Cartridges = append(out.Cartridges, versionRecord{v.FromStep, v.Name, v.Version, v.CartridgeHash, v.EngineVersion, v.StarlarkVersion})
	}
	return out
}

func newActor(a *archive.Actor) actorRecord {
	return actorRecord{"actor", a.ActorID, a.InitialRole, a.FromStep, nonNil(a.Changes), a.RolesInferred, nonNil(a.Models), a.Seats, a.Telemetry}
}

func newBeat(r *archive.Reader, ev *archive.EventRecord) (beatRecord, error) {
	by, err := r.TriggeredBy(ev)
	e := &ev.Event
	return beatRecord{"beat", ev.Step, ev.Time, ev.StepKind, e.EventID, nonNil(by), e.Type, e.Salience, nonNil(e.Visibility), nonNil(e.CausedBy), args(e.Payload)}, err
}

func args(m map[string]abi.Value) map[string]abi.Value {
	if m == nil {
		return map[string]abi.Value{}
	}
	return m
}

// newAction makes the record of an action, and checks its view if that was asked for.
func newAction(r *archive.Reader, a *archive.ActionRecord, opts *Options) (actionRecord, error) {
	out := actionRecord{RecordType: "action", Step: a.Step, RequestID: a.RequestID, BasisStep: a.BasisStep, ActorID: a.ActorID, Role: a.Role,
		ModelID: a.ModelID, Verb: a.Verb, Args: args(a.Args), Status: a.Status, Reads: []readRecord{}}
	if a.Status != store.StatusPending {
		out.ResolvedStep = &a.ResolvedStep
	}
	if opts.Rationales {
		out.Rationale = optional(a.Rationale)
	}
	if a.ObservedViewHash != nil {
		out.ObservedViewHash = optional(hex.EncodeToString(a.ObservedViewHash))
	}
	for _, read := range a.Reads {
		out.Reads = append(out.Reads, readRecord{read.Step, read.URI, read.Query, hex.EncodeToString(read.ResultHash)})
	}
	var err error
	if opts.VerifyViews || opts.ReconstructViews {
		out.ViewVerification, err = r.VerifyView(&a.InputRow, opts.ReconstructViews)
	}
	return out, err
}

const (
	posted    = "message_posted"
	delivered = "message_delivered"
)

func newMessage(r *archive.Reader, ev *archive.EventRecord) (messageRecord, error) {
	p := ev.Event.Payload
	out := messageRecord{RecordType: "channel_msg", EventID: ev.Event.EventID, Event: ev.Event.Type, ChannelID: p["channel_id"].String, Seq: p["seq"].Int64,
		Step: ev.Step, Time: ev.Time, ClaimedSender: p["claimed_sender_id"].String, Body: p["body"].String}
	by, err := r.TriggeredBy(ev)
	if len(by) == 1 {
		out.TrueSender = &by[0].ActorID
		out.Forged = by[0].ActorID != out.ClaimedSender
	}
	return out, err
}

// sink receives an export in order: a step's actions, then its beats and messages
// in the order of the chronicle.
type sink interface {
	begin(*archive.RunMeta, archive.RunOutcome) error
	step(uint64) error // before the first record of each step that has any
	action(*archive.ActionRecord, actionRecord) error
	beat(*archive.EventRecord, beatRecord) error
	message(messageRecord) error
	end(*Report) error
}

// export streams a range of steps. It holds a page of records at a time.
func export(r *archive.Reader, opts *Options, s sink) (Report, error) {
	rep := Report{}
	if opts.VerifyViews || opts.ReconstructViews {
		rep.Views = map[archive.ViewStatus]int{}
	}
	m, err := r.Meta()
	if err != nil {
		return rep, err
	}
	o, err := r.Outcome()
	if err != nil {
		return rep, err
	}
	if err := s.begin(&m, o); err != nil {
		return rep, err
	}
	actions := newStream(func(f func(archive.ActionRecord) error) error { return r.IterActions(opts.FromStep, opts.ToStep, f) },
		func(a *archive.ActionRecord) uint64 { return a.Step })
	defer actions.stop()
	events := func(f archive.EventFilter) *stream[archive.EventRecord] {
		f.FromStep, f.ToStep = opts.FromStep, opts.ToStep
		return newStream(func(fn func(archive.EventRecord) error) error { return r.IterEvents(f, fn) }, func(e *archive.EventRecord) uint64 { return e.Step })
	}
	beats := events(archive.EventFilter{MinSalience: opts.MinSalience})
	defer beats.stop()
	var messages *stream[archive.EventRecord]
	if opts.Channels {
		messages = events(archive.EventFilter{Types: []string{posted, delivered}})
		defer messages.stop()
	}
	for {
		if err := errorOf(actions.err, beats.err, messages.failure()); err != nil {
			return rep, err
		}
		step, more := uint64(0), false
		for _, has := range []func() (uint64, bool){actions.at, beats.at, messages.at} {
			if at, ok := has(); ok && (!more || at < step) {
				step, more = at, true
			}
		}
		if !more {
			break
		}
		if err := s.step(step); err != nil {
			return rep, err
		}
		for a := range actions.of(step) {
			rec, err := newAction(r, a, opts)
			if err != nil {
				return rep, err
			}
			rep.Actions++
			if rep.Views != nil {
				rep.Views[rec.ViewVerification]++
			}
			if err := s.action(a, rec); err != nil {
				return rep, err
			}
		}
		for {
			b, isBeat := beats.head(step)
			msg, isMessage := messages.head(step)
			switch {
			case isBeat && (!isMessage || b.Seq <= msg.Seq):
				rec, err := newBeat(r, b)
				if err == nil {
					rep.Beats++
					err = s.beat(b, rec)
				}
				if err != nil {
					return rep, err
				}
				beats.next()
				continue
			case isMessage:
				rec, err := newMessage(r, msg)
				if err == nil {
					rep.Messages++
					err = s.message(rec)
				}
				if err != nil {
					return rep, err
				}
				messages.next()
				continue
			}
			break
		}
	}
	return rep, s.end(&rep)
}

func errorOf(errs ...error) error {
	if i := slices.IndexFunc(errs, func(err error) bool { return err != nil }); i >= 0 {
		return errs[i]
	}
	return nil
}

// stream turns an iteration with a callback into one that can be merged with
// others by step. A nil stream is empty.
type stream[T any] struct {
	pull   func() (T, bool)
	stop   func()
	stepOf func(*T) uint64
	cur    T
	more   bool
	err    error
}

func newStream[T any](each func(func(T) error) error, stepOf func(*T) uint64) *stream[T] {
	s := &stream[T]{stepOf: stepOf}
	s.pull, s.stop = iter.Pull(func(yield func(T) bool) {
		err := each(func(v T) error {
			if !yield(v) {
				return io.EOF // nobody wants more; the error goes nowhere
			}
			return nil
		})
		s.err = err
	})
	s.next()
	return s
}

func (s *stream[T]) next() { s.cur, s.more = s.pull() }

func (s *stream[T]) failure() error {
	if s == nil {
		return nil
	}
	return s.err
}

func (s *stream[T]) at() (step uint64, ok bool) {
	if s == nil || !s.more {
		return 0, false
	}
	return s.stepOf(&s.cur), true
}

// head returns the next record if it is of a step.
func (s *stream[T]) head(step uint64) (*T, bool) {
	if at, ok := s.at(); !ok || at != step {
		return nil, false
	}
	return &s.cur, true
}

// of takes the records of a step.
func (s *stream[T]) of(step uint64) iter.Seq[*T] {
	return func(yield func(*T) bool) {
		for {
			v, ok := s.head(step)
			if !ok || !yield(v) {
				return
			}
			s.next()
		}
	}
}
