package store

import (
	"database/sql"
	"fmt"
	"time"
)

// runnerSchema creates the non-hashed Phase 1.5 runner tables.
// These tables are excluded from WorldHasher / events_hash / player lenses,
// skipped in --memory-only, written strictly through the single engine/host
// SQLite owner, and copied up to fork_step by age fork.
const runnerSchema = `
CREATE TABLE IF NOT EXISTS runner_telemetry (
	id                      INTEGER PRIMARY KEY AUTOINCREMENT,
	step                    INTEGER NOT NULL,
	request_id              TEXT,
	actor_id                TEXT NOT NULL,
	runner_kind             TEXT NOT NULL,
	requested_model         TEXT NOT NULL,
	responding_model        TEXT NOT NULL DEFAULT '',
	prompt_tokens           INTEGER NOT NULL DEFAULT 0,
	cached_tokens           INTEGER NOT NULL DEFAULT 0,
	cache_write_tokens      INTEGER NOT NULL DEFAULT 0,
	completion_tokens       INTEGER NOT NULL DEFAULT 0,
	latency_ms              INTEGER NOT NULL DEFAULT 0,
	attempt                 INTEGER NOT NULL DEFAULT 0,
	estimated_cost_microusd INTEGER,
	error_kind              TEXT NOT NULL DEFAULT '',
	created_at              TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_runner_telemetry_actor ON runner_telemetry(actor_id, step);

CREATE TABLE IF NOT EXISTS seat_notebooks (
	step                    INTEGER NOT NULL,
	actor_id                TEXT NOT NULL,
	content                 TEXT NOT NULL,
	PRIMARY KEY (step, actor_id)
);

CREATE TABLE IF NOT EXISTS runner_seats (
	from_step               INTEGER NOT NULL,
	actor_id                TEXT NOT NULL,
	runner_kind             TEXT NOT NULL,
	requested_model         TEXT NOT NULL,
	params_json             TEXT NOT NULL DEFAULT '{}',
	memory_mode             TEXT NOT NULL DEFAULT 'notebook',
	prompt_version          TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (from_step, actor_id)
);
`

// RunnerTelemetryRow records one API or harness call (including retries and refusals).
// EstimatedCostMicroUSD MUST be nil (SQL NULL) when model pricing is unknown—never 0.
type RunnerTelemetryRow struct {
	ID                    int64
	Step                  uint64
	RequestID             string
	ActorID               string
	RunnerKind            string
	RequestedModel        string
	RespondingModel       string
	PromptTokens          int64
	CachedTokens          int64
	CacheWriteTokens      int64
	CompletionTokens      int64
	LatencyMs             int64
	Attempt               int
	EstimatedCostMicroUSD *int64
	ErrorKind             string
	CreatedAt             string
}

// SeatNotebookRow is one durable step-indexed notebook entry for a seat.
type SeatNotebookRow struct {
	Step    uint64
	ActorID string
	Content string
}

// RunnerSeatRow records the resolved non-secret seat configuration from from_step onward.
type RunnerSeatRow struct {
	FromStep       uint64
	ActorID        string
	RunnerKind     string
	RequestedModel string
	ParamsJSON     string
	MemoryMode     string
	PromptVersion  string
}

// RunnerCommit groups runner metadata writes executed atomically on the single SQLite writer.
type RunnerCommit struct {
	Telemetry []RunnerTelemetryRow
	Notebooks []SeatNotebookRow
	Seats     []RunnerSeatRow
}

// RunnerStore is optionally implemented by persistent backends (SQLite) to read
// and write Phase 1.5 runner metadata tables. --memory-only skips them.
type RunnerStore interface {
	WriteRunner(c RunnerCommit) error
	RunnerTelemetry(from, to uint64) ([]RunnerTelemetryRow, error)
	SeatNotebooks(from, to uint64) ([]SeatNotebookRow, error)
	LatestSeatNotebook(actorID string) (SeatNotebookRow, bool, error)
	LatestSeatNotebookAtOrBefore(actorID string, maxStep uint64) (SeatNotebookRow, bool, error)
	RunnerSeats(upToStep uint64) ([]RunnerSeatRow, error)
	TotalTelemetryCostMicroUSD() (int64, error)
	LastActorActionBasisStep(actorID string) (uint64, bool, error)
}

