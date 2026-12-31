package store

import (
	"path/filepath"
	"testing"
)

// Save files from before the observer tables can be read, and get them when they
// are opened for writing.
func TestOldSaveFilesGetObserverTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := CreateSQLite(path, Meta{WorldSeed: 1}, SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE actor_views; DROP TABLE actor_resource_reads`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for _, readOnly := range []bool{true, false} {
		if s, err = OpenSQLite(path, SQLiteOptions{ReadOnly: readOnly}); err != nil {
			t.Fatal(err)
		}
		if rows, err := s.ActorViews(0, 9); len(rows) != 0 || err != nil {
			t.Errorf("%v, %v", rows, err)
		}
		if !readOnly {
			err := s.Write(&Commit{Views: []ViewRow{{Step: 3, ActorID: "a", Hash: []byte{1}, Snapshot: []byte("{}")}}, Reads: []ReadRow{{Step: 3, ActorID: "a", URI: "u", Query: "{}", ResultHash: []byte{2}}}})
			rows, err2 := s.ActorViews(3, 3)
			reads, err3 := s.ResourceReads(3, 3)
			if err != nil || err2 != nil || err3 != nil || len(rows) != 1 || string(rows[0].Snapshot) != "{}" || len(reads) != 1 {
				t.Errorf("%v %v, %v %v %v", rows, reads, err, err2, err3)
			}
		}
		s.Close()
	}
}
