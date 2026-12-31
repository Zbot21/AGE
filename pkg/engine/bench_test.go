package engine

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

func tileID(i int) string { return fmt.Sprintf("tile_%06d", i) }

// gridMutations builds n tiles, each linked to 4 neighbours on a torus.
func gridMutations(n int) []abi.Mutation {
	w := 1
	for w*w < n {
		w++
	}
	ms := make([]abi.Mutation, 0, 5*n)
	for i := range n {
		ms = append(ms, create(tileID(i), "tile", props{"food": abi.Int(1000), "x": abi.Int(int64(i % w)), "y": abi.Int(int64(i / w))}, ""))
	}
	for i := range n {
		for _, j := range []int{i + 1, i + n - 1, i + w, i + n - w} {
			if j %= n; j != i {
				ms = append(ms, abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: tileID(i), RelType: "adjacent", ToID: tileID(j)}})
			}
		}
	}
	return ms
}

const dirtyPerStep = 100

// dirtyTiles picks 100 tiles spread over the whole world, different each step.
func dirtyTiles(n int, step uint64) []string {
	out := make([]string, dirtyPerStep)
	for i := range out {
		out[i] = tileID((i*(n/dirtyPerStep) + int(step*7919)) % n)
	}
	return out
}

func validateFood(w abi.WorldReadOnly, d abi.DirtySet) (bool, string, error) {
	for _, id := range d.EntityIDs {
		if e, ok := w.GetEntity(id); ok && e.Props["food"].Int64 < 0 {
			return false, id + " is overgrazed", nil
		}
	}
	return true, "", nil
}

// gridCartridge dirties 100 tiles every step and reads each one's neighbours.
func gridCartridge(n int) Cartridge {
	return Cartridge{Runtime: &mock{
		manifest: abi.CartridgeManifest{InitHook: "init", OnStepEnd: []abi.HookSpec{{Name: "graze"}}},
		gate:     always("turn", 1),
		validate: validateFood,
		hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
			if name == "init" {
				return out(gridMutations(n)...)
			}
			ms := make([]abi.Mutation, 0, dirtyPerStep)
			for _, id := range dirtyTiles(n, in.Step) {
				ms = append(ms, add(id, "food", int64(len(in.World.OutEdges(id, "adjacent")))-3))
			}
			return out(ms...)
		},
	}}
}

var scaleSizes = []int{1_000, 10_000, 100_000}

