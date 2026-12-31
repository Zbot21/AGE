package playtest

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

// Cartridge loads a cartridge from a directory given from the root of the repository.
func Cartridge(t testing.TB, dir string, config map[string]abi.Value) engine.Cartridge {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	c, err := starlark.LoadDir(filepath.Join(filepath.Dir(here), "..", "..", dir), config)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Run is a run with a save file, driven directly by a test.
type Run struct {
	T    testing.TB
	E    *engine.Engine
	B    *store.SQLite
	Path string
}

// Record starts a run that is saved in a new file.
func Record(t testing.TB, seed uint64, cart engine.Cartridge, actors []abi.ActorRecord, opts engine.Options) *Run {
	t.Helper()
	r := &Run{T: t, Path: filepath.Join(t.TempDir(), "run.sqlite")}
	var err error
	if r.B, err = store.CreateSQLite(r.Path, store.Meta{WorldSeed: seed}, store.SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if r.E, err = engine.New(r.B, cart, actors, opts); err != nil {
		t.Fatal(err)
	}
	return r
}

// Continue opens a save file to go on with its run, after an upgrade if that is
// not nil.
func Continue(t testing.TB, path string, upgrade *engine.Cartridge, opts engine.Options) *Run {
	t.Helper()
	r := &Run{T: t, Path: path}
	var err error
	if r.B, err = store.OpenSQLite(path, store.SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	if r.E, err = engine.Resume(r.B, starlark.Load, upgrade, opts); err != nil {
		t.Fatal(err)
	}
	return r
}

// Close ends the use of the save file. It may be called again.
func (r *Run) Close() {
	if r.B == nil {
		return
	}
	if r.E != nil {
		r.E.Close()
	}
	r.B.Close()
	r.B = nil
}

// Bots lets a bot act for each actor, by role, until the run ends or has come to
// step max. It returns the last step.
func (r *Run) Bots(bot string, max uint64) uint64 {
	r.T.Helper()
	for {
		absent, err := r.E.Absent()
		if err != nil {
			r.T.Fatal(err)
		}
		for _, id := range absent {
			if _, err := r.E.RunBot(id, bot); err != nil {
				r.T.Fatal(err)
			}
		}
		rep, err := r.E.Step()
		if err != nil {
			r.T.Fatal(err)
		}
		if !rep.Committed || rep.Row.Step >= max {
			return rep.Row.Step
		}
	}
}

// Look returns the view an actor is served now.
func (r *Run) Look(actorID string) abi.StateSnapshot {
	r.T.Helper()
	v, err := r.E.View(actorID)
	if err != nil {
		r.T.Fatal(err)
	}
	return v
}

// Do submits an action of an actor based on the last step, and returns its status
// or, if it was refused, the code.
func (r *Run) Do(actorID, requestID, verb string, args map[string]abi.Value) string {
	r.T.Helper()
	return r.Submit(abi.ActionRequest{RequestID: requestID, BasisStep: r.E.Last().Step, ActorID: actorID, Verb: verb, Args: args,
		ModelID: "model-of-" + actorID, Rationale: strings.ToUpper(requestID) + " because of " + actorID})
}

// Submit submits any action.
func (r *Run) Submit(req abi.ActionRequest) string {
	r.T.Helper()
	res, err := r.E.Submit(req)
	if err != nil {
		r.T.Fatal(err)
	}
	if res[0].Code != "" {
		return res[0].Code
	}
	return res[0].Status
}

// Step commits steps until the gate waits or ends, and returns the last one.
func (r *Run) Step() uint64 {
	r.T.Helper()
	rep, _, err := r.E.RunUntilBlocked(0)
	if err != nil {
		r.T.Fatal(err)
	}
	return rep.Row.Step
}

// Trainers are two players of monbattle.
var Trainers = []abi.ActorRecord{{ActorID: "p1", Role: "player"}, {ActorID: "p2", Role: "player"}}

// Duel is monbattle with known teams: mon_1 to mon_3 are p1's, mon_4 to mon_6 p2's.
func Duel(t testing.TB) engine.Cartridge {
	mon := func(species string, hp int64) abi.Value {
		return abi.Map(map[string]abi.Value{"species": abi.Str(species), "hp": abi.Int(hp)})
	}
	return Cartridge(t, "cartridges/monbattle", map[string]abi.Value{"teams": abi.Map(map[string]abi.Value{
		"p1": abi.List(mon("tidefin", 72), mon("emberling", 60), mon("galewing", 58)),
		"p2": abi.List(mon("thornback", 80), mon("cragmaw", 83), mon("voltkit", 53)),
	})})
}
