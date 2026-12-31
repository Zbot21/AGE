package starlark

import (
	"fmt"
	"reflect"
	"runtime"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/conflict"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

const contestants = 200

func loadContest(tb testing.TB, tiles int, policy string) engine.Cartridge {
	tb.Helper()
	c, err := LoadDir("../../../cartridges/scale_grid", obj{"tiles": abi.Int(int64(tiles)), "exec_mode": abi.Str("simultaneous"),
		"conflict_policy": abi.Str(policy)})
	if err != nil {
		tb.Fatal(err)
	}
	return c
}

// contest is what everybody does in a step: what the cartridge's bot would, but
// the forager named by gorger overgrazes its tile.
func contest(step uint64, gorger int) []abi.ActionRequest {
	reqs := make([]abi.ActionRequest, contestants)
	for i := range reqs {
		verb := "graze"
		switch {
		case i == gorger:
			verb = "gorge"
		case i%8 >= 6:
			verb = "fence"
		case i%4 >= 2:
			verb = "mark"
		}
		reqs[i] = action(fmt.Sprint("forager_", i), fmt.Sprint("s", step), verb, step)
		reqs[i].Role = "forager"
	}
	return reqs
}

func outcomes(rs []engine.Result) map[string]int {
	n := map[string]int{}
	for _, r := range rs {
		if r.Code == "" {
			r.Code = r.Status
		}
		n[r.Code]++
	}
	return n
}

func TestContest(t *testing.T) {
	for _, tc := range []struct {
		policy string
		gorger int
		want   map[string]int
	}{
		// 50 tiles: on each, two grazers add up, and two others want the same thing
		{"builtin:first_wins", -1, map[string]int{"committed": 150, "action_conflict": 50}},
		{"builtin:reject_all", -1, map[string]int{"committed": 100, "action_conflict": 100}},
		// the last one to act instead takes more than there is
		{"builtin:first_wins", 199, map[string]int{"committed": 150, "action_conflict": 49, "invariant_violation": 1}},
		{"builtin:reject_all", 199, map[string]int{"committed": 101, "action_conflict": 98, "invariant_violation": 1}},
	} {
		b := store.NewMem(store.Meta{WorldSeed: 4})
		e, err := engine.New(b, loadContest(t, 1000, tc.policy), nil, engine.Options{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range uint64(12) {
			res, err := e.SubmitAndRun(contest(i, tc.gorger)...)
			if err != nil {
				t.Fatal(err)
			}
			if got := outcomes(res); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s with gorger %d, step %d: %v, want %v", tc.policy, tc.gorger, i+1, got, tc.want)
			}
		}
		if _, err := engine.Verify(b, Load, engine.VerifyOptions{StarlarkVersion: Version}); err != nil {
			t.Error(err)
		}
	}

	// The cartridge's bot makes the same choices.
	b := store.NewMem(store.Meta{})
	e, err := engine.New(b, loadContest(t, 1000, "builtin:first_wins"), nil, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := contest(0, -1)
	for _, r := range want {
		if _, err := e.RunBot(r.ActorID, "contest"); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Flush(); err != nil {
		t.Fatal(err)
	}
	rows, err := b.InputsAfter(0, 1000)
	if err != nil || len(rows) != contestants {
		t.Fatalf("%d actions, %v", len(rows), err)
	}
	for i, r := range rows {
		if r.ActorID != want[i].ActorID || r.Verb != want[i].Verb {
			t.Errorf("%s does %s, want %s", r.ActorID, r.Verb, want[i].Verb)
		}
	}
}

// batches runs the verbs of a contest on one world, as the engine does.
func batches(tb testing.TB, c engine.Cartridge, g *store.WorldGraph) []abi.CandidateBatch {
	tb.Helper()
	w := testWorld{store.NewOverlay(g)}
	out := make([]abi.CandidateBatch, contestants)
	for i, r := range contest(0, -1) {
		got, err := c.Runtime.CallVerb(r.Verb, abi.ExecInput{StepKind: "turn", ActorID: r.ActorID, Role: r.Role, Verb: r.Verb, World: w})
		if err != nil {
			tb.Fatal(err)
		}
		out[i] = abi.CandidateBatch{BatchID: r.ActorID, ActorID: r.ActorID, Verb: r.Verb, Priority: i, Mutations: got.Mutations}
	}
	return out
}

// BenchmarkSimultaneousScaleRatio runs scale_grid with 200 foragers who act at
// once and contest 50 tiles, at three world sizes. "x100k/1k" is the cost at 100k
// tiles relative to 1k tiles.
//
//	Detect    finding the 50 conflicts among the 200 batches, about 1,200 mutations
//	Resolve   the same, and then both builtin policies
//	Commit    a whole step: 200 verbs on the frozen world, detection, resolution,
//	          50 batches dropped, validation, hashing, in-memory commit
//	Rollback  the same, with one batch that breaks an invariant: the merged world is
//	          rolled back, the batch left out, and the rest resolved and validated again
//
// Submitting the 200 actions is not timed in the last two.
func BenchmarkSimultaneousScaleRatio(b *testing.B) {
	carts := map[int]engine.Cartridge{}
	for _, n := range scaleSizes {
		carts[n] = loadContest(b, n, "builtin:first_wins")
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
	detect := func(b *testing.B, n int, op func(*conflict.Set)) func(uint64) {
		bs := batches(b, carts[n], buildGrid(b, carts[n]))
		return func(uint64) {
			set := conflict.Detect(bs)
			if len(set.Conflicts()) != 50 {
				b.Fatalf("%d conflicts", len(set.Conflicts()))
			}
			op(set)
		}
	}
	stage("Detect", func(b *testing.B, n int) func(uint64) { return detect(b, n, func(*conflict.Set) {}) })
	stage("Resolve", func(b *testing.B, n int) func(uint64) {
		return detect(b, n, func(s *conflict.Set) { s.FirstWins(); s.RejectAll() })
	})
	step := func(gorger int) func(b *testing.B, n int) func(uint64) {
		return func(b *testing.B, n int) func(uint64) {
			e, err := engine.New(store.NewMem(store.Meta{WorldSeed: 1}), carts[n], nil, engine.Options{})
			if err != nil {
				b.Fatal(err)
			}
			run := func() {
				b.StopTimer()
				at := e.Last().Step
				if _, err := e.Submit(contest(at, gorger)...); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if rep, err := e.Step(); err != nil || !rep.Committed {
					b.Fatal(rep, err)
				}
				b.StopTimer()
				if res, _, _ := e.Lookup("forager_199", fmt.Sprint("s", at)); (res.Code == "invariant_violation") != (gorger >= 0) {
					b.Fatal(res)
				}
				b.StartTimer()
			}
			for range 10 { // until regrowth is steady
				run()
			}
			return func(uint64) { run() }
		}
	}
	stage("Commit", step(-1))
	stage("Rollback", step(contestants-1))
}
