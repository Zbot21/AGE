package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/Zbot21/AGE/pkg/abi"
	_ "modernc.org/sqlite" // pure-Go driver
)

const schema = `
CREATE TABLE meta ( -- exactly one row
	world_seed TEXT NOT NULL, hash_version TEXT NOT NULL, created_at TEXT NOT NULL,
	run_id TEXT, parent_run_id TEXT, fork_step INTEGER, fork_note TEXT);
CREATE TABLE request_filter (id INTEGER PRIMARY KEY CHECK (id = 1), through INTEGER NOT NULL, bits BLOB NOT NULL);
CREATE TABLE cartridge_versions (
	version_seq INTEGER PRIMARY KEY, from_step INTEGER NOT NULL, cartridge_hash TEXT NOT NULL,
	engine_version TEXT NOT NULL, starlark_version TEXT NOT NULL, bundle_blob BLOB NOT NULL);
CREATE TABLE steps (
	step INTEGER PRIMARY KEY, time INTEGER NOT NULL, step_kind TEXT NOT NULL,
	state_hash BLOB NOT NULL, events_hash BLOB NOT NULL);
CREATE TABLE checkpoints (
	step INTEGER PRIMARY KEY, time INTEGER NOT NULL, state_hash BLOB NOT NULL, snapshot_blob BLOB NOT NULL);
CREATE TABLE input_log (
	arrival_seq INTEGER PRIMARY KEY, step INTEGER NOT NULL, resolved_step INTEGER,
	request_id TEXT NOT NULL, basis_step INTEGER NOT NULL, actor_id TEXT NOT NULL, role TEXT NOT NULL,
	kind TEXT NOT NULL, verb TEXT NOT NULL, args_canonical BLOB NOT NULL, status TEXT NOT NULL, result_json TEXT,
	rationale TEXT, model_id TEXT, observed_view_hash BLOB); -- observer metadata: never hashed or replayed
CREATE UNIQUE INDEX input_log_request ON input_log (actor_id, request_id)
	WHERE request_id <> '' AND kind IN ('action', 'bot_action');
CREATE INDEX input_log_pending ON input_log (arrival_seq) WHERE status = 'pending';
CREATE INDEX input_log_connection ON input_log (arrival_seq) WHERE kind = 'connection';
CREATE TABLE entities (
	id TEXT PRIMARY KEY, kind TEXT NOT NULL, owner_role TEXT NOT NULL,
	tags TEXT NOT NULL, props BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE relations (
	from_id TEXT NOT NULL, rel_type TEXT NOT NULL, to_id TEXT NOT NULL, meta BLOB NOT NULL,
	PRIMARY KEY (from_id, rel_type, to_id)) WITHOUT ROWID; -- the key also serves (from_id, rel_type)
CREATE INDEX relations_in ON relations (to_id, rel_type);
CREATE TABLE actors (
	actor_id TEXT PRIMARY KEY, role TEXT NOT NULL, entity_id TEXT NOT NULL, active INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE scheduled_events (
	event_id TEXT PRIMARY KEY, due_time INTEGER NOT NULL, scheduled_seq INTEGER NOT NULL, hook_name TEXT NOT NULL,
	target_entity_id TEXT NOT NULL, caused_by_json TEXT NOT NULL, payload BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE engine_state (
	key TEXT PRIMARY KEY, scheduled_seq INTEGER NOT NULL, alloc_seq INTEGER NOT NULL, event_seq INTEGER NOT NULL,
	prompt_steps TEXT NOT NULL, prompt_verbs TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE engine_audit_log (
	audit_seq INTEGER PRIMARY KEY, step INTEGER NOT NULL, kind TEXT NOT NULL, batch_id TEXT NOT NULL,
	actor_id TEXT NOT NULL, mutations TEXT, events TEXT, detail TEXT NOT NULL);
CREATE INDEX engine_audit_log_step ON engine_audit_log (step);
CREATE TABLE chronicle_events (
	event_id TEXT NOT NULL PRIMARY KEY, seq INTEGER NOT NULL UNIQUE, step INTEGER NOT NULL, time INTEGER NOT NULL,
	type TEXT NOT NULL, visibility TEXT NOT NULL, salience INTEGER NOT NULL DEFAULT 0,
	caused_by_json TEXT, payload BLOB NOT NULL);
CREATE INDEX chronicle_events_salience ON chronicle_events (salience DESC, step ASC);
CREATE INDEX chronicle_events_step ON chronicle_events (step);
CREATE TABLE chronicle_scopes (scope TEXT NOT NULL, seq INTEGER NOT NULL, PRIMARY KEY (scope, seq)) WITHOUT ROWID;
` + observerSchema

