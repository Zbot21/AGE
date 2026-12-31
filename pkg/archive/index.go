package archive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
	_ "modernc.org/sqlite" // pure-Go driver
)

// gameEnd is the type of the event with which a cartridge says how a run ended.
const gameEnd = "game_end"

// The sidecar <db>.ageidx holds what the save file has no index for. It can be
// deleted at any time.
const (
	indexSuffix = ".ageidx"
	indexApp    = 0x41474549 // application_id: "AGEI"
	indexFormat = 1          // user_version; a file with another is built anew
	indexWait   = 3000       // ms to wait for another process that writes it
)

const indexSchema = `
CREATE TABLE progress ( -- exactly one row
	run_id TEXT NOT NULL, step INTEGER NOT NULL, state_hash BLOB NOT NULL, -- through which step, -1 at first
	event_rowid INTEGER NOT NULL, audit_seq INTEGER NOT NULL, read_id INTEGER NOT NULL,
	omitted INTEGER NOT NULL, game_end TEXT NOT NULL); -- whether the audit log lacks changes; event_id
CREATE TABLE steps (step INTEGER PRIMARY KEY, time INTEGER NOT NULL, step_kind TEXT NOT NULL,
	event_count INTEGER NOT NULL, max_salience INTEGER NOT NULL);
CREATE TABLE edges (parent_event_id TEXT NOT NULL, child_event_id TEXT NOT NULL, child_step INTEGER NOT NULL,
	child_salience INTEGER NOT NULL, PRIMARY KEY (parent_event_id, child_event_id)) WITHOUT ROWID;
CREATE TABLE reads (actor_id TEXT NOT NULL, step INTEGER NOT NULL, id INTEGER NOT NULL, PRIMARY KEY (actor_id, step, id)) WITHOUT ROWID;
CREATE TABLE roles (actor_id TEXT NOT NULL, step INTEGER NOT NULL, seq INTEGER NOT NULL, -- seq orders changes of one step
	role TEXT NOT NULL, active INTEGER NOT NULL, PRIMARY KEY (actor_id, step, seq)) WITHOUT ROWID;
`

// index is the sidecar, or the same tables in memory.
type index struct {
	db *sql.DB // with one connection, so a query must be over before the next
}

type progress struct {
	runID        string
	step         int64
	stateHash    []byte
	event, audit int64
	read         int64
	omitted      bool
	gameEnd      string
}

// openIndex brings the index up to date, and opens it before the first time. The
// sidecar is shared with other processes. If it cannot be used or written, this
// reader goes on with an index of its own in memory.
func (r *Reader) openIndex() error {
	if r.ix != nil {
		err := r.ix.update(r)
		if err == nil || r.ix.inMemory() {
			return err
		}
		r.ix.db.Close()
		r.ix = nil
	} else if ix, err := openSidecar(r.path + indexSuffix); err == nil {
		if err = ix.update(r); err == nil {
			r.ix = ix
			return nil
		}
		ix.db.Close()
	}
	db, err := openIndexDB(":memory:")
	if err != nil {
		return err
	}
	ix := &index{db}
	if err := ix.update(r); err != nil {
		return errors.Join(err, db.Close())
	}
	r.ix = ix
	return nil
}

func openIndexDB(dsn string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func (ix *index) inMemory() bool {
	var seq int
	var name, file string
	err := ix.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file)
	return err == nil && file == ""
}

var (
	errNotOurs = errors.New("archive: the file is not an index")
	errAhead   = errors.New("archive: the index is of a later copy of this run")
)

