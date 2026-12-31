package store

import (
	"bytes"
	"compress/flate"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
)

// Meta identifies a run. RunID and the lineage fields let tools walk a tree of
// forked saves; like CreatedAt they are never hashed or shown to cartridges.
type Meta struct {
	WorldSeed   uint64
	HashVersion string
	CreatedAt   string
	RunID       string
	ParentRunID string  // empty unless this run is a fork
	ForkStep    *uint64 // nil unless this run is a fork
	ForkNote    string
}

// identified fills in a new run's identity where the caller left it open.
func (m Meta) identified() Meta {
	m.HashVersion = HashVersion
	if m.CreatedAt == "" {
		m.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if m.RunID == "" {
		var id [16]byte
		rand.Read(id[:])
		m.RunID = hex.EncodeToString(id[:])
	}
	return m
}

// CartridgeVersion is a versioned cartridge snapshot, in effect for every step
// after FromStep (and for step 0 itself when FromStep is 0).
type CartridgeVersion struct {
	FromStep        uint64
	CartridgeHash   string
	EngineVersion   string
	StarlarkVersion string
	Bundle          []byte
}

// StepRow is one committed step.
type StepRow struct {
	Step       uint64
	Time       uint64
	StepKind   string
	StateHash  Digest
	EventsHash Digest
}

// Input kinds and statuses of the input log.
const (
	KindAction     = "action"
	KindBotAction  = "bot_action"
	KindControl    = "control"
	KindConnection = "connection"

	StatusPending   = "pending"
	StatusCommitted = "committed"
	StatusRejected  = "rejected"
	StatusFizzled   = "fizzled"
	StatusDropped   = "dropped"
)

// InputRow is one entry of input_log. Step is the step the input was admitted
// for (the step after the last one committed when it arrived); ResolvedStep is
// the step that settled its status and is meaningful unless Status is pending.
type InputRow struct {
	ArrivalSeq   uint64
	Step         uint64
	ResolvedStep uint64
	RequestID    string
	BasisStep    uint64
	ActorID      string
	Role         string
	Kind         string
	Verb         string
	Args         map[string]abi.Value
	Status       string
	Result       json.RawMessage

	// Observer metadata: recorded for story tools, never replayed, hashed,
	// passed to rules or returned to actors.
	Rationale string
	ModelID   string
	// ObservedViewHash is the SHA-256 of the view the transport served at
	// BasisStep, or nil if none was served. The engine fills it; no client can.
	ObservedViewHash []byte
}

// AsOf returns the row as it stood right after the given step committed.
func (r InputRow) AsOf(step uint64) InputRow {
	if r.Status != StatusPending && r.ResolvedStep > step {
		r.Status, r.Result, r.ResolvedStep = StatusPending, nil, 0
	}
	return r
}

// Audit row kinds. Batch, fire and engine rows are the per-step state deltas
// that Reconstruct replays; every other kind is diagnostic only.
const (
	AuditBatch  = "batch"  // Mutations were applied
	AuditFire   = "fire"   // scheduled event BatchID was popped
	AuditEngine = "engine" // Detail holds the engine counters after the step
)

// AuditRow is one engine-only ground-truth record.
type AuditRow struct {
	Step      uint64
	Kind      string
	BatchID   string
	ActorID   string
	Mutations []abi.Mutation
	Omitted   bool // there were mutations, but AuditOff kept them out of the log
	Events    []EventRef
	Detail    string
}

// EventRef links a chronicle event to its raw, unscrubbed causes.
type EventRef struct {
	EventID  string   `json:"event_id"`
	CausedBy []string `json:"caused_by,omitempty"`
}

// EngineDetail is the Detail payload of an AuditEngine row.
type EngineDetail struct {
	Engine      abi.EngineState     `json:"engine"`
	PromptVerbs map[string][]string `json:"prompt_verbs"`
}

// EventRow is a chronicle event with the step that emitted it.
type EventRow struct {
	Step  uint64
	Time  uint64
	Event abi.Event
}

// ActorEvent is a chronicle event as one actor may see it: Seq is contiguous
// per actor, the visibility list is withheld, and causes the actor cannot see
// are removed.
type ActorEvent struct {
	Seq      uint64               `json:"seq"`
	Step     uint64               `json:"step"`
	Time     uint64               `json:"time"`
	EventID  string               `json:"event_id"`
	Type     string               `json:"type"`
	Salience int64                `json:"salience,omitempty"`
	CausedBy []string             `json:"caused_by,omitempty"`
	Payload  map[string]abi.Value `json:"payload"`
}

// ViewRow is the snapshot an actor was served at one step, as canonical JSON,
// and its SHA-256. It supersedes the row for the same step and actor, unless the
// log has an action based on that. Observer metadata: never hashed into the world or replayed.
type ViewRow struct {
	Step     uint64
	ActorID  string
	Hash     []byte
	Snapshot []byte
}

// ReadRow is one read-only query an actor made. Observer metadata.
type ReadRow struct {
	Step       uint64
	ActorID    string
	URI        string // without the query
	Query      string // JSON object
	ResultHash []byte // SHA-256 of the response body
}

// Checkpoint is a compressed full-state snapshot.
type Checkpoint struct {
	Step      uint64
	Time      uint64
	StateHash Digest
	Blob      []byte
}

// Commit is one atomic unit of persistence. Step is nil when only log rows
// (for example newly pending inputs) are written.
type Commit struct {
	Step        *StepRow
	Changes     []Change
	PromptVerbs map[string][]string
	Inputs      []InputRow // new rows, or updates to rows with the same ArrivalSeq
	Events      []EventRow
	Audit       []AuditRow
	AuditMode   AuditMode // how Audit is stored; AuditOff also needs the rows to be Omitted
	Versions    []CartridgeVersion
	Checkpoint  *Checkpoint
	Views       []ViewRow // observer metadata, ignored by --memory-only
	Reads       []ReadRow // observer metadata, ignored by --memory-only
}

// State is a complete world as of one committed step.
type State struct {
	Graph       *WorldGraph
	PromptVerbs map[string][]string // allowed_verbs each awaited actor was last prompted with
	Row         StepRow
}

// Clone returns an independent copy of a state: stepping either one forward does
// not show in the other. It shares all records, and copies an index only when one
// of the two changes it. Several goroutines may clone one state at a time, also
// while others read it.
func (st *State) Clone() *State {
	return &State{Graph: st.Graph.clone(), PromptVerbs: maps.Clone(st.PromptVerbs), Row: st.Row}
}

// Backend is a save file: SQLite, or RAM for --memory-only runs.
type Backend interface {
	Meta() (Meta, error)
	Versions() ([]CartridgeVersion, error)
	LastStep() (StepRow, error)
	Steps(from, to uint64) ([]StepRow, error)
	InputsAfter(arrivalSeq uint64, limit int) ([]InputRow, error) // arrival order
	PendingInputs() ([]InputRow, error)                           // arrival order
	ConnectionInputs() ([]InputRow, error)                        // arrival order, rejected ones excluded
	LastArrival() (uint64, error)
	FindRequest(actorID, requestID string) (InputRow, bool, error)
	// FindControl looks up the latest control input with a non-empty control_id.
	FindControl(actorID, controlID string) (InputRow, bool, error)
	Audit(from, to uint64) ([]AuditRow, error)
	Events(from, to uint64) ([]EventRow, error)
	Chronicle(scopes []string, sinceSeq uint64, limit int) ([]ActorEvent, error)
	// ChronicleSeqAt returns how many events in the scopes were emitted up to
	// and including step: the sinceSeq from which Chronicle continues after it.
	ChronicleSeqAt(scopes []string, step uint64) (uint64, error)
	// VisibleEvents returns events of the given types in the scopes, in order,
	// after a cursor (0 at first), and the cursor of the last one. Neither the
	// cursor nor the raw rows may be shown to an actor.
	VisibleEvents(scopes, types []string, after uint64, limit int) ([]EventRow, uint64, error)
	ActorViews(from, to uint64) ([]ViewRow, error)    // by step range
	ResourceReads(from, to uint64) ([]ReadRow, error) // by step range
	CheckpointSteps() ([]uint64, error)
	Checkpoint(step uint64) (*Checkpoint, error)
	LoadState() (*State, error)
	// Write persists all commits in one transaction.
	Write(commits ...*Commit) error
	Close() error
}

// ErrNoSteps is returned for a save file whose run never committed step 0.
var ErrNoSteps = errors.New("store: save file has no committed steps")

const snapshotMagic = "AGE_SNAPSHOT_V1"

// EncodeSnapshot compresses the full state. It is O(world).
func EncodeSnapshot(g *WorldGraph, promptVerbs map[string][]string) ([]byte, error) {
	var out bytes.Buffer
	zw, err := flate.NewWriter(&out, flate.BestSpeed)
	if err != nil {
		return nil, err
	}
	write := func(b []byte) {
		if err == nil {
			_, err = zw.Write(b)
		}
	}
	write([]byte(snapshotMagic))
	var buf []byte
	record := func(rec any) {
		_, buf = EncodeRecord(append(buf[:0], 0, 0, 0, 0), rec)
		binary.BigEndian.PutUint32(buf, uint32(len(buf)-4))
		write(buf)
	}
	g.Records(record)
	record(&g.engine)
	write([]byte{0, 0, 0, 0})
	verbs, jerr := json.Marshal(promptVerbs)
	if jerr != nil {
		return nil, jerr
	}
	write(verbs)
	if err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// DecodeSnapshot is the inverse of EncodeSnapshot.
func DecodeSnapshot(blob []byte) (*WorldGraph, map[string][]string, error) {
	raw, err := io.ReadAll(flate.NewReader(bytes.NewReader(blob)))
	if err != nil {
		return nil, nil, fmt.Errorf("store: checkpoint: %w", err)
	}
	rest, ok := bytes.CutPrefix(raw, []byte(snapshotMagic))
	if !ok {
		return nil, nil, errors.New("store: checkpoint has an unknown format")
	}
	g := NewWorldGraph()
	for {
		if len(rest) < 4 {
			return nil, nil, errors.New("store: checkpoint is truncated")
		}
		n := int(binary.BigEndian.Uint32(rest))
		rest = rest[4:]
		if n == 0 {
			break
		}
		if n > len(rest) {
			return nil, nil, errors.New("store: checkpoint is truncated")
		}
		rec, err := abi.DecodeRecord(rest[:n])
		if err != nil {
			return nil, nil, err
		}
		g.load(rec)
		rest = rest[n:]
	}
	verbs := map[string][]string{}
	if err := json.Unmarshal(rest, &verbs); err != nil {
		return nil, nil, fmt.Errorf("store: checkpoint: %w", err)
	}
	return g, verbs, nil
}

// NearestCheckpoint loads the latest checkpointed state at or before step, or
// returns nil if there is none.
func NearestCheckpoint(b Backend, step uint64) (*State, error) {
	steps, err := b.CheckpointSteps()
	if err != nil {
		return nil, err
	}
	best, found := uint64(0), false
	for _, s := range steps {
		if s <= step && (!found || s > best) {
			best, found = s, true
		}
	}
	if !found {
		return nil, nil
	}
	cp, err := b.Checkpoint(best)
	if err != nil {
		return nil, err
	}
	g, verbs, err := DecodeSnapshot(cp.Blob)
	if err != nil {
		return nil, err
	}
	st := &State{Graph: g, PromptVerbs: verbs}
	return st, st.checkRow(b, best)
}

// checkRow loads the steps row for step and proves the state matches its hash.
func (st *State) checkRow(b Backend, step uint64) error {
	rows, err := b.Steps(step, step)
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("store: step %d is not in the save file", step)
	}
	st.Row = rows[0]
	if got := HashWorld(st.Graph).Root(st.Row.Time); got != st.Row.StateHash {
		return fmt.Errorf("store: rebuilt state at step %d hashes to %s, recorded %s", step, got, st.Row.StateHash)
	}
	return nil
}

const deltaChunk = 1000

// Reconstruct restores the state at step from the nearest checkpoint (or an
// empty world) plus the logged delta mutations, and checks its state hash. It
// fails with ErrNoDeltas if they were not all logged.
func Reconstruct(b Backend, step uint64) (*State, error) {
	st, err := NearestCheckpoint(b, step)
	if err != nil {
		return nil, err
	}
	next := uint64(0)
	if st == nil {
		st = &State{Graph: NewWorldGraph(), PromptVerbs: map[string][]string{}}
	} else {
		next = st.Row.Step + 1
	}
	for ; next <= step; next += deltaChunk {
		rows, err := b.Audit(next, min(step, next+deltaChunk-1))
		if err != nil {
			return nil, err
		}
		if err := st.replayDeltas(rows); err != nil {
			return nil, err
		}
	}
	return st, st.checkRow(b, step)
}

func (st *State) replayDeltas(rows []AuditRow) error {
	for len(rows) > 0 {
		step := rows[0].Step
		ov := NewOverlay(st.Graph)
		for len(rows) > 0 && rows[0].Step == step {
			r := rows[0]
			rows = rows[1:]
			switch r.Kind {
			case AuditBatch:
				if r.Omitted {
					return fmt.Errorf("%w at step %d", ErrNoDeltas, step)
				}
				if err := ov.Apply(r.Mutations); err != nil {
					return fmt.Errorf("store: replaying step %d batch %q: %w", step, r.BatchID, err)
				}
			case AuditFire:
				if ev := ov.PopScheduled(); ev == nil || ev.EventID != r.BatchID {
					return fmt.Errorf("store: replaying step %d: event %q is not at the head of the queue", step, r.BatchID)
				}
			case AuditEngine:
				var d EngineDetail
				if err := json.Unmarshal([]byte(r.Detail), &d); err != nil {
					return fmt.Errorf("store: replaying step %d: %w", step, err)
				}
				ov.SetEngine(d.Engine)
				st.PromptVerbs = d.PromptVerbs
			}
		}
		ov.Commit()
	}
	return nil
}