// observerSchema holds what --record-views writes, and an index for repeated
// controls. It is also run on opening a save file made before they existed.
const observerSchema = `
CREATE TABLE IF NOT EXISTS actor_views (
	step INTEGER NOT NULL, actor_id TEXT NOT NULL, view_hash BLOB NOT NULL, snapshot_zstd BLOB NOT NULL,
	PRIMARY KEY (step, actor_id));
CREATE TABLE IF NOT EXISTS actor_resource_reads (
	id INTEGER PRIMARY KEY, step INTEGER NOT NULL, actor_id TEXT NOT NULL, resource_uri TEXT NOT NULL,
	query_json TEXT NOT NULL, result_hash BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS input_log_control ON input_log (actor_id, request_id) WHERE request_id <> '' AND kind = 'control';
`

// The codecs of actor_views.snapshot_zstd. Both are safe for concurrent use.
var (
	zstdEncoder = sync.OnceValue(func() *zstd.Encoder { return must(zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))) })
	zstdDecoder = sync.OnceValue(func() *zstd.Decoder { return must(zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))) })
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err) // the options are constants
	}
	return v
}

// SQLiteOptions tunes how a save file is opened.
type SQLiteOptions struct {
	// Driver is the database/sql driver name; empty means "sqlite". Tests use
	// it to count statements.
	Driver string
	// Synchronous is the SQLite synchronous pragma; empty means "NORMAL", which
	// in WAL mode survives a process crash. "FULL" also survives power loss.
	Synchronous string
	// ReadOnly refuses every write to the save file.
	ReadOnly bool
}

// SQLite is a save file in WAL mode.
type SQLite struct {
	db     *sql.DB
	stmts  map[string]*sql.Stmt
	filter requestFilter
	buf    []byte
	ro     bool
}

