package store

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
)

// Clones and what they were cloned from go their own ways, whoever is changed.
func TestCloneIsIndependent(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	kinds, tags := []string{"a", "b"}, []string{"x", "y", "z"}
	change := func(st *State) {
		ov := NewOverlay(st.Graph)
		for range 20 {
			id, other := fmt.Sprint("e", rng.IntN(60)), fmt.Sprint("e", rng.IntN(60))
			tag := tags[rng.IntN(len(tags))]
			var m abi.Mutation
			switch rng.IntN(9) {
			case 0, 1, 2:
				m = abi.Mutation{Op: "create", EntityID: id, Kind: kinds[rng.IntN(2)], Value: abi.Map(nil), Tag: tag}
			case 3:
				m = abi.Mutation{Op: "delete", EntityID: id}
			case 4:
				m = abi.Mutation{Op: "add_tag", EntityID: id, Tag: tag}
			case 5:
				m = abi.Mutation{Op: "del_tag", EntityID: id, Tag: tag}
			case 6:
				m = abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: id, RelType: tag, ToID: other}}
			case 7:
				m = abi.Mutation{Op: "spawn_actor", Actor: &abi.ActorRecord{ActorID: id, Role: "r"}}
			case 8:
				m = abi.Mutation{Op: "schedule_event", Scheduled: &abi.ScheduledEvent{EventID: fmt.Sprint("s", ov.AllocID("s")), DueTime: rng.Uint64N(50), HookName: "h"}}
			}
			sp := ov.Savepoint()
			if ov.Apply([]abi.Mutation{m}) != nil {
				ov.Rollback(sp)
			}
			if rng.IntN(9) == 0 {
				ov.PopScheduled()
			}
		}
		ov.Commit()
	}
	// look sums up a state through its records and through every index.
	look := func(st *State) string {
		ov := NewOverlay(st.Graph)
		out := HashWorld(st.Graph).Root(0).String()
		for _, k := range kinds {
			for _, e := range ov.EntitiesByKind(k) {
				out += " " + e.ID
			}
		}
		for _, tag := range tags {
			for _, e := range ov.EntitiesByTag(tag) {
				out += " " + e.ID
			}
			for i := range 60 {
				out += fmt.Sprint(ov.InEdges(fmt.Sprint("e", i), tag))
			}
		}
		return out + fmt.Sprint(ov.ScheduledEvents(), ov.Actors())
	}
	states := []*State{{Graph: NewWorldGraph(), PromptVerbs: map[string][]string{}}}
	want := []string{look(states[0])}
	for range 300 {
		if i := rng.IntN(len(states)); rng.IntN(3) == 0 && len(states) < 12 {
			states, want = append(states, states[i].Clone()), append(want, want[i])
		} else {
			change(states[i])
			want[i] = look(states[i])
		}
		for i, st := range states {
			if look(st) != want[i] {
				t.Fatalf("state %d changed with another", i)
			}
		}
	}

	// Any number of readers may clone one state at once.
	var group sync.WaitGroup
	st := states[0]
	seen := look(st)
	for range 8 {
		group.Go(func() {
			c := st.Clone()
			ov := NewOverlay(c.Graph)
			if err := ov.Apply([]abi.Mutation{{Op: "create", EntityID: "new", Kind: "a", Value: abi.Map(nil), Tag: "x"}}); err != nil {
				t.Error(err)
			}
			ov.Commit()
			if look(st) != seen {
				t.Error("the state changed with its clone")
			}
		})
	}
	group.Wait()
}

// A copy of a save file as a crash leaves it, with steps that are only in its -wal.
func crashed(t *testing.T, steps uint64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "live.db")
	s, err := CreateSQLite(path, Meta{WorldSeed: 1}, SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := range steps {
		if err := s.Write(&Commit{Step: &StepRow{Step: i, StepKind: "turn"}}); err != nil {
			t.Fatal(err)
		}
	}
	dead := filepath.Join(t.TempDir(), "dead.db")
	for _, suffix := range []string{"", "-wal"} {
		if err := copyFile(path+suffix, dead+suffix); err != nil {
			t.Fatal(err)
		}
	}
	return dead
}

func TestOpenReadOnlyChangesNothing(t *testing.T) {
	const steps = 60
	bytesOf := func(path string) [2][]byte {
		var out [2][]byte
		for i, suffix := range []string{"", "-wal"} {
			b, err := os.ReadFile(path + suffix)
			if err != nil {
				t.Fatal(err)
			}
			out[i] = b
		}
		return out
	}
	check := func(path string, copied bool) {
		t.Helper()
		before := bytesOf(path)
		if len(before[1]) == 0 {
			t.Fatal("the -wal is empty")
		}
		r, err := OpenReadOnly(path)
		if err != nil {
			t.Fatal(err)
		}
		if rows, err := r.Steps(0, 1000); err != nil || len(rows) != steps {
			t.Errorf("%d steps, %v", len(rows), err)
		}
		if _, err := r.DB.Exec(`DELETE FROM steps`); err == nil {
			t.Error("it can be written to")
		}
		if err := r.Write(&Commit{Step: &StepRow{Step: 99}}); err == nil {
			t.Error("it can be written to")
		}
		temp := r.temp
		if (temp != "") != copied {
			t.Errorf("a copy was made: %v, want %v", temp != "", copied)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if after := bytesOf(path); !bytes.Equal(before[0], after[0]) || !bytes.Equal(before[1], after[1]) {
			t.Error("the save file changed")
		}
		if copied {
			if _, err := os.Stat(temp); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the copy is still there: %v", err)
			}
		}
	}
	path := crashed(t, steps)
	check(path, false)
	check(path, false) // now with a -shm
	if os.Getuid() == 0 {
		t.Skip("root may write to any directory")
	}
	path = crashed(t, steps)
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	check(path, true)
}
