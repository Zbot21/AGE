package store

import (
	"errors"
	"fmt"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
)

// Mem is the --memory-only backend: it keeps the logs in RAM so a run can still
// be verified and forked, and never touches SQLite.
type Mem struct {
	meta        Meta
	versions    []CartridgeVersion
	steps       []StepRow // index == step
	inputs      []InputRow
	byArrival   map[uint64]int
	byRequest   map[[2]string]int
	audit       []AuditRow
	events      []EventRow
	checkpoints []Checkpoint
}

// NewMem returns an empty in-memory backend.
func NewMem(meta Meta) *Mem {
	return &Mem{meta: meta.identified(), byArrival: map[uint64]int{}, byRequest: map[[2]string]int{}}
}

func (m *Mem) Meta() (Meta, error)                   { return m.meta, nil }
func (m *Mem) Versions() ([]CartridgeVersion, error) { return slices.Clone(m.versions), nil }
func (m *Mem) Close() error                          { return nil }

func (m *Mem) LastStep() (StepRow, error) {
	if len(m.steps) == 0 {
		return StepRow{}, ErrNoSteps
	}
	return m.steps[len(m.steps)-1], nil
}

func (m *Mem) Steps(from, to uint64) ([]StepRow, error) {
	n := uint64(len(m.steps))
	if from >= n || to < from {
		return nil, nil
	}
	return slices.Clone(m.steps[from:min(to+1, n)]), nil
}

func (m *Mem) InputsAfter(seq uint64, limit int) ([]InputRow, error) {
	i, _ := slices.BinarySearchFunc(m.inputs, seq+1, func(r InputRow, s uint64) int {
		if r.ArrivalSeq < s {
			return -1
		} else if r.ArrivalSeq > s {
			return 1
		}
		return 0
	})
	return slices.Clone(m.inputs[i:min(i+limit, len(m.inputs))]), nil
}

func (m *Mem) filterInputs(keep func(r *InputRow) bool) []InputRow {
	var out []InputRow
	for i := range m.inputs {
		if keep(&m.inputs[i]) {
			out = append(out, m.inputs[i])
		}
	}
	return out
}

func (m *Mem) PendingInputs() ([]InputRow, error) {
	return m.filterInputs(func(r *InputRow) bool { return r.Status == StatusPending }), nil
}

func (m *Mem) ConnectionInputs() ([]InputRow, error) {
	return m.filterInputs(func(r *InputRow) bool { return r.Kind == KindConnection && r.Status != StatusRejected }), nil
}

func (m *Mem) LastArrival() (uint64, error) {
	if len(m.inputs) == 0 {
		return 0, nil
	}
	return m.inputs[len(m.inputs)-1].ArrivalSeq, nil
}

func (m *Mem) FindRequest(actorID, requestID string) (InputRow, bool, error) {
	i, ok := m.byRequest[[2]string{actorID, requestID}]
	if !ok {
		return InputRow{}, false, nil
	}
	return m.inputs[i], true, nil
}

func (m *Mem) FindControl(actorID, controlID string) (InputRow, bool, error) {
	for i := len(m.inputs) - 1; i >= 0 && controlID != ""; i-- {
		if r := &m.inputs[i]; r.Kind == KindControl && r.ActorID == actorID && r.RequestID == controlID {
			return *r, true, nil
		}
	}
	return InputRow{}, false, nil
}