// CreateSQLite makes a new save file. The path must not already exist.
func CreateSQLite(path string, meta Meta, opts SQLiteOptions) (*SQLite, error) {
	if _, err := os.Stat(path); err == nil {
		return nil, fmt.Errorf("store: %s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	s, err := openSQLite(path, opts)
	if err != nil {
		return nil, err
	}
	meta = meta.identified()
	var forkStep any
	if meta.ForkStep != nil {
		forkStep = int64(*meta.ForkStep)
	}
	err = s.inTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO meta VALUES (?, ?, ?, ?, ?, ?, ?)`, strconv.FormatUint(meta.WorldSeed, 10), HashVersion,
			meta.CreatedAt, meta.RunID, orNull(meta.ParentRunID), forkStep, orNull(meta.ForkNote))
		return err
	})
	if err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

// OpenSQLite opens an existing save file.
func OpenSQLite(path string, opts SQLiteOptions) (*SQLite, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	s, err := openSQLite(path, opts)
	if err != nil {
		return nil, err
	}
	m, err := s.Meta()
	if err == nil && m.HashVersion != HashVersion {
		err = fmt.Errorf("store: save file uses hash version %q, this binary uses %q", m.HashVersion, HashVersion)
	}
	if err == nil && !opts.ReadOnly {
		_, err = s.db.Exec(observerSchema)
	}
	if err == nil {
		err = s.loadFilter()
	}
	if err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

func openSQLite(path string, opts SQLiteOptions) (*SQLite, error) {
	if opts.Driver == "" {
		opts.Driver = "sqlite"
	}
	if opts.Synchronous == "" {
		opts.Synchronous = "NORMAL"
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	pragmas := []string{"busy_timeout(5000)", "cache_size(-65536)"}
	if opts.ReadOnly {
		pragmas = append(pragmas, "query_only(1)")
	} else {
		pragmas = append(pragmas, "journal_mode(WAL)", "synchronous("+opts.Synchronous+")")
	}
	q := url.Values{"_pragma": pragmas}
	dsn := (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: q.Encode()}).String()
	db, err := sql.Open(opts.Driver, dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: opening %s: %w", path, err)
	}
	return &SQLite{db: db, stmts: map[string]*sql.Stmt{}, ro: opts.ReadOnly}, nil
}

// Close stores the request filter and closes the file.
func (s *SQLite) Close() error {
	err := s.saveFilter()
	for _, st := range s.stmts {
		st.Close()
	}
	return errors.Join(err, s.db.Close())
}

func (s *SQLite) inTx(f func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// writer executes cached prepared statements inside one transaction and keeps
// the first error.
type writer struct {
	s     *SQLite
	tx    *sql.Tx
	stmts map[string]*sql.Stmt
	err   error
}

func (w *writer) exec(query string, args ...any) {
	if w.err != nil {
		return
	}
	st := w.stmts[query]
	if st == nil {
		base := w.s.stmts[query]
		if base == nil {
			if base, w.err = w.s.db.Prepare(query); w.err != nil {
				return
			}
			w.s.stmts[query] = base
		}
		st = w.tx.Stmt(base)
		w.stmts[query] = st
	}
	_, w.err = st.Exec(args...)
}

func (w *writer) json(v any) string {
	b, err := json.Marshal(v)
	if err != nil && w.err == nil {
		w.err = err
	}
	return string(b)
}

func (w *writer) encodeMap(m map[string]abi.Value) []byte {
	return abi.AppendMap(nil, m)
}

// Write persists all commits in exactly one transaction, touching only the
// rows listed in them.
func (s *SQLite) Write(commits ...*Commit) error {
	err := s.inTx(func(tx *sql.Tx) error {
		w := &writer{s: s, tx: tx, stmts: map[string]*sql.Stmt{}}
		for _, c := range commits {
			w.commit(c)
		}
		return w.err
	})
	if err != nil {
		return fmt.Errorf("store: commit: %w", err)
	}
	for _, c := range commits {
		for i := range c.Inputs {
			if r := &c.Inputs[i]; isRequest(r) {
				s.filter.add(r.ActorID, r.RequestID)
			}
		}
	}
	return nil
}

func (w *writer) commit(c *Commit) {
	for _, v := range c.Versions {
		w.exec(`INSERT INTO cartridge_versions (from_step, cartridge_hash, engine_version, starlark_version, bundle_blob)
			VALUES (?, ?, ?, ?, ?)`, int64(v.FromStep), v.CartridgeHash, v.EngineVersion, v.StarlarkVersion, nonNil(v.Bundle))
	}
	for i := range c.Inputs {
		w.input(&c.Inputs[i])
	}
	if r := c.Step; r != nil {
		w.exec(`INSERT INTO steps VALUES (?, ?, ?, ?, ?)`,
			int64(r.Step), int64(r.Time), r.StepKind, r.StateHash[:], r.EventsHash[:])
	}
	for _, ch := range c.Changes {
		w.change(ch, c.PromptVerbs)
	}
	for i := range c.Events {
		r := &c.Events[i]
		var causes any
		if len(r.Event.CausedBy) > 0 {
			causes = w.json(r.Event.CausedBy)
		}
		w.exec(`INSERT INTO chronicle_events (seq, step, time, event_id, type, visibility, salience, caused_by_json, payload)
			VALUES ((SELECT COALESCE(MAX(seq), 0) + 1 FROM chronicle_events), ?, ?, ?, ?, ?, ?, ?, ?)`, int64(r.Step), int64(r.Time), r.Event.EventID, r.Event.Type,
			w.json(r.Event.Visibility), r.Event.Salience, causes, w.encodeMap(r.Event.Payload))
		for _, scope := range r.Event.Visibility {
			w.exec(`INSERT INTO chronicle_scopes SELECT ?, seq FROM chronicle_events WHERE event_id = ?`, scope, r.Event.EventID)
		}
	}
	for i := range c.Audit {
		r := &c.Audit[i]
		var muts, evs any
		if len(r.Mutations) > 0 {
			muts = w.json(r.Mutations)
		}
		if len(r.Events) > 0 {
			evs = w.json(r.Events)
		}
		w.exec(`INSERT INTO engine_audit_log (step, kind, batch_id, actor_id, mutations, events, detail)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, int64(r.Step), r.Kind, r.BatchID, r.ActorID, muts, evs, r.Detail)
	}
	for i := range c.Views {
		v := &c.Views[i]
		w.exec(`INSERT INTO actor_views VALUES (?, ?, ?, ?) ON CONFLICT (step, actor_id)
			DO UPDATE SET view_hash = excluded.view_hash, snapshot_zstd = excluded.snapshot_zstd
			WHERE NOT EXISTS (SELECT 1 FROM input_log i WHERE i.actor_id = excluded.actor_id AND i.request_id <> ''
				AND i.kind IN ('action', 'bot_action') AND i.basis_step = excluded.step AND i.observed_view_hash = actor_views.view_hash)`,
			int64(v.Step), v.ActorID, v.Hash, zstdEncoder().EncodeAll(v.Snapshot, nil))
	}
	for i := range c.Reads {
		r := &c.Reads[i]
		w.exec(`INSERT INTO actor_resource_reads (step, actor_id, resource_uri, query_json, result_hash) VALUES (?, ?, ?, ?, ?)`,
			int64(r.Step), r.ActorID, r.URI, r.Query, r.ResultHash)
	}
	if cp := c.Checkpoint; cp != nil {
		w.exec(`INSERT INTO checkpoints VALUES (?, ?, ?, ?)`, int64(cp.Step), int64(cp.Time), cp.StateHash[:], cp.Blob)
	}
}

