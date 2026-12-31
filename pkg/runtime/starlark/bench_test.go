package starlark

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

var scaleSizes = []int{1_000, 10_000, 100_000}

func loadGrid(tb testing.TB, tiles int) engine.Cartridge {
	tb.Helper()
	c, err := LoadDir("../../../cartridges/scale_grid", obj{"tiles": abi.Int(int64(tiles))})
	if err != nil {
		tb.Fatal(err)
	}
	return c
}

// buildGrid runs the cartridge's own init hook into a bare world graph.
func buildGrid(tb testing.TB, c engine.Cartridge) *store.WorldGraph {
	tb.Helper()
	g := store.NewWorldGraph()
	ov := store.NewOverlay(g)
	out, err := c.Runtime.CallHook("init", abi.ExecInput{World: testWorld{ov}})
	if err == nil {
		err = ov.Apply(out.Mutations)
	}
	if err != nil {
		tb.Fatal(err)
	}
	ov.Commit()
	return g
}

func forage(tb testing.TB, c engine.Cartridge, w testWorld, seed uint64) []abi.Mutation {
	out, err := c.Runtime.CallHook("forage", abi.ExecInput{Step: seed, Time: seed, StepKind: "turn", Seed: seed, World: w})
	if err != nil {
		tb.Fatal(err)
	}
	return out.Mutations
}

// readCounter counts the records a script asks the world for.
type readCounter struct {
	testWorld
	n int
}

func (w *readCounter) GetEntity(id string) (*abi.Entity, bool) {
	w.n++
	return w.testWorld.GetEntity(id)
}
func (w *readCounter) EntitiesByTag(tag string) []*abi.Entity {
	es := w.testWorld.EntitiesByTag(tag)
	w.n += len(es)
	return es
}
func (w *readCounter) EntitiesByKind(kind string) []*abi.Entity {
	es := w.testWorld.EntitiesByKind(kind)
	w.n += len(es)
	return es
}
func (w *readCounter) OutEdges(id, rel string) []abi.Relation {
	rs := w.testWorld.OutEdges(id, rel)
	w.n += len(rs)
	return rs
}

// The number of records read by a step, a view and a validation does not depend
// on the size of the world.
func TestScaleGridReadsAreLocal(t *testing.T) {
	var first [3]int
	for i, n := range []int{1_000, 10_000} {
		c := loadGrid(t, n)
		g := buildGrid(t, c)
		w := &readCounter{testWorld: testWorld{store.NewOverlay(g)}}
		var reads [3]int
		out, err := c.Runtime.CallHook("forage", abi.ExecInput{Seed: 1, World: w})
		if err != nil {
			t.Fatal(err)
		}
		reads[0], w.n = w.n, 0
		v, err := c.Runtime.ProjectView("forager_7", "forager", w)
		if err != nil || len(v.Entities) != 14 || len(v.Relations) != 21 {
			t.Fatalf("view of %d entities and %d relations, %v", len(v.Entities), len(v.Relations), err)
		}
		reads[1], w.n = w.n, 0
		sp := w.Savepoint()
		if err := w.Apply(out.Mutations); err != nil {
			t.Fatal(err)
		}
		dirty := w.DirtySince(sp)
		if ok, reason, err := c.Runtime.ValidateInvariants(w, dirty); !ok || err != nil {
			t.Fatal(reason, err)
		}
		reads[2] = w.n - len(dirty.EntityIDs) // foragers may meet on a tile, so compare per dirty record
		if i == 0 {
			first = reads
		} else if reads != first {
			t.Errorf("reads of step, view and validation: %v in a small world, %v in a large one", first, reads)
		}
	}
}