// stepRange returns the half-open index range of rows with step in [from, to].
func stepRange[T any](rows []T, from, to uint64, step func(*T) uint64) (int, int) {
	lo, hi := 0, len(rows)
	for lo < hi {
		if mid := (lo + hi) / 2; step(&rows[mid]) < from {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	end := lo
	for end < len(rows) && step(&rows[end]) <= to {
		end++
	}
	return lo, end
}

func (m *Mem) Audit(from, to uint64) ([]AuditRow, error) {
	lo, hi := stepRange(m.audit, from, to, func(r *AuditRow) uint64 { return r.Step })
	return slices.Clone(m.audit[lo:hi]), nil
}

func (m *Mem) Events(from, to uint64) ([]EventRow, error) {
	lo, hi := stepRange(m.events, from, to, func(r *EventRow) uint64 { return r.Step })
	return slices.Clone(m.events[lo:hi]), nil
}

func visible(ev *abi.Event, scopes []string) bool {
	return slices.ContainsFunc(ev.Visibility, func(v string) bool { return slices.Contains(scopes, v) })
}

func (m *Mem) Chronicle(scopes []string, since uint64, limit int) ([]ActorEvent, error) {
	seen := map[string]bool{}
	for i := range m.events {
		if visible(&m.events[i].Event, scopes) {
			seen[m.events[i].Event.EventID] = true
		}
	}
	var out []ActorEvent
	seq := uint64(0)
	for i := 0; i < len(m.events) && len(out) < limit; i++ {
		r := &m.events[i]
		if !seen[r.Event.EventID] {
			continue
		}
		if seq++; seq <= since {
			continue
		}
		a := actorEvent(seq, r)
		a.CausedBy = keepVisible(a.CausedBy, seen)
		out = append(out, a)
	}
	return out, nil
}

func (m *Mem) ChronicleSeqAt(scopes []string, step uint64) (n uint64, err error) {
	for i := range m.events {
		if m.events[i].Step <= step && visible(&m.events[i].Event, scopes) {
			n++
		}
	}
	return n, nil
}

func (m *Mem) VisibleEvents(scopes, types []string, after uint64, limit int) ([]EventRow, uint64, error) {
	var out []EventRow
	for i := after; i < uint64(len(m.events)) && len(out) < limit; i++ {
		if ev := &m.events[i].Event; slices.Contains(types, ev.Type) && visible(ev, scopes) {
			out, after = append(out, m.events[i]), i+1
		}
	}
	return out, after, nil
}

// Views and reads are not recorded in memory.

func (m *Mem) ActorViews(uint64, uint64) ([]ViewRow, error)    { return nil, nil }
func (m *Mem) ResourceReads(uint64, uint64) ([]ReadRow, error) { return nil, nil }

func actorEvent(seq uint64, r *EventRow) ActorEvent {
	return ActorEvent{Seq: seq, Step: r.Step, Time: r.Time, EventID: r.Event.EventID, Type: r.Event.Type,
		Salience: r.Event.Salience, CausedBy: r.Event.CausedBy, Payload: r.Event.Payload}
}

// keepVisible drops the causes an actor may not know about.
func keepVisible(causes []string, visible map[string]bool) []string {
	var out []string
	for _, id := range causes {
		if visible[id] {
			out = append(out, id)
		}
	}
	return out
}

func (m *Mem) CheckpointSteps() ([]uint64, error) {
	var out []uint64
	for _, c := range m.checkpoints {
		out = append(out, c.Step)
	}
	return out, nil
}

func (m *Mem) Checkpoint(step uint64) (*Checkpoint, error) {
	for i := range m.checkpoints {
		if m.checkpoints[i].Step == step {
			return &m.checkpoints[i], nil
		}
	}
	return nil, fmt.Errorf("store: no checkpoint at step %d", step)
}

// LoadState rebuilds the latest state from the logs.
func (m *Mem) LoadState() (*State, error) {
	last, err := m.LastStep()
	if err != nil {
		return nil, err
	}
	return Reconstruct(m, last.Step)
}

func (m *Mem) Write(commits ...*Commit) error {
	for _, c := range commits {
		if c.Step != nil {
			if c.Step.Step != uint64(len(m.steps)) {
				return errors.New("store: steps must be written in order")
			}
			m.steps = append(m.steps, *c.Step)
		}
		for _, r := range c.Inputs {
			if i, ok := m.byArrival[r.ArrivalSeq]; ok {
				m.inputs[i] = r
				continue
			}
			m.byArrival[r.ArrivalSeq] = len(m.inputs)
			if isRequest(&r) {
				m.byRequest[[2]string{r.ActorID, r.RequestID}] = len(m.inputs)
			}
			m.inputs = append(m.inputs, r)
		}
		m.audit = append(m.audit, c.Audit...)
		m.events = append(m.events, c.Events...)
		m.versions = append(m.versions, c.Versions...)
		if c.Checkpoint != nil {
			m.checkpoints = append(m.checkpoints, *c.Checkpoint)
		}
	}
	return nil
}

func isRequest(r *InputRow) bool {
	return r.RequestID != "" && (r.Kind == KindAction || r.Kind == KindBotAction)
}