func (w *writer) input(r *InputRow) {
	var resolved, result, viewHash any
	if r.ObservedViewHash != nil {
		viewHash = r.ObservedViewHash
	}
	if r.Status != StatusPending {
		resolved = int64(r.ResolvedStep)
	}
	if r.Result != nil {
		result = string(r.Result)
	}
	w.exec(`INSERT INTO input_log VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (arrival_seq) DO UPDATE SET
			resolved_step = excluded.resolved_step, status = excluded.status, result_json = excluded.result_json`,
		int64(r.ArrivalSeq), int64(r.Step), resolved, r.RequestID, int64(r.BasisStep), r.ActorID, r.Role,
		r.Kind, r.Verb, w.encodeMap(r.Args), r.Status, result, orNull(r.Rationale), orNull(r.ModelID), viewHash)
}

func (w *writer) change(c Change, promptVerbs map[string][]string) {
	switch r := c.Rec.(type) {
	case *abi.Entity:
		w.exec(`INSERT INTO entities VALUES (?, ?, ?, ?, ?) ON CONFLICT (id) DO UPDATE SET
			kind = excluded.kind, owner_role = excluded.owner_role, tags = excluded.tags, props = excluded.props`,
			r.ID, r.Kind, r.OwnerRole, w.json(r.Tags), w.encodeMap(r.Props))
	case *abi.Relation:
		w.exec(`INSERT INTO relations VALUES (?, ?, ?, ?)
			ON CONFLICT (from_id, rel_type, to_id) DO UPDATE SET meta = excluded.meta`,
			r.FromID, r.RelType, r.ToID, w.encodeMap(r.Meta))
	case *abi.ActorRecord:
		w.exec(`INSERT INTO actors VALUES (?, ?, ?, ?) ON CONFLICT (actor_id) DO UPDATE SET
			role = excluded.role, entity_id = excluded.entity_id, active = excluded.active`,
			r.ActorID, r.Role, r.EntityID, r.Active)
	case *abi.ScheduledEvent:
		w.exec(`INSERT INTO scheduled_events VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (event_id) DO UPDATE SET
			due_time = excluded.due_time, scheduled_seq = excluded.scheduled_seq, hook_name = excluded.hook_name,
			target_entity_id = excluded.target_entity_id, caused_by_json = excluded.caused_by_json, payload = excluded.payload`,
			r.EventID, int64(r.DueTime), int64(r.ScheduledSeq), r.HookName, r.TargetEntityID, w.json(r.CausedBy), w.encodeMap(r.Payload))
	case *abi.EngineState:
		w.exec(`INSERT INTO engine_state VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (key) DO UPDATE SET
			scheduled_seq = excluded.scheduled_seq, alloc_seq = excluded.alloc_seq, event_seq = excluded.event_seq,
			prompt_steps = excluded.prompt_steps, prompt_verbs = excluded.prompt_verbs`,
			abi.EngineStateKey, int64(r.ScheduledSeq), int64(r.AllocSeq), int64(r.EventSeq), w.json(r.PromptSteps), w.json(promptVerbs))
	case nil:
		switch c.Tag {
		case abi.TagEntity:
			w.exec(`DELETE FROM entities WHERE id = ?`, c.ID)
		case abi.TagRelation:
			from, relType, to := splitRelationID(c.ID)
			w.exec(`DELETE FROM relations WHERE from_id = ? AND rel_type = ? AND to_id = ?`, from, relType, to)
		case abi.TagScheduledEvent:
			w.exec(`DELETE FROM scheduled_events WHERE event_id = ?`, c.ID)
		}
	}
}