func TestScaleGridInvariant(t *testing.T) {
	c := loadGrid(t, 1000)
	w := testWorld{store.NewOverlay(buildGrid(t, c))}
	sp := w.Savepoint()
	if err := w.Apply([]abi.Mutation{{Op: "add", EntityID: "tile_5", Path: "food", AddDelta: -21}}); err != nil {
		t.Fatal(err)
	}
	if ok, reason, err := c.Runtime.ValidateInvariants(w, w.DirtySince(sp)); ok || err != nil || reason != "tile_5 is overgrazed" {
		t.Errorf("got %v, %q, %v", ok, reason, err)
	}
	// Crowded foragers must share a tile without overgrazing it.
	small, err := LoadDir("../../../cartridges/scale_grid", obj{"tiles": abi.Int(100), "foragers": abi.Int(100)})
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(store.NewMem(store.Meta{WorldSeed: 2}), small, nil, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, n, err := e.RunUntilBlocked(200); err != nil || n != 200 {
		t.Fatalf("stopped after %d steps: %v", n, err)
	}
}

// BenchmarkStarlarkScaleRatio runs scale_grid with 100 foragers at three world
// sizes. "x100k/1k" is the cost at 100k tiles relative to 1k tiles.
//
//	StepHook     one forage hook call: 100 moves and harvests, about 500 mutations
//	EngineStep   a whole engine step: due regrowth, forage, validation, hashing, in-memory commit
//	ProjectView  one forager's two-hop view
//	Validate     ValidateInvariants over the records one step dirtied
func BenchmarkStarlarkScaleRatio(b *testing.B) {
	carts, grids := map[int]engine.Cartridge{}, map[int]*store.WorldGraph{}
	for _, n := range scaleSizes {
		carts[n] = loadGrid(b, n)
		grids[n] = buildGrid(b, carts[n])
	}
	stage := func(name string, setup func(b *testing.B, n int) func(i uint64)) {
		perOp := map[int]float64{}
		b.Run(name, func(b *testing.B) {
			for _, n := range scaleSizes {
				b.Run(fmt.Sprintf("tiles=%d", n), func(b *testing.B) {
					op := setup(b, n)
					runtime.GC()
					b.ReportAllocs()
					b.ResetTimer()
					for i := range b.N {
						op(uint64(i))
					}
					b.StopTimer()
					perOp[n] = float64(b.Elapsed().Nanoseconds()) / float64(b.N)
					if n == scaleSizes[2] && perOp[scaleSizes[0]] > 0 {
						b.ReportMetric(perOp[n]/perOp[scaleSizes[0]], "x100k/1k")
					}
				})
			}
		})
	}

	stage("StepHook", func(b *testing.B, n int) func(uint64) {
		return func(i uint64) { forage(b, carts[n], testWorld{store.NewOverlay(grids[n])}, i) }
	})
	stage("EngineStep", func(b *testing.B, n int) func(uint64) {
		e, err := engine.New(store.NewMem(store.Meta{WorldSeed: 1}), carts[n], nil, engine.Options{})
		if err == nil {
			_, _, err = e.RunUntilBlocked(10) // until regrowth is steady
		}
		if err != nil {
			b.Fatal(err)
		}
		return func(uint64) {
			if _, err := e.Step(); err != nil {
				b.Fatal(err)
			}
		}
	})
	stage("ProjectView", func(b *testing.B, n int) func(uint64) {
		w := testWorld{store.NewOverlay(grids[n])}
		return func(i uint64) {
			if _, err := carts[n].Runtime.ProjectView(fmt.Sprintf("forager_%d", i%100), "forager", w); err != nil {
				b.Fatal(err)
			}
		}
	})
	stage("Validate", func(b *testing.B, n int) func(uint64) {
		worlds, dirty := make([]testWorld, 64), make([]abi.DirtySet, 64)
		for i := range worlds {
			worlds[i] = testWorld{store.NewOverlay(grids[n])}
			if err := worlds[i].Apply(forage(b, carts[n], worlds[i], uint64(i))); err != nil {
				b.Fatal(err)
			}
			dirty[i] = worlds[i].Dirty()
		}
		return func(i uint64) {
			if ok, reason, err := carts[n].Runtime.ValidateInvariants(worlds[i%64], dirty[i%64]); !ok || err != nil {
				b.Fatal(reason, err)
			}
		}
	})
}
