package host

import (
	"errors"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// SeatStatus is the host-authoritative turn status of an actor at the current prompt step.
type SeatStatus string

const (
	SeatIdle      SeatStatus = "idle"
	SeatMissing   SeatStatus = "missing"
	SeatPending   SeatStatus = "pending"
	SeatCommitted SeatStatus = "committed"
)

// SeatTurnStatus describes an actor's authoritative turn status at the current step.
type SeatTurnStatus struct {
	Step           uint64
	PromptStep     uint64
	Status         SeatStatus
	Awaited        bool
	AllowedVerbs   []string
	Ended          bool
	LastActionStep uint64
}

// AssignmentKind selects how the host drives a dynamically assigned seat.
type AssignmentKind string

const (
	AssignNone     AssignmentKind = ""
	AssignRemote   AssignmentKind = "remote"   // in-process API or harness runner over MCP
	AssignBot      AssignmentKind = "bot"      // cartridge bot (bot:<name>)
	AssignExternal AssignmentKind = "external" // external human/Studio client with minted token
)

// SeatAssignment is returned by Options.OnAssign to bind a driver and canonical
// model_id to an actor before its first turn.
type SeatAssignment struct {
	Kind    AssignmentKind
	Bot     string // cartridge bot name when Kind == AssignBot
	Token   string // bearer token; if empty for Remote/External, host mints one
	ModelID string // canonical model_id bound immediately on the host
}

// AssignedSeat delivers the resolved assignment and minted token to Options.OnSeated.
type AssignedSeat struct {
	Actor      abi.ActorRecord
	Assignment SeatAssignment
	Token      string
}

// SeatStatus returns the host-authoritative turn status of actorID at the current step.
func (h *Host) SeatStatus(actorID string) (SeatTurnStatus, error) {
	st, err := h.e.SeatState(actorID)
	if err != nil {
		return SeatTurnStatus{}, err
	}
	status := SeatIdle
	switch {
	case st.Ended:
		status = SeatCommitted
	case st.Pending:
		status = SeatPending
	case st.Awaited && len(st.AllowedVerbs) > 0:
		status = SeatMissing
	default:
		status = SeatIdle
	}
	return SeatTurnStatus{
		Step:           st.Step,
		PromptStep:     st.PromptStep,
		Status:         status,
		Awaited:        st.Awaited,
		AllowedVerbs:   st.AllowedVerbs,
		Ended:          st.Ended,
		LastActionStep: st.LastActionStep,
	}, nil
}

// SeatStatusForStep reports whether actorID's turn starting at basisStep is still
// missing, pending, committed/settled, or idle (not awaited / no legal verbs).
func (h *Host) SeatStatusForStep(actorID string, basisStep uint64) (SeatStatus, error) {
	st, err := h.e.SeatState(actorID)
	if err != nil {
		return "", err
	}
	switch {
	case st.Ended:
		return SeatCommitted, nil
	case st.LastActionStep > basisStep:
		return SeatCommitted, nil
	case st.Pending:
		return SeatPending, nil
	case st.PromptStep > basisStep:
		return SeatCommitted, nil
	case !st.Awaited || len(st.AllowedVerbs) == 0:
		return SeatIdle, nil
	default:
		return SeatMissing, nil
	}
}

// ArmSingleActionTurn enables a one-action turn gate for actorID so a single
// harness subprocess invocation can submit at most one accepted action while
// still being given time to exit cleanly and flush its usage and notebook.
func (h *Host) ArmSingleActionTurn(actorID string) {
	h.mu.Lock()
	h.turnGates[actorID] = &turnGateState{armed: true}
	h.mu.Unlock()
}

// DisarmSingleActionTurn removes the one-action turn gate for actorID.
func (h *Host) DisarmSingleActionTurn(actorID string) {
	h.mu.Lock()
	delete(h.turnGates, actorID)
	h.mu.Unlock()
}

// MissingActors returns sorted actor IDs currently awaited with non-empty
// allowed verbs and no pending action.
func (h *Host) MissingActors() ([]string, error) {
	return h.e.MissingActors()
}

// LastStep returns the engine's latest committed step row.
func (h *Host) LastStep() store.StepRow {
	return h.e.Last()
}

// AllActors returns all actor records currently known to the engine.
func (h *Host) AllActors() []abi.ActorRecord {
	return h.e.Actors()
}

// Activity returns a channel signaled whenever an action is submitted, a step
// commits, or a control executes. Callers use it to re-evaluate barriers without polling.
func (h *Host) Activity() <-chan struct{} {
	return h.activity
}

func (h *Host) notifyActivity() {
	select {
	case h.activity <- struct{}{}:
	default:
	}
}

// ForceAdvanceStep is the internal orchestrator control handle: it submits a
// force_advance_step control without requiring an external dm seat and attempts
// to run one step. advanced is true iff the engine's step number increased.
func (h *Host) ForceAdvanceStep(controlID string) (advanced bool, before, after uint64, err error) {
	if h.ctx.Err() != nil {
		return false, 0, 0, stopped()
	}
	before = h.e.Last().Step
	_, err = h.e.ControlAndRun(abi.ControlInput{
		ControlID: controlID,
		Kind:      "force_advance_step",
		ActorID:   "",
	}, "orchestrator")
	after = h.e.Last().Step
	if errors.Is(err, engine.ErrEnded) {
		return after > before, before, after, engine.ErrEnded
	}
	if err != nil {
		return false, before, after, err
	}
	h.Kick()
	h.notifyActivity()
	return after > before, before, after, nil
}

// Flush flushes all pending engine commits to durable storage.
func (h *Host) Flush() error {
	return h.e.Flush()
}

// RecordTelemetry appends one telemetry row through the single SQLite writer.
func (h *Host) RecordTelemetry(row store.RunnerTelemetryRow) error {
	return h.e.RecordRunnerCommit(store.RunnerCommit{Telemetry: []store.RunnerTelemetryRow{row}})
}

// SaveNotebook writes one step-indexed seat notebook entry through the single SQLite writer.
func (h *Host) SaveNotebook(row store.SeatNotebookRow) error {
	return h.e.RecordRunnerCommit(store.RunnerCommit{Notebooks: []store.SeatNotebookRow{row}})
}

// RecordRunnerSeat writes one resolved seat configuration row through the single SQLite writer.
func (h *Host) RecordRunnerSeat(row store.RunnerSeatRow) error {
	return h.e.RecordRunnerCommit(store.RunnerCommit{Seats: []store.RunnerSeatRow{row}})
}

// LatestNotebookAtOrBefore reads the latest stored notebook for actorID with
// step <= maxStep through the single SQLite owner.
func (h *Host) LatestNotebookAtOrBefore(actorID string, maxStep uint64) (string, uint64, bool, error) {
	var row store.SeatNotebookRow
	var ok bool
	err := h.e.ReadRunner(func(rs store.RunnerStore) error {
		var rerr error
		row, ok, rerr = rs.LatestSeatNotebookAtOrBefore(actorID, maxStep)
		return rerr
	})
	return row.Content, row.Step, ok, err
}

// LatestNotebook reads the latest stored notebook for actorID through the single SQLite owner.
func (h *Host) LatestNotebook(actorID string) (string, uint64, bool, error) {
	var row store.SeatNotebookRow
	var ok bool
	err := h.e.ReadRunner(func(rs store.RunnerStore) error {
		var rerr error
		row, ok, rerr = rs.LatestSeatNotebook(actorID)
		return rerr
	})
	return row.Content, row.Step, ok, err
}

// ResumeChronicleSeq returns the actor-local chronicle sequence cursor through
// the basis_step of actorID's last logged action (if any), so a resumed seat
// skips history it already observed while still seeing the result of its last move.
func (h *Host) ResumeChronicleSeq(actorID string) (uint64, bool, error) {
	return h.e.ResumeChronicleSeq(actorID)
}

// TotalTelemetryCostMicroUSD returns total recorded micro-USD cost through the single SQLite owner.
func (h *Host) TotalTelemetryCostMicroUSD() (int64, error) {
	var total int64
	err := h.e.ReadRunner(func(rs store.RunnerStore) error {
		var rerr error
		total, rerr = rs.TotalTelemetryCostMicroUSD()
		return rerr
	})
	return total, err
}

// connectDynamicBot ensures a dynamically assigned cartridge bot is connected
// in the input log (required for cartridges like scarred_world whose gate waits
// for spawned actors to appear in world.connected_actors()).
func (h *Host) connectDynamicBot(actorID, bot string) error {
	if slices.Contains(h.e.Connected(), actorID) {
		return nil
	}
	_, err := h.e.Connect(actorID, "bot:"+bot, "")
	if err == nil {
		h.Kick()
	}
	return err
}

func (h *Host) disconnectDynamicBot(actorID, bot string) error {
	if !slices.Contains(h.e.Connected(), actorID) {
		return nil
	}
	_, err := h.e.Control(abi.ControlInput{
		Kind:    "disconnect",
		ActorID: actorID,
		Payload: map[string]abi.Value{"driver": abi.Str("bot:" + bot)},
	})
	return err
}