// orNull stores an absent text as NULL.
func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nonNil(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// ---- reads ----

func query[T any](s *SQLite, scan func(rows *sql.Rows) (T, error), q string, args ...any) ([]T, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *SQLite) Meta() (Meta, error) {
	var m Meta
	var seed string
	var run, parent, note sql.NullString
	var step sql.NullInt64
	err := s.db.QueryRow(`SELECT world_seed, hash_version, created_at, run_id, parent_run_id, fork_step, fork_note FROM meta`).
		Scan(&seed, &m.HashVersion, &m.CreatedAt, &run, &parent, &step, &note)
	if err != nil {
		return m, fmt.Errorf("store: reading meta: %w", err)
	}
	m.RunID, m.ParentRunID, m.ForkNote = run.String, parent.String, note.String
	if step.Valid {
		n := uint64(step.Int64)
		m.ForkStep = &n
	}
	m.WorldSeed, err = strconv.ParseUint(seed, 10, 64)
	return m, err
}

func (s *SQLite) Versions() ([]CartridgeVersion, error) {
	return query(s, func(r *sql.Rows) (v CartridgeVersion, err error) {
		return v, r.Scan(asInt(&v.FromStep), &v.CartridgeHash, &v.EngineVersion, &v.StarlarkVersion, &v.Bundle)
	}, `SELECT from_step, cartridge_hash, engine_version, starlark_version, bundle_blob FROM cartridge_versions ORDER BY version_seq`)
}

// asInt scans a signed SQLite integer into the uint64 it was stored from.
func asInt(p *uint64) sql.Scanner { return (*u64)(p) }

type u64 uint64

func (u *u64) Scan(src any) error {
	switch v := src.(type) {
	case int64:
		*u = u64(v)
	case nil:
		*u = 0
	default:
		return fmt.Errorf("store: expected integer, got %T", src)
	}
	return nil
}

// Scan implements sql.Scanner for hash columns.
func (d *Digest) Scan(src any) error {
	b, ok := src.([]byte)
	if !ok || len(b) != len(d) {
		return fmt.Errorf("store: bad digest column %T", src)
	}
	copy(d[:], b)
	return nil
}

func scanStep(r *sql.Rows) (v StepRow, err error) {
	return v, r.Scan(asInt(&v.Step), asInt(&v.Time), &v.StepKind, &v.StateHash, &v.EventsHash)
}

func (s *SQLite) Steps(from, to uint64) ([]StepRow, error) {
	return query(s, scanStep, `SELECT * FROM steps WHERE step BETWEEN ? AND ? ORDER BY step`, int64(from), int64(to))
}

func (s *SQLite) LastStep() (StepRow, error) {
	rows, err := query(s, scanStep, `SELECT * FROM steps ORDER BY step DESC LIMIT 1`)
	if err != nil {
		return StepRow{}, err
	}
	if len(rows) == 0 {
		return StepRow{}, ErrNoSteps
	}
	return rows[0], nil
}

func scanInput(r *sql.Rows) (v InputRow, err error) {
	var args []byte
	var result, rationale, model sql.NullString
	if err = r.Scan(asInt(&v.ArrivalSeq), asInt(&v.Step), asInt(&v.ResolvedStep), &v.RequestID, asInt(&v.BasisStep),
		&v.ActorID, &v.Role, &v.Kind, &v.Verb, &args, &v.Status, &result, &rationale, &model, &v.ObservedViewHash); err != nil {
		return v, err
	}
	v.Rationale, v.ModelID = rationale.String, model.String
	if result.Valid {
		v.Result = json.RawMessage(result.String)
	}
	v.Args, err = abi.DecodeMap(args)
	return v, err
}

func (s *SQLite) InputsAfter(seq uint64, limit int) ([]InputRow, error) {
	return query(s, scanInput, `SELECT * FROM input_log WHERE arrival_seq > ? ORDER BY arrival_seq LIMIT ?`, int64(seq), limit)
}

func (s *SQLite) PendingInputs() ([]InputRow, error) {
	return query(s, scanInput, `SELECT * FROM input_log WHERE status = 'pending' ORDER BY arrival_seq`)
}

func (s *SQLite) ConnectionInputs() ([]InputRow, error) {
	return query(s, scanInput, `SELECT * FROM input_log WHERE kind = 'connection' AND status <> 'rejected' ORDER BY arrival_seq`)
}

func (s *SQLite) LastArrival() (uint64, error) {
	var n uint64
	return n, s.db.QueryRow(`SELECT MAX(arrival_seq) FROM input_log`).Scan(asInt(&n))
}

// FindRequest looks up an idempotency key. Keys that were never logged are
// answered from an in-memory filter without touching SQLite.
func (s *SQLite) FindRequest(actorID, requestID string) (InputRow, bool, error) {
	if !s.filter.mayContain(actorID, requestID) {
		return InputRow{}, false, nil
	}
	rows, err := query(s, scanInput, `SELECT * FROM input_log WHERE actor_id = ? AND request_id = ?
		AND request_id <> '' AND kind IN ('action', 'bot_action')`, actorID, requestID)
	if err != nil || len(rows) == 0 {
		return InputRow{}, false, err
	}
	return rows[0], true, nil
}

func (s *SQLite) FindControl(actorID, controlID string) (InputRow, bool, error) {
	rows, err := query(s, scanInput, `SELECT * FROM input_log WHERE actor_id = ? AND request_id = ?
		AND request_id <> '' AND kind = 'control' ORDER BY arrival_seq DESC LIMIT 1`, actorID, controlID)
	if err != nil || len(rows) == 0 {
		return InputRow{}, false, err
	}
	return rows[0], true, nil
}

func (s *SQLite) Audit(from, to uint64) ([]AuditRow, error) {
	return query(s, func(r *sql.Rows) (v AuditRow, err error) {
		var muts, evs sql.NullString
		if err = r.Scan(asInt(&v.Step), &v.Kind, &v.BatchID, &v.ActorID, &muts, &evs, &v.Detail); err != nil {
			return v, err
		}
		if muts.Valid {
			if err = json.Unmarshal([]byte(muts.String), &v.Mutations); err != nil {
				return v, err
			}
		}
		if evs.Valid {
			err = json.Unmarshal([]byte(evs.String), &v.Events)
		}
		return v, err
	}, `SELECT step, kind, batch_id, actor_id, mutations, events, detail FROM engine_audit_log
		WHERE step BETWEEN ? AND ? ORDER BY step, audit_seq`, int64(from), int64(to))
}

func scanEvent(r *sql.Rows) (v EventRow, err error) {
	var vis string
	var causes sql.NullString
	var payload []byte
	if err = r.Scan(asInt(&v.Step), asInt(&v.Time), &v.Event.EventID, &v.Event.Type, &vis, &v.Event.Salience, &causes, &payload); err != nil {
		return v, err
	}
	if err = json.Unmarshal([]byte(vis), &v.Event.Visibility); err != nil {
		return v, err
	}
	if causes.Valid {
		if err = json.Unmarshal([]byte(causes.String), &v.Event.CausedBy); err != nil {
			return v, err
		}
	}
	v.Event.Payload, err = abi.DecodeMap(payload)
	return v, err
}

const eventCols = `step, time, event_id, type, visibility, salience, caused_by_json, payload`

func (s *SQLite) Events(from, to uint64) ([]EventRow, error) {
	return query(s, scanEvent, `SELECT `+eventCols+` FROM chronicle_events WHERE step BETWEEN ? AND ? ORDER BY seq`,
		int64(from), int64(to))
}

func (s *SQLite) Chronicle(scopes []string, since uint64, limit int) ([]ActorEvent, error) {
	in := `(?` + strings.Repeat(`, ?`, len(scopes)-1) + `)`
	args := make([]any, 0, len(scopes)+2)
	for _, sc := range scopes {
		args = append(args, sc)
	}
	rows, err := query(s, scanEvent, `SELECT `+eventCols+` FROM chronicle_events WHERE seq IN (
		SELECT DISTINCT seq FROM chronicle_scopes WHERE scope IN `+in+` ORDER BY seq LIMIT ? OFFSET ?) ORDER BY seq`,
		append(args, limit, int64(since))...)
	if err != nil {
		return nil, err
	}
	// Find which of the page's causes are visible with one query of indexed
	// event_id lookups.
	var causes []string
	for i := range rows {
		causes = append(causes, rows[i].Event.CausedBy...)
	}
	visible := map[string]bool{}
	if len(causes) > 0 {
		list, err := json.Marshal(causes)
		if err != nil {
			return nil, err
		}
		ids, err := query(s, func(r *sql.Rows) (id string, err error) { return id, r.Scan(&id) },
			`SELECT e.event_id FROM json_each(?) j CROSS JOIN chronicle_events e ON e.event_id = j.value
			WHERE EXISTS (SELECT 1 FROM chronicle_scopes c WHERE c.seq = e.seq AND c.scope IN `+in+`)`,
			append([]any{string(list)}, args[:len(scopes)]...)...)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			visible[id] = true
		}
	}
	out := make([]ActorEvent, len(rows))
	for i := range rows {
		out[i] = actorEvent(since+uint64(i)+1, &rows[i])
		out[i].CausedBy = keepVisible(out[i].CausedBy, visible)
	}
	return out, nil
}