func openSidecar(path string) (*index, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(abs)
	fresh := errors.Is(err, os.ErrNotExist)
	if !fresh && (err != nil || !info.Mode().IsRegular()) {
		return nil, errors.Join(errNotOurs, err)
	}
	q := url.Values{"_pragma": {fmt.Sprintf("busy_timeout(%d)", indexWait), "synchronous(NORMAL)"}, "_txlock": {"immediate"}}
	db, err := openIndexDB((&url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	var app, tables int
	err = db.QueryRow(`SELECT (SELECT application_id FROM pragma_application_id), (SELECT COUNT(*) FROM sqlite_master)`).Scan(&app, &tables)
	if err == nil && app != indexApp && tables > 0 {
		err = errNotOurs
	}
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &index{db}, nil
}

type queryer interface {
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
}

// progress returns how far the index goes, or nil if it has to be built anew.
func (ix *index) progress(db queryer, r *Reader) (*progress, error) {
	var version, tables int
	if err := db.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version), (SELECT COUNT(*) FROM sqlite_master WHERE name = 'progress')`).Scan(&version, &tables); err != nil {
		return nil, err
	}
	if version != indexFormat || tables == 0 {
		return nil, nil
	}
	var p progress
	if err := db.QueryRow(`SELECT * FROM progress`).Scan(&p.runID, &p.step, &p.stateHash, &p.event, &p.audit, &p.read, &p.omitted, &p.gameEnd); err != nil {
		return nil, err
	}
	if p.runID != r.meta.RunID {
		return nil, nil
	}
	if p.step >= 0 {
		rows, err := r.b.Steps(uint64(p.step), uint64(p.step))
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return nil, errAhead
		}
		if !bytes.Equal(rows[0].StateHash[:], p.stateHash) {
			return nil, nil // another run, or this one before it was forked or copied over
		}
	}
	return &p, nil
}

// update appends what the save file has got since the last time. All that it reads
// is never changed once written, and is complete up to the last step.
func (ix *index) update(r *Reader) error {
	// Most of the time there is nothing to do, and then no lock is needed.
	p, last, lastRead, err := ix.compare(ix.db, r)
	if err != nil || p != nil && p.step == int64(last.Step) && p.read >= lastRead {
		return err
	}
	tx, err := ix.db.BeginTx(context.Background(), nil) // BEGIN IMMEDIATE: one writer at a time
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if p, last, lastRead, err = ix.compare(tx, r); err != nil { // another process may have been faster
		return err
	}
	if p == nil {
		if p, err = ix.reset(tx, r); err != nil {
			return err
		}
	}
	if err := ix.append(tx, r, p, last, lastRead); err != nil {
		return err
	}
	return tx.Commit()
}

// compare returns how far the index goes and, looked up after that so that it can
// only be further, how far the save file does.
func (ix *index) compare(db queryer, r *Reader) (p *progress, last store.StepRow, lastRead int64, err error) {
	if p, err = ix.progress(db, r); err != nil {
		return p, last, 0, err
	}
	if last, err = r.b.LastStep(); err != nil {
		return p, last, 0, err
	}
	has, err := r.hasTable("actor_resource_reads")
	if err == nil && has {
		err = r.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM actor_resource_reads`).Scan(&lastRead)
	}
	return p, last, lastRead, err
}

func (ix *index) reset(tx *sql.Tx, r *Reader) (*progress, error) {
	for _, table := range []string{"progress", "steps", "edges", "reads", "roles"} {
		if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + table); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(indexSchema + fmt.Sprintf(`PRAGMA application_id = %d; PRAGMA user_version = %d;`, indexApp, indexFormat)); err != nil {
		return nil, err
	}
	p := &progress{runID: r.meta.RunID, step: -1, stateHash: []byte{}}
	_, err := tx.Exec(`INSERT INTO progress VALUES (?, ?, ?, 0, 0, 0, 0, '')`, p.runID, p.step, p.stateHash)
	return p, err
}

// A page of rows ends the read transaction on the save file, so that a run that is
// going on can keep its -wal short.
const indexPage = 5000