// BenchmarkScaleRatio measures 100 dirty entities per step at three world
// sizes: each pipeline stage alone, then whole steps. The largest size of each
// stage also reports its cost relative to the smallest as "x100k/1k".
func BenchmarkScaleRatio(b *testing.B) {
	grids := map[int]*store.WorldGraph{}
	for _, n := range scaleSizes {
		g := store.NewWorldGraph()
		ov := store.NewOverlay(g)
		if err := ov.Apply(gridMutations(n)); err != nil {
			b.Fatal(err)
		}
		ov.Commit()
		grids[n] = g
	}
	batch := func(n int, step uint64) []abi.Mutation {
		ms := make([]abi.Mutation, 0, dirtyPerStep)
		for _, id := range dirtyTiles(n, step) {
			ms = append(ms, add(id, "food", 1))
		}
		return ms
	}
	stage := func(name string, setup func(b *testing.B, n int) func(step uint64)) {
		perOp := map[int]float64{}
		b.Run(name, func(b *testing.B) {
			for _, n := range scaleSizes {
				b.Run(fmt.Sprintf("entities=%d", n), func(b *testing.B) {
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

	stage("Overlay", func(b *testing.B, n int) func(uint64) {
		return func(step uint64) {
			ov := store.NewOverlay(grids[n])
			if err := ov.Apply(batch(n, step)); err != nil {
				b.Fatal(err)
			}
			ov.Commit()
		}
	})
	stage("Merkle16", func(b *testing.B, n int) func(uint64) {
		h := store.HashWorld(grids[n])
		sets := make([][]store.Change, 64)
		for i := range sets {
			ov := store.NewOverlay(grids[n])
			if err := ov.Apply(batch(n, uint64(i))); err != nil {
				b.Fatal(err)
			}
			sets[i] = ov.Changes()
		}
		return func(step uint64) { h.Update(sets[step%64]); h.Root(step) }
	})
	stage("ValidateInvariants", func(b *testing.B, n int) func(uint64) {
		ov := store.NewOverlay(grids[n])
		if err := ov.Apply(batch(n, 1)); err != nil {
			b.Fatal(err)
		}
		w, d := &world{ov: ov}, ov.Dirty()
		return func(uint64) {
			if ok, _, _ := validateFood(w, d); !ok || len(d.EntityIDs) != dirtyPerStep {
				b.Fatal("bad dirty set")
			}
		}
	})
	stage("SQLiteCommit", func(b *testing.B, n int) func(uint64) {
		db, _ := createDB(b, store.SQLiteOptions{})
		if err := db.Write(&store.Commit{Changes: store.AllChanges(grids[n])}); err != nil {
			b.Fatal(err)
		}
		return func(step uint64) {
			b.StopTimer()
			ov := store.NewOverlay(grids[n])
			if err := ov.Apply(batch(n, step)); err != nil {
				b.Fatal(err)
			}
			c := &store.Commit{Step: &store.StepRow{Step: step}, Changes: ov.Changes()}
			b.StartTimer()
			if err := db.Write(c); err != nil {
				b.Fatal(err)
			}
		}
	})
	fullStep := func(backend func(b *testing.B) store.Backend) func(b *testing.B, n int) func(uint64) {
		return func(b *testing.B, n int) func(uint64) {
			e, err := New(backend(b), gridCartridge(n), nil, Options{})
			if err != nil {
				b.Fatal(err)
			}
			return func(uint64) {
				if _, err := e.Step(); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	stage("FullStepMemoryOnly", fullStep(func(b *testing.B) store.Backend { return store.NewMem(store.Meta{}) }))
	stage("FullStepSQLite", fullStep(func(b *testing.B) store.Backend { db, _ := createDB(b, store.SQLiteOptions{}); return db }))
}

// BenchmarkLongHistory100k runs 100,000 low-churn steps against SQLite, each
// settling one external action, and compares the first and last tenth of the
// run for time per step and live heap.
func BenchmarkLongHistory100k(b *testing.B) {
	const steps, window = 100_000, 10_000
	heap := func() float64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return float64(m.HeapAlloc) / (1 << 20)
	}
	for range b.N {
		db, path := createDB(b, store.SQLiteOptions{})
		m := &mock{gate: awaitAll(1, []string{"go"}, "p1"), verbs: []abi.VerbSpec{{Name: "go"}}, validate: validateFood,
			manifest: abi.CartridgeManifest{InitHook: "init", Hooks: []string{"regrow"}},
			hook: func(name string, in abi.ExecInput) (abi.ExecOutput, error) {
				if name == "init" {
					return out(gridMutations(1000)...)
				}
				return out(add(in.ScheduledEvent.TargetEntityID, "food", 1))
			},
			verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) {
				id := tileID(int(in.Seed % 1000))
				s := schedule("", in.Time+5, "regrow")
				s.Scheduled.TargetEntityID = id
				return abi.ExecOutput{Mutations: []abi.Mutation{add(id, "food", -1), s},
					Events: []abi.Event{{Type: "forage", Visibility: []string{"public"}, Payload: props{"tile": abi.Str(id)}}}}, nil
			}}
		e, err := New(db, Cartridge{Runtime: m}, trio, Options{})
		if err != nil {
			b.Fatal(err)
		}
		var ns, mb [steps / window]float64
		b.ResetTimer()
		for w := range ns {
			t0 := time.Now()
			for range window {
				at := e.row.Step
				res, err := e.SubmitAndRun(act("p1", fmt.Sprintf("req-%d", at), "go", at, nil))
				if err != nil || res[0].Status != store.StatusCommitted {
					b.Fatal(res, err)
				}
			}
			ns[w] = float64(time.Since(t0).Nanoseconds()) / window
			b.StopTimer()
			mb[w] = heap()
			b.StartTimer()
		}
		b.StopTimer()
		if e.Last().Step != steps || len(e.cache) > defaultRequestCache {
			b.Fatalf("ended at step %d with %d cached results", e.Last().Step, len(e.cache))
		}
		var size int64
		for _, suffix := range []string{"", "-wal"} {
			if fi, err := os.Stat(path + suffix); err == nil {
				size += fi.Size()
			}
		}
		last := len(ns) - 1
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/steps, "ns/step")
		b.ReportMetric(ns[0], "ns/step-first10k")
		b.ReportMetric(ns[last], "ns/step-last10k")
		b.ReportMetric(mb[0], "heapMB-at-10k")
		b.ReportMetric(mb[last], "heapMB-at-100k")
		b.ReportMetric(float64(size)/(1<<20), "dbMB")
		b.Logf("ns/step per 10k window: %s", strings.Trim(fmt.Sprintf("%.0f", ns), "[]"))
		b.Logf("live heap MB per window: %s", strings.Trim(fmt.Sprintf("%.2f", mb), "[]"))
		if mb[last] > mb[0]*1.25+1 {
			b.Errorf("live heap grew from %.2f MB to %.2f MB", mb[0], mb[last])
		}
		if ns[last] > ns[0]*1.5 {
			b.Errorf("steps slowed from %.0f ns to %.0f ns", ns[0], ns[last])
		}
	}
}