// in returns the placeholders and arguments of an IN list.
func in(ss []string) (string, []any) {
	args := make([]any, len(ss))
	for i, s := range ss {
		args[i] = s
	}
	return `(` + strings.TrimSuffix(strings.Repeat(`?, `, len(ss)), `, `) + `)`, args
}

func (s *SQLite) ChronicleSeqAt(scopes []string, step uint64) (n uint64, err error) {
	list, args := in(scopes)
	return n, s.db.QueryRow(`SELECT COUNT(DISTINCT seq) FROM chronicle_scopes WHERE scope IN `+list+` AND seq <=
		COALESCE((SELECT MAX(seq) FROM chronicle_events WHERE step =
			(SELECT MAX(step) FROM chronicle_events WHERE step <= ?)), 0)`, append(args, int64(step))...).Scan(asInt(&n))
}

func (s *SQLite) VisibleEvents(scopes, types []string, after uint64, limit int) ([]EventRow, uint64, error) {
	scopeList, args := in(scopes)
	typeList, typeArgs := in(types)
	args = append(append(append(args, typeArgs...), int64(after)), limit)
	rows, err := query(s, scanEvent, `SELECT `+eventCols+` FROM chronicle_events e WHERE EXISTS (
		SELECT 1 FROM chronicle_scopes c WHERE c.seq = e.seq AND c.scope IN `+scopeList+`)
		AND type IN `+typeList+` AND seq > ? ORDER BY seq LIMIT ?`, args...)
	if err != nil || len(rows) == 0 {
		return nil, after, err
	}
	err = s.db.QueryRow(`SELECT seq FROM chronicle_events WHERE event_id = ?`, rows[len(rows)-1].Event.EventID).Scan(asInt(&after))
	return rows, after, err
}