func (ix *index) append(tx *sql.Tx, r *Reader, p *progress, last store.StepRow, lastRead int64) error {
	type sum struct{ events, salience int64 }
	insert := map[string]*sql.Stmt{}
	for table, args := range map[string]string{"steps": "?, ?, ?, ?, ?", "edges": "?, ?, ?, ?", "reads": "?, ?, ?", "roles": "?, ?, ?, ?, ?"} {
		st, err := tx.Prepare(`INSERT OR IGNORE INTO ` + table + ` VALUES (` + args + `)`)
		if err != nil {
			return err
		}
		defer st.Close()
		insert[table] = st
	}

	sums := map[int64]*sum{}
	written := p.step
	flush := func(through int64) error { // writes the steps whose events are all known
		for written < through {
			to := min(through, written+indexPage)
			rows, err := r.b.Steps(uint64(written+1), uint64(to))
			if err != nil {
				return err
			}
			for _, row := range rows {
				s := sums[int64(row.Step)]
				if s == nil {
					s = &sum{}
				}
				if _, err := insert["steps"].Exec(int64(row.Step), int64(row.Time), row.StepKind, s.events, s.salience); err != nil {
					return err
				}
				delete(sums, int64(row.Step))
			}
			written = to
		}
		return nil
	}
	for {
		n := 0
		var step int64
		err := each(r.db, func(rows *sql.Rows) error {
			n++
			var id, typ string
			var salience int64
			var causes sql.NullString
			if err := rows.Scan(&p.event, &step, &id, &typ, &salience, &causes); err != nil {
				return err
			}
			s := sums[step]
			if s == nil {
				s = &sum{}
				sums[step] = s
			}
			s.events, s.salience = s.events+1, max(s.salience, salience)
			if typ == gameEnd {
				p.gameEnd = id
			}
			if !causes.Valid {
				return nil
			}
			var parents []string
			if err := json.Unmarshal([]byte(causes.String), &parents); err != nil {
				return err
			}
			for _, parent := range parents {
				if _, err := insert["edges"].Exec(parent, id, step, salience); err != nil {
					return err
				}
			}
			return nil
		}, `SELECT rowid, step, event_id, type, salience, caused_by_json FROM chronicle_events
			WHERE rowid > ? AND step <= ? ORDER BY rowid LIMIT ?`, p.event, int64(last.Step), indexPage)
		if err != nil {
			return err
		}
		if n < indexPage {
			break
		}
		if err := flush(step - 1); err != nil {
			return err
		}
	}
	if err := flush(int64(last.Step)); err != nil {
		return err
	}
	if err := ix.appendRoles(r, p, last, insert["roles"]); err != nil {
		return err
	}
	if lastRead > p.read {
		err := each(r.db, func(rows *sql.Rows) error {
			var step int64
			var actor string
			if err := rows.Scan(&p.read, &step, &actor); err != nil {
				return err
			}
			_, err := insert["reads"].Exec(actor, step, p.read)
			return err
		}, `SELECT id, step, actor_id FROM actor_resource_reads WHERE id > ? ORDER BY id`, p.read)
		if err != nil {
			return err
		}
	}
	_, err := tx.Exec(`UPDATE progress SET step = ?, state_hash = ?, event_rowid = ?, audit_seq = ?, read_id = ?, omitted = ?, game_end = ?`,
		int64(last.Step), last.StateHash[:], p.event, p.audit, p.read, p.omitted, p.gameEnd)
	return err
}

