package starlark

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// TestPinnedHashes holds the hashes that sequential runs had before Milestone 5.
// They may only change together with the rules of a cartridge.
func TestPinnedHashes(t *testing.T) {
	digest := func(b store.Backend) string {
		rows, err := b.Steps(0, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		for _, r := range rows {
			h.Write(r.StateHash[:])
			h.Write(r.EventsHash[:])
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	grid := store.NewMem(store.Meta{WorldSeed: 9})
	e, err := engine.New(grid, loadGrid(t, 1000), nil, engine.Options{})
	if err == nil {
		_, _, err = e.RunUntilBlocked(60)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := digest(grid); got != "a373da6c75ecf186a2e97c0de90c082535067b3a3225de5cb14f299658072a6b" {
		t.Errorf("scale_grid: %s", got)
	}

	c, err := LoadDir("../../../cartridges/monbattle", nil)
	if err != nil {
		t.Fatal(err)
	}
	match := store.NewMem(store.Meta{WorldSeed: 42})
	if e, err = engine.New(match, c, []abi.ActorRecord{{ActorID: "p1", Role: "player"}, {ActorID: "p2", Role: "player"}}, engine.Options{}); err != nil {
		t.Fatal(err)
	}
	for {
		rep, err := e.Step()
		if err != nil {
			t.Fatal(err)
		}
		if rep.Status == abi.GateEnded {
			break
		}
		if rep.Committed {
			continue
		}
		absent, _ := e.Absent()
		for _, id := range absent {
			if _, err := e.RunBot(id, "greedy"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := digest(match); got != "c32f3ffe7b3a9b18f7623ed9a605bde19488b9104d287b819ea64b192a179a18" {
		t.Errorf("monbattle: %s", got)
	}
}