// observed reads one of the observer tables, which a save file opened read-only
// may still lack.
func observed[T any](s *SQLite, table string, scan func(*sql.Rows) (T, error), from, to uint64) ([]T, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil || n == 0 {
		return nil, err
	}
	return query(s, scan, `SELECT * FROM `+table+` WHERE step BETWEEN ? AND ? ORDER BY rowid`, int64(from), int64(to))
}

func (s *SQLite) ActorViews(from, to uint64) ([]ViewRow, error) {
	return observed(s, "actor_views", func(r *sql.Rows) (v ViewRow, err error) {
		var packed []byte
		if err = r.Scan(asInt(&v.Step), &v.ActorID, &v.Hash, &packed); err != nil {
			return v, err
		}
		v.Snapshot, err = zstdDecoder().DecodeAll(packed, nil)
		return v, err
	}, from, to)
}

func (s *SQLite) ResourceReads(from, to uint64) ([]ReadRow, error) {
	return observed(s, "actor_resource_reads", func(r *sql.Rows) (v ReadRow, err error) {
		var id int64
		return v, r.Scan(&id, asInt(&v.Step), &v.ActorID, &v.URI, &v.Query, &v.ResultHash)
	}, from, to)
}

// Actors reads the actor records, sorted by ID.
func (s *SQLite) Actors() ([]abi.ActorRecord, error) {
	return query(s, func(r *sql.Rows) (a abi.ActorRecord, err error) {
		return a, r.Scan(&a.ActorID, &a.Role, &a.EntityID, &a.Active)
	}, `SELECT actor_id, role, entity_id, active FROM actors ORDER BY actor_id`)
}

// Counts summarizes the size of a save file. Pending counts actions, not the
// controls and connections that wait for the next step to consume them.
type Counts struct {
	Entities, Relations, Scheduled, Events, Inputs, Pending, Checkpoints uint64
}

