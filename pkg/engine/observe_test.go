package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/Zbot21/AGE/internal/sqlprobe"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// viewsOf returns the recorded view of an actor at a step, or nil.
func viewsOf(t *testing.T, b store.Backend, actor string, step uint64) (found *store.ViewRow) {
	t.Helper()
	rows, err := b.ActorViews(step, step)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if rows[i].ActorID == actor {
			if found != nil {
				t.Fatalf("two views of %s at step %d", actor, step)
			}
			found = &rows[i]
		}
	}
	return found
}

func wantView(t *testing.T, b store.Backend, v abi.StateSnapshot, actor string) {
	t.Helper()
	body, _ := json.Marshal(v)
	if row := viewsOf(t, b, actor, v.Step); row == nil || !bytes.Equal(row.Snapshot, body) || !bytes.Equal(row.Hash, mustHash(t, v)) {
		t.Errorf("recorded %+v for %s, want %s", row, actor, body)
	}
}

// A step has one recorded view for each actor: the last one, unless an action was
// based on an earlier one.
func TestRecordedViewMatchesTheAction(t *testing.T) {
	glance := 0 // what makes two views of a step differ
	m := guess(0)
	m.project = func(actor, _ string, _ abi.WorldReadOnly) (abi.StateSnapshot, error) {
		return abi.StateSnapshot{Entities: []abi.Entity{{ID: fmt.Sprint(actor, glance)}}}, nil
	}
	db, path := createDB(t, store.SQLiteOptions{})
	load := func([]byte) (Cartridge, error) { return Cartridge{Runtime: m}, nil }
	e, err := New(db, Cartridge{Runtime: m}, trio, Options{RecordViews: true})
	if err != nil {
		t.Fatal(err)
	}
	look := func(actor string) abi.StateSnapshot {
		t.Helper()
		glance++
		v, err := e.View(actor)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	look("p1")
	second := look("p1")
	wantView(t, db, second, "p1")
	if glance++; viewsOf(t, db, "p2", 0) != nil {
		t.Error("p2 looked at nothing")
	}
	if _, err := e.Peek("p2"); err != nil || viewsOf(t, db, "p2", 0) != nil {
		t.Errorf("a peek was recorded: %v", err)
	}
	if _, err := e.Submit(act("p1", "1", "say", 0, props{"n": abi.Int(1)})); err != nil {
		t.Fatal(err)
	}
	look("p1")
	wantView(t, db, second, "p1") // the action was based on this one

	// So it stays after a crash; a view that nobody acted on does not.
	look("p2")
	db2 := openDB(t, path, store.SQLiteOptions{})
	if e, err = Resume(db2, load, nil, Options{RecordViews: true}); err != nil {
		t.Fatal(err)
	}
	look("p1")
	look("p1")
	wantView(t, db2, second, "p1")
	look("p2")
	wantView(t, db2, look("p2"), "p2")
	if row := inputsOf(t, e)[0]; !bytes.Equal(row.ObservedViewHash, mustHash(t, second)) {
		t.Errorf("the action is based on view %x", row.ObservedViewHash)
	}

	// A fork inherits what was seen up to its step.
	if err := e.RecordRead("p1", "age://x", "{}", e.Last().Step, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SubmitAndRun(act("p2", "1", "say", 0, props{"n": abi.Int(1)})); err != nil {
		t.Fatal(err)
	}
	look("p1")
	out := path + "-fork"
	if err := ForkSQLite(path, nil, 0, out, "", store.SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	forked := openDB(t, out, store.SQLiteOptions{})
	wantView(t, forked, second, "p1")
	reads, err := forked.ResourceReads(0, 9)
	if rows, _ := forked.ActorViews(0, 9); err != nil || len(rows) != 2 || len(reads) != 1 || reads[0].URI != "age://x" {
		t.Errorf("the fork has %d views and the reads %+v, %v", len(rows), reads, err)
	}
}

// The queries behind the transports answer the same from both backends.
func TestObservationQueries(t *testing.T) {
	play := func(b store.Backend) string {
		m := &mock{gate: awaitAll(1, []string{"go"}, "p1"), verbs: []abi.VerbSpec{{Name: "go"}},
			verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
				ev := func(kind string, vis ...string) abi.Event { return abi.Event{Type: kind, Visibility: vis} }
				if in.Time%2 == 0 {
					return abi.ExecOutput{}, nil // a step without events
				}
				return abi.ExecOutput{Events: []abi.Event{ev("a", "actor:p1", "public"), ev("b", "actor:p2"), ev("a", "role:dm"), ev("c", "actor:p1")}}, nil
			}}
		e, err := New(b, Cartridge{Runtime: m}, trio, Options{FlushEvery: 100})
		if err != nil {
			t.Fatal(err)
		}
		for i := range uint64(7) {
			if _, err := e.SubmitAndRun(act("p1", fmt.Sprint(i), "go", i, nil)); err != nil {
				t.Fatal(err)
			}
		}
		seen := ""
		for _, who := range []string{"p1", "p2", "dm"} {
			for since := range uint64(9) {
				v, evs, more, err := e.Observe(who, since, 3)
				if err != nil {
					t.Fatal(err)
				}
				all, _ := e.Chronicle(who, 0, 100)
				all = slices.DeleteFunc(all, func(ev store.ActorEvent) bool { return ev.Step <= since })
				if len(evs) != min(3, len(all)) || more != (len(all) > 3) || len(evs) > 0 && evs[0].Seq != all[0].Seq {
					t.Errorf("%s since step %d: %+v, more %t, of %+v", who, since, evs, more, all)
				}
				seen += fmt.Sprintln(who, v.Step, evs, more)
			}
			for after := uint64(0); ; {
				rows, next, err := e.VisibleEvents(who, map[string]string{"dm": "dm"}[who], []string{"a", "b"}, after, 2)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) == 0 {
					if next != after {
						t.Errorf("the cursor moved from %d to %d over nothing", after, next)
					}
					break
				}
				for _, r := range rows {
					seen += fmt.Sprintln(who, r.Step, r.Event.Type, r.Event.Visibility)
				}
				after = next
			}
		}
		return seen
	}
	db, _ := createDB(t, store.SQLiteOptions{})
	if a, b := play(db), play(store.NewMem(store.Meta{WorldSeed: 42})); a != b {
		t.Errorf("SQLite says\n%s\nmemory says\n%s", a, b)
	}
}

// Recording views writes nothing while a step runs its rules, and memory-only
// runs record nothing.
func TestRecordViewsStaysOffTheHotPath(t *testing.T) {
	db, _ := createDB(t, store.SQLiteOptions{Driver: sqlprobe.Driver})
	phase, last := 0, int64(0)
	sqlIn := map[int]int64{}
	account := func(next int) {
		now := sqlprobe.Total()
		sqlIn[phase] += now - last
		phase, last = next, now
	}
	e, err := New(db, Cartridge{Runtime: guess(0)}, trio, Options{RecordViews: true, OnPhase: account})
	if err != nil {
		t.Fatal(err)
	}
	for i := range uint64(4) {
		for _, bot := range []string{"p1", "p2"} {
			if _, called, err := e.RunBotIfAbsent(bot, "b"); err != nil || !called {
				t.Fatal(called, err)
			}
			if _, called, err := e.RunBotIfAbsent(bot, "b"); err != nil || called {
				t.Fatalf("a bot that has decided was asked again: %v", err)
			}
		}
		account(0)
		clear(sqlIn)
		if _, err := e.Step(); err != nil {
			t.Fatal(err)
		}
		account(0)
		for p := 1; p <= 4; p++ {
			if sqlIn[p] != 0 {
				t.Errorf("step %d: %d SQL operations in phase %d", i+1, sqlIn[p], p)
			}
		}
		if viewsOf(t, db, "p1", i) == nil {
			t.Errorf("the bot's view of step %d is not recorded", i)
		}
	}
	mem := start(t, guess(0), trio, Options{RecordViews: true})
	if _, err := mem.View("p1"); err != nil {
		t.Fatal(err)
	}
	if rows, err := mem.backend.ActorViews(0, 9); len(rows) != 0 || err != nil {
		t.Errorf("memory recorded %v, %v", rows, err)
	}
}