// WriteRunner persists runner telemetry, notebooks, and seat records in a single
// transaction on the owning SQLite connection.
func (s *SQLite) WriteRunner(c RunnerCommit) error {
	if len(c.Telemetry) == 0 && len(c.Notebooks) == 0 && len(c.Seats) == 0 {
		return nil
	}
	if s.ro {
		return fmt.Errorf("store: cannot write runner tables to read-only database")
	}
	err := s.inTx(func(tx *sql.Tx) error {
		w := &writer{s: s, tx: tx, stmts: map[string]*sql.Stmt{}}
		for i := range c.Telemetry {
			r := &c.Telemetry[i]
			createdAt := r.CreatedAt
			if createdAt == "" {
				createdAt = time.Now().UTC().Format(time.RFC3339Nano)
			}
			var cost any
			if r.EstimatedCostMicroUSD != nil {
				cost = *r.EstimatedCostMicroUSD
			}
			w.exec(`INSERT INTO runner_telemetry (
				step, request_id, actor_id, runner_kind, requested_model, responding_model,
				prompt_tokens, cached_tokens, cache_write_tokens, completion_tokens,
				latency_ms, attempt, estimated_cost_microusd, error_kind, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				int64(r.Step), orNull(r.RequestID), r.ActorID, r.RunnerKind, r.RequestedModel, r.RespondingModel,
				r.PromptTokens, r.CachedTokens, r.CacheWriteTokens, r.CompletionTokens,
				r.LatencyMs, r.Attempt, cost, r.ErrorKind, createdAt)
		}
		for i := range c.Notebooks {
			n := &c.Notebooks[i]
			w.exec(`INSERT INTO seat_notebooks (step, actor_id, content) VALUES (?, ?, ?)
				ON CONFLICT (step, actor_id) DO UPDATE SET content = excluded.content`,
				int64(n.Step), n.ActorID, n.Content)
		}
		for i := range c.Seats {
			rs := &c.Seats[i]
			params := rs.ParamsJSON
			if params == "" {
				params = "{}"
			}
			memMode := rs.MemoryMode
			if memMode == "" {
				memMode = "notebook"
			}
			w.exec(`INSERT INTO runner_seats (from_step, actor_id, runner_kind, requested_model, params_json, memory_mode, prompt_version)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (from_step, actor_id) DO UPDATE SET
					runner_kind = excluded.runner_kind,
					requested_model = excluded.requested_model,
					params_json = excluded.params_json,
					memory_mode = excluded.memory_mode,
					prompt_version = excluded.prompt_version`,
				int64(rs.FromStep), rs.ActorID, rs.RunnerKind, rs.RequestedModel, params, memMode, rs.PromptVersion)
		}
		return w.err
	})
	if err != nil {
		return fmt.Errorf("store: runner commit: %w", err)
	}
	return nil
}

// RunnerTelemetry returns telemetry rows with step in [from, to], ordered by id.
func (s *SQLite) RunnerTelemetry(from, to uint64) ([]RunnerTelemetryRow, error) {
	if has, err := s.hasTable("runner_telemetry"); err != nil || !has {
		return nil, err
	}
	return query(s, func(r *sql.Rows) (v RunnerTelemetryRow, err error) {
		var reqID sql.NullString
		var cost sql.NullInt64
		if err = r.Scan(
			&v.ID, asInt(&v.Step), &reqID, &v.ActorID, &v.RunnerKind, &v.RequestedModel, &v.RespondingModel,
			&v.PromptTokens, &v.CachedTokens, &v.CacheWriteTokens, &v.CompletionTokens,
			&v.LatencyMs, &v.Attempt, &cost, &v.ErrorKind, &v.CreatedAt,
		); err != nil {
			return v, err
		}
		v.RequestID = reqID.String
		if cost.Valid {
			c := cost.Int64
			v.EstimatedCostMicroUSD = &c
		}
		return v, nil
	}, `SELECT id, step, request_id, actor_id, runner_kind, requested_model, responding_model,
		prompt_tokens, cached_tokens, cache_write_tokens, completion_tokens,
		latency_ms, attempt, estimated_cost_microusd, error_kind, created_at
		FROM runner_telemetry WHERE step BETWEEN ? AND ? ORDER BY id`, int64(from), int64(to))
}

// SeatNotebooks returns notebook entries with step in [from, to], ordered by step, actor_id.
func (s *SQLite) SeatNotebooks(from, to uint64) ([]SeatNotebookRow, error) {
	if has, err := s.hasTable("seat_notebooks"); err != nil || !has {
		return nil, err
	}
	return query(s, func(r *sql.Rows) (v SeatNotebookRow, err error) {
		return v, r.Scan(asInt(&v.Step), &v.ActorID, &v.Content)
	}, `SELECT step, actor_id, content FROM seat_notebooks WHERE step BETWEEN ? AND ? ORDER BY step, actor_id`,
		int64(from), int64(to))
}

// LatestSeatNotebook returns the most recent notebook entry for actorID.
func (s *SQLite) LatestSeatNotebook(actorID string) (SeatNotebookRow, bool, error) {
	if has, err := s.hasTable("seat_notebooks"); err != nil || !has {
		return SeatNotebookRow{}, false, err
	}
	var v SeatNotebookRow
	err := s.db.QueryRow(`SELECT step, actor_id, content FROM seat_notebooks WHERE actor_id = ? ORDER BY step DESC LIMIT 1`, actorID).
		Scan(asInt(&v.Step), &v.ActorID, &v.Content)
	if err == sql.ErrNoRows {
		return SeatNotebookRow{}, false, nil
	}
	if err != nil {
		return SeatNotebookRow{}, false, err
	}
	return v, true, nil
}

// LatestSeatNotebookAtOrBefore returns the most recent notebook entry for actorID
// with step <= maxStep. Prompts at basisStep read only notes up to basisStep so
// uncommitted or future-fork notes never leak.
func (s *SQLite) LatestSeatNotebookAtOrBefore(actorID string, maxStep uint64) (SeatNotebookRow, bool, error) {
	if has, err := s.hasTable("seat_notebooks"); err != nil || !has {
		return SeatNotebookRow{}, false, err
	}
	var v SeatNotebookRow
	err := s.db.QueryRow(`SELECT step, actor_id, content FROM seat_notebooks WHERE actor_id = ? AND step <= ? ORDER BY step DESC LIMIT 1`, actorID, int64(maxStep)).
		Scan(asInt(&v.Step), &v.ActorID, &v.Content)
	if err == sql.ErrNoRows {
		return SeatNotebookRow{}, false, nil
	}
	if err != nil {
		return SeatNotebookRow{}, false, err
	}
	return v, true, nil
}

// RunnerSeats returns seat configuration rows with from_step <= upToStep, ordered by from_step, actor_id.
func (s *SQLite) RunnerSeats(upToStep uint64) ([]RunnerSeatRow, error) {
	if has, err := s.hasTable("runner_seats"); err != nil || !has {
		return nil, err
	}
	return query(s, func(r *sql.Rows) (v RunnerSeatRow, err error) {
		return v, r.Scan(asInt(&v.FromStep), &v.ActorID, &v.RunnerKind, &v.RequestedModel, &v.ParamsJSON, &v.MemoryMode, &v.PromptVersion)
	}, `SELECT from_step, actor_id, runner_kind, requested_model, params_json, memory_mode, prompt_version
		FROM runner_seats WHERE from_step <= ? ORDER BY from_step, actor_id`, int64(upToStep))
}

// LastActorActionBasisStep returns the basis_step of actorID's most recent
// non-rejected action in input_log. Used on resume so the actor skips old
// chronicle events it already observed while still seeing the outcome of its last move.
func (s *SQLite) LastActorActionBasisStep(actorID string) (uint64, bool, error) {
	var basis uint64
	err := s.db.QueryRow(`SELECT basis_step FROM input_log
		WHERE actor_id = ? AND kind IN ('action', 'bot_action') AND status <> 'rejected'
		ORDER BY arrival_seq DESC LIMIT 1`, actorID).Scan(asInt(&basis))
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return basis, true, nil
}

// TotalTelemetryCostMicroUSD returns the sum of non-NULL estimated_cost_microusd across runner_telemetry.
func (s *SQLite) TotalTelemetryCostMicroUSD() (int64, error) {
	if has, err := s.hasTable("runner_telemetry"); err != nil || !has {
		return 0, err
	}
	var total int64
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(estimated_cost_microusd), 0) FROM runner_telemetry WHERE estimated_cost_microusd IS NOT NULL`).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

// CopyRunnerTables copies runner_telemetry (step <= upToStep), seat_notebooks (step <= upToStep),
// and runner_seats (from_step <= upToStep) from src to dst when both support RunnerStore.
func CopyRunnerTables(src, dst Backend, upToStep uint64) error {
	srcRS, ok1 := src.(RunnerStore)
	dstRS, ok2 := dst.(RunnerStore)
	if !ok1 || !ok2 {
		return nil
	}
	telemetry, err := srcRS.RunnerTelemetry(0, upToStep)
	if err != nil {
		return err
	}
	notebooks, err := srcRS.SeatNotebooks(0, upToStep)
	if err != nil {
		return err
	}
	seats, err := srcRS.RunnerSeats(upToStep)
	if err != nil {
		return err
	}
	return dstRS.WriteRunner(RunnerCommit{
		Telemetry: telemetry,
		Notebooks: notebooks,
		Seats:     seats,
	})
}