// Counts reads the size of the live world and of the logs.
func (s *SQLite) Counts() (c Counts, err error) {
	return c, s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM entities), (SELECT COUNT(*) FROM relations),
		(SELECT COUNT(*) FROM scheduled_events), (SELECT COUNT(*) FROM chronicle_events), (SELECT COUNT(*) FROM input_log),
		(SELECT COUNT(*) FROM input_log WHERE status = 'pending' AND kind IN ('action', 'bot_action')), (SELECT COUNT(*) FROM checkpoints)`).
		Scan(asInt(&c.Entities), asInt(&c.Relations), asInt(&c.Scheduled), asInt(&c.Events), asInt(&c.Inputs), asInt(&c.Pending), asInt(&c.Checkpoints))
}

func (s *SQLite) CheckpointSteps() ([]uint64, error) {
	return query(s, func(r *sql.Rows) (n uint64, err error) { return n, r.Scan(asInt(&n)) },
		`SELECT step FROM checkpoints ORDER BY step`)
}

func (s *SQLite) Checkpoint(step uint64) (*Checkpoint, error) {
	var c Checkpoint
	err := s.db.QueryRow(`SELECT * FROM checkpoints WHERE step = ?`, int64(step)).
		Scan(asInt(&c.Step), asInt(&c.Time), &c.StateHash, &c.Blob)
	if err != nil {
		return nil, fmt.Errorf("store: checkpoint %d: %w", step, err)
	}
	return &c, nil
}

// LoadState reads the live tables in O(world), without replaying history, and
// checks the result against the last recorded state hash.
func (s *SQLite) LoadState() (*State, error) {
	last, err := s.LastStep()
	if err != nil {
		return nil, err
	}
	st := &State{Graph: NewWorldGraph(), PromptVerbs: map[string][]string{}}
	load := func(q string, scan func(r *sql.Rows) (any, error)) {
		if err != nil {
			return
		}
		var recs []any
		recs, err = query(s, scan, q)
		for _, rec := range recs {
			st.Graph.load(rec)
		}
	}
	load(`SELECT id, kind, owner_role, tags, props FROM entities ORDER BY id`, func(r *sql.Rows) (any, error) {
		e := &abi.Entity{}
		var tags string
		var props []byte
		if err := r.Scan(&e.ID, &e.Kind, &e.OwnerRole, &tags, &props); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(tags), &e.Tags); err != nil {
			return nil, err
		}
		var err error
		e.Props, err = abi.DecodeMap(props)
		return e, err
	})
	load(`SELECT from_id, rel_type, to_id, meta FROM relations ORDER BY from_id, rel_type, to_id`, func(r *sql.Rows) (any, error) {
		e := &abi.Relation{}
		var meta []byte
		if err := r.Scan(&e.FromID, &e.RelType, &e.ToID, &meta); err != nil {
			return nil, err
		}
		var err error
		e.Meta, err = abi.DecodeMap(meta)
		return e, err
	})
	if err == nil {
		var actors []abi.ActorRecord
		actors, err = s.Actors()
		for i := range actors {
			st.Graph.load(&actors[i])
		}
	}
	load(`SELECT * FROM scheduled_events`, func(r *sql.Rows) (any, error) {
		e := &abi.ScheduledEvent{}
		var causes string
		var payload []byte
		if err := r.Scan(&e.EventID, asInt(&e.DueTime), asInt(&e.ScheduledSeq), &e.HookName, &e.TargetEntityID, &causes, &payload); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(causes), &e.CausedBy); err != nil {
			return nil, err
		}
		var err error
		e.Payload, err = abi.DecodeMap(payload)
		return e, err
	})
	load(`SELECT scheduled_seq, alloc_seq, event_seq, prompt_steps, prompt_verbs FROM engine_state`, func(r *sql.Rows) (any, error) {
		e := &abi.EngineState{}
		var steps, verbs string
		if err := r.Scan(asInt(&e.ScheduledSeq), asInt(&e.AllocSeq), asInt(&e.EventSeq), &steps, &verbs); err != nil {
			return nil, err
		}
		return e, errors.Join(json.Unmarshal([]byte(steps), &e.PromptSteps), json.Unmarshal([]byte(verbs), &st.PromptVerbs))
	})
	if err != nil {
		return nil, fmt.Errorf("store: loading live state: %w", err)
	}
	return st, st.checkRow(s, last.Step)
}

// ---- request filter ----

// requestFilter is a fixed-size Bloom filter over logged idempotency keys. It
// keeps memory flat over any history length while proving most new keys new.
type requestFilter struct {
	bits []byte
}

const filterBytes = 1 << 21

func filterProbes(actorID, requestID string) (h1, h2 uint64) {
	h := fnv.New64a()
	h.Write([]byte(actorID))
	h.Write([]byte{0})
	h.Write([]byte(requestID))
	h1 = h.Sum64()
	h.Write([]byte{1})
	return h1, h.Sum64() | 1
}

func (f *requestFilter) add(actorID, requestID string) {
	if f.bits == nil {
		f.bits = make([]byte, filterBytes)
	}
	h1, h2 := filterProbes(actorID, requestID)
	for i := range uint64(4) {
		bit := (h1 + i*h2) % (filterBytes * 8)
		f.bits[bit/8] |= 1 << (bit % 8)
	}
}

func (f *requestFilter) mayContain(actorID, requestID string) bool {
	if f.bits == nil {
		return false
	}
	h1, h2 := filterProbes(actorID, requestID)
	for i := range uint64(4) {
		bit := (h1 + i*h2) % (filterBytes * 8)
		if f.bits[bit/8]&(1<<(bit%8)) == 0 {
			return false
		}
	}
	return true
}

// saveFilter stores the filter with the last arrival_seq it covers, so reopening
// only scans inputs logged after it.
func (s *SQLite) saveFilter() error {
	if s.filter.bits == nil || s.ro {
		return nil
	}
	return s.inTx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT OR REPLACE INTO request_filter
			SELECT 1, COALESCE(MAX(arrival_seq), 0), ? FROM input_log`, s.filter.bits)
		return err
	})
}

func (s *SQLite) loadFilter() error {
	var through uint64
	err := s.db.QueryRow(`SELECT through, bits FROM request_filter`).Scan(asInt(&through), &s.filter.bits)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if len(s.filter.bits) != filterBytes { // absent, or sized by another version: rebuild it
		s.filter.bits, through = nil, 0
	}
	rows, err := s.db.Query(`SELECT actor_id, request_id FROM input_log
		WHERE arrival_seq > ? AND request_id <> '' AND kind IN ('action', 'bot_action')`, int64(through))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var a, r string
		if err := rows.Scan(&a, &r); err != nil {
			return err
		}
		s.filter.add(a, r)
	}
	return rows.Err()
}
