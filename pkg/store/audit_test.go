package store

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
)

func TestAuditChunks(t *testing.T) {
	var big []abi.Mutation
	for i := range 200 {
		big = append(big, abi.Mutation{Op: "create", EntityID: fmt.Sprint("e", i), Kind: "k <&> ü",
			Value: abi.Map(map[string]abi.Value{"n": abi.Int(int64(i)), "s": abi.Str(strings.Repeat("x", i))})})
	}
	huge := abi.Mutation{Op: "set_prop", EntityID: "e1", Path: "p", Value: abi.Str(strings.Repeat("y", 5000))}
	rows := []AuditRow{
		{Step: 3, Kind: AuditBatch, BatchID: "a", ActorID: "p1", Mutations: big, Events: []EventRef{{EventID: "ev_1", CausedBy: []string{"ev_0"}}}},
		{Step: 3, Kind: AuditFire, BatchID: "f"},
		{Step: 3, Kind: AuditBatch, BatchID: "b", Mutations: []abi.Mutation{huge, huge, big[0]}},
		{Step: 4, Kind: AuditBatch, BatchID: "c", Mutations: big[:1]},
		{Step: 4, Kind: AuditBatch, BatchID: "d", Omitted: true, Detail: "x"},
		{Step: 5, Kind: AuditBatch, BatchID: "e", Mutations: big},
	}
	size := map[AuditMode]int{}
	for _, mode := range []AuditMode{"", AuditZstd, AuditFull} {
		path := filepath.Join(t.TempDir(), "a.db")
		s, err := CreateSQLite(path, Meta{}, SQLiteOptions{AuditChunk: 1000})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Write(&Commit{Audit: rows[:4], AuditMode: mode}, &Commit{Audit: rows[4:], AuditMode: mode}); err != nil {
			t.Fatal(err)
		}
		for from := range uint64(7) {
			for to := from; to < 7; to++ {
				var want []AuditRow
				for _, r := range rows {
					if r.Step >= from && r.Step <= to {
						want = append(want, r)
					}
				}
				if got, err := s.Audit(from, to); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("%q: steps %d to %d differ: %v", mode, from, to, err)
				}
			}
		}
		var n, total, first int
		if err := s.db.QueryRow(`SELECT COUNT(*), SUM(length(mutations)), MIN(chunk_idx) FROM engine_audit_chunks`).Scan(&n, &total, &first); err != nil {
			t.Fatal(err)
		}
		if size[mode] = total; n < 20 || first != 1 {
			t.Errorf("%q: %d chunk rows from %d", mode, n, first)
		}
		s.Close()
	}
	if size[AuditZstd] != size[""] || size[AuditZstd] > size[AuditFull]/2 {
		t.Errorf("sizes %v", size)
	}
}

// A save file from before compression and chunking has plain rows and no chunk
// table. It stays readable, and takes new rows once it is opened for writing.
func TestOldAuditLogs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := CreateSQLite(path, Meta{}, SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE engine_audit_chunks;
		INSERT INTO engine_audit_log (step, kind, batch_id, actor_id, mutations, events, detail) VALUES
		(1, 'batch', 'r', 'p1', '[{"op":"add","entity_id":"e","path":"n","value":null,"add_delta":2}]', NULL, ''),
		(1, 'engine', '', '', NULL, NULL, '{}')`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	add := []abi.Mutation{{Op: "add", EntityID: "e", Path: "n", AddDelta: 2}}
	want := []AuditRow{{Step: 1, Kind: "batch", BatchID: "r", ActorID: "p1", Mutations: add}, {Step: 1, Kind: "engine", Detail: "{}"}}
	for _, readOnly := range []bool{true, false} {
		if s, err = OpenSQLite(path, SQLiteOptions{ReadOnly: readOnly, AuditChunk: 1}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Audit(0, 9); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("read-only %v: %+v, %v", readOnly, got, err)
		}
		if !readOnly {
			more := AuditRow{Step: 2, Kind: "batch", Mutations: append(add, add...)}
			if err := s.Write(&Commit{Audit: []AuditRow{more}}); err != nil {
				t.Fatal(err)
			}
			if got, err := s.Audit(0, 9); err != nil || !reflect.DeepEqual(got, append(want, more)) {
				t.Errorf("%+v, %v", got, err)
			}
		}
		s.Close()
	}
}
