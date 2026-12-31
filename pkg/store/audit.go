package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Zbot21/AGE/pkg/abi"
)

// AuditMode says how the mutations of audit rows are kept. It has no effect on
// the simulation: hashes, inputs and events are the same under every mode.
type AuditMode string

const (
	AuditZstd AuditMode = "zstd" // compressed; also what an empty mode means
	AuditFull AuditMode = "full" // plain JSON
	// AuditOff leaves mutations out. States between checkpoints can then only
	// be rebuilt by replaying the input log.
	AuditOff AuditMode = "off"
)

// Valid reports whether m is a known mode.
func (m AuditMode) Valid() bool {
	return m == "" || m == AuditZstd || m == AuditFull || m == AuditOff
}

// ErrNoDeltas is wrapped by Reconstruct when the save file was recorded with
// AuditOff, so the state asked for is not in the audit log.
var ErrNoDeltas = errors.New("store: the audit log was recorded without mutations")

// auditSchema holds the further chunks of mutation lists too long for one row.
// It is also run on opening a save file made before chunking existed.
//
// The first chunk is in engine_audit_log.mutations itself. A chunk is a JSON
// array of whole mutations: as text it is plain, as a blob it is compressed with
// zstd. An empty text there means that the mutations were left out.
const auditSchema = `
CREATE TABLE IF NOT EXISTS engine_audit_chunks (
	step INTEGER NOT NULL, audit_seq INTEGER NOT NULL, chunk_idx INTEGER NOT NULL, mutations NOT NULL,
	PRIMARY KEY (step, audit_seq, chunk_idx)) WITHOUT ROWID;
`

// defaultAuditChunk is far below the size of about 1 GB at which SQLite refuses
// a value.
const defaultAuditChunk = 16 << 20

// chunks splits mutations into JSON arrays, each ending with the mutation that
// brings it to size bytes.
func chunks(muts []abi.Mutation, size int, yield func(chunk []byte)) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for i := range muts {
		if buf.Len() == 0 {
			buf.WriteByte('[')
		} else {
			buf.WriteByte(',')
		}
		if err := enc.Encode(&muts[i]); err != nil {
			return err
		}
		buf.Truncate(buf.Len() - 1) // the newline
		if buf.Len() >= size || i == len(muts)-1 {
			buf.WriteByte(']')
			yield(buf.Bytes())
			buf.Reset()
		}
	}
	return nil
}

func (w *writer) audit(r *AuditRow, mode AuditMode) {
	var evs any
	if len(r.Events) > 0 {
		evs = w.json(r.Events)
	}
	insert := func(first any) {
		w.exec(`INSERT INTO engine_audit_log (step, kind, batch_id, actor_id, mutations, events, detail)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, int64(r.Step), r.Kind, r.BatchID, r.ActorID, first, evs, r.Detail)
	}
	if r.Omitted {
		insert("")
		return
	}
	if len(r.Mutations) == 0 {
		insert(nil)
		return
	}
	n := 0
	err := chunks(r.Mutations, w.s.auditChunk, func(chunk []byte) {
		var v any = string(chunk)
		if mode != AuditFull {
			v = zstdEncoder().EncodeAll(chunk, nil)
		}
		if n == 0 {
			insert(v)
		} else {
			w.exec(`INSERT INTO engine_audit_chunks (step, audit_seq, chunk_idx, mutations)
				VALUES (?, (SELECT MAX(audit_seq) FROM engine_audit_log), ?, ?)`, int64(r.Step), n, v)
		}
		n++
	})
	if err != nil && w.err == nil {
		w.err = err
	}
}

// addChunk appends the mutations of one stored chunk to r.
func (r *AuditRow) addChunk(chunk any) (err error) {
	var raw []byte
	switch c := chunk.(type) {
	case nil:
		return nil
	case string:
		if c == "" {
			r.Omitted = true
			return nil
		}
		raw = []byte(c)
	case []byte:
		if raw, err = zstdDecoder().DecodeAll(c, nil); err != nil {
			return fmt.Errorf("store: audit log of step %d: %w", r.Step, err)
		}
	default:
		return fmt.Errorf("store: audit log of step %d has a %T for mutations", r.Step, chunk)
	}
	var muts []abi.Mutation
	if err := json.Unmarshal(raw, &muts); err != nil {
		return fmt.Errorf("store: audit log of step %d: %w", r.Step, err)
	}
	if r.Mutations == nil {
		r.Mutations = muts
	} else {
		r.Mutations = append(r.Mutations, muts...)
	}
	return nil
}

func (s *SQLite) Audit(from, to uint64) ([]AuditRow, error) {
	var seqs []int64
	out, err := query(s, func(r *sql.Rows) (v AuditRow, err error) {
		var seq int64
		var first any
		var evs sql.NullString
		if err = r.Scan(&seq, asInt(&v.Step), &v.Kind, &v.BatchID, &v.ActorID, &first, &evs, &v.Detail); err != nil {
			return v, err
		}
		seqs = append(seqs, seq)
		if err = v.addChunk(first); err == nil && evs.Valid {
			err = json.Unmarshal([]byte(evs.String), &v.Events)
		}
		return v, err
	}, `SELECT audit_seq, step, kind, batch_id, actor_id, mutations, events, detail FROM engine_audit_log
		WHERE step BETWEEN ? AND ? ORDER BY step, audit_seq`, int64(from), int64(to))
	if err != nil {
		return nil, err
	}
	if has, err := s.hasTable("engine_audit_chunks"); err != nil || !has {
		return out, err
	}
	i := 0 // chunks come in the order of the rows they belong to
	_, err = query(s, func(r *sql.Rows) (_ struct{}, err error) {
		var step uint64
		var seq int64
		var chunk any
		if err = r.Scan(asInt(&step), &seq, &chunk); err != nil {
			return struct{}{}, err
		}
		for i < len(out) && (out[i].Step != step || seqs[i] != seq) {
			i++
		}
		if i == len(out) {
			return struct{}{}, fmt.Errorf("store: audit log of step %d has a chunk without its row", step)
		}
		return struct{}{}, out[i].addChunk(chunk)
	}, `SELECT step, audit_seq, mutations FROM engine_audit_chunks WHERE step BETWEEN ? AND ?
		ORDER BY step, audit_seq, chunk_idx`, int64(from), int64(to))
	return out, err
}

// hasTable tells whether the file has a table that older versions lack: one
// opened read-only is not brought up to date.
func (s *SQLite) hasTable(name string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0, err
}