// appendRoles takes the changes of actors from the audit log. Few rows have any, so
// only those with a promising text are decoded.
func (ix *index) appendRoles(r *Reader, p *progress, last store.StepRow, insert *sql.Stmt) error {
	from, seq := p.audit, int64(0)
	dec, err := zstdDecoder()
	if err != nil {
		return err
	}
	scan := func(step int64, order int64, chunk any) error {
		var raw []byte
		switch c := chunk.(type) {
		case string:
			if c == "" {
				p.omitted = true
				return nil
			}
			raw = []byte(c)
		case []byte:
			var err error
			if raw, err = dec.DecodeAll(c, nil); err != nil {
				return fmt.Errorf("archive: audit log of step %d: %w", step, err)
			}
		}
		if !bytes.Contains(raw, []byte(`"spawn_actor"`)) && !bytes.Contains(raw, []byte(`"retire_actor"`)) {
			return nil
		}
		var muts []struct {
			Op    string
			Actor *abi.ActorRecord
		}
		if err := json.Unmarshal(raw, &muts); err != nil {
			return fmt.Errorf("archive: audit log of step %d: %w", step, err)
		}
		for i, m := range muts {
			if m.Actor == nil || m.Op != "spawn_actor" && m.Op != "retire_actor" {
				continue
			}
			if _, err := insert.Exec(m.Actor.ActorID, step, order+int64(i), m.Actor.Role, m.Op == "spawn_actor"); err != nil {
				return err
			}
		}
		return nil
	}
	// The order within a step is that of the rows, then of their chunks, then of the
	// changes in a chunk, each with room for more than fit in.
	const chunkRoom, changeRoom = 1 << 12, 1 << 24
	first := map[int64]int64{} // the first audit_seq of the steps at hand
	order := func(step, seq, chunk int64) int64 {
		if _, ok := first[step]; !ok {
			first[step] = seq
		}
		return ((seq-first[step])*chunkRoom + chunk) * changeRoom
	}
	for page := int64(200); ; {
		n, before := int64(0), p.audit
		err := each(r.db, func(rows *sql.Rows) error {
			n++
			var step int64
			var chunk any
			if err := rows.Scan(&seq, &step, &chunk); err != nil {
				return err
			}
			p.audit = seq
			return scan(step, order(step, seq, 0), chunk)
		}, `SELECT audit_seq, step, mutations FROM engine_audit_log WHERE audit_seq > ? AND step <= ? ORDER BY audit_seq LIMIT ?`, before, int64(last.Step), page)
		if err != nil {
			return err
		}
		if n < page {
			break
		}
	}
	if has, err := r.hasTable("engine_audit_chunks"); err != nil || !has {
		return err
	}
	if p.audit == from {
		return nil
	}
	return each(r.db, func(rows *sql.Rows) error {
		var step, seq, idx int64
		var chunk any
		if err := rows.Scan(&step, &seq, &idx, &chunk); err != nil {
			return err
		}
		return scan(step, order(step, seq, idx), chunk)
	}, `SELECT step, audit_seq, chunk_idx, mutations FROM engine_audit_chunks WHERE step > ? AND step <= ? ORDER BY step, audit_seq, chunk_idx`, p.step, int64(last.Step))
}

// roles returns every change of every actor's record, oldest first, and whether the
// audit log has them all.
func (ix *index) roles() (map[string][]RoleChange, bool, error) {
	out := map[string][]RoleChange{}
	err := each(ix.db, func(rows *sql.Rows) error {
		var id string
		var c RoleChange
		if err := rows.Scan(&id, &c.Step, &c.Role, &c.Active); err != nil {
			return err
		}
		h := out[id]
		if !c.Active && len(h) > 0 { // retiring says nothing about the role
			c.Role = h[len(h)-1].Role
		}
		if n := len(h); n > 0 && h[n-1].Step == c.Step { // only what a step ends with
			h = h[:n-1]
		}
		if n := len(h); n == 0 || h[n-1].Role != c.Role || h[n-1].Active != c.Active {
			h = append(h, c)
		}
		out[id] = h
		return nil
	}, `SELECT actor_id, step, role, active FROM roles ORDER BY actor_id, step, seq`)
	if err != nil {
		return nil, false, err
	}
	var omitted bool
	err = ix.db.QueryRow(`SELECT omitted FROM progress`).Scan(&omitted)
	return out, !omitted, err
}

// roleAt returns an actor's role as of a step, or "", and whether the audit log has
// all changes.
func (ix *index) roleAt(step uint64, actorID string) (role string, whole bool, err error) {
	var omitted bool
	var found sql.NullString
	err = ix.db.QueryRow(`SELECT omitted, (SELECT role FROM roles WHERE actor_id = ? AND step <= ? AND active
		ORDER BY step DESC, seq DESC LIMIT 1) FROM progress`, actorID, int64(clamp(step))).Scan(&omitted, &found)
	return found.String, !omitted, err
}

func (ix *index) gameEnd() (id string, err error) {
	return id, ix.db.QueryRow(`SELECT game_end FROM progress`).Scan(&id)
}
