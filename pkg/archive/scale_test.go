package archive_test

import (
	"bytes"
	"math/rand/v2"
	"runtime"
	"testing"
	"time"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/archive"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/story"
)

func heap() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// meter counts lines and notes the most memory in use at every few of them.
type meter struct {
	lines, bytes int
	peak         int64
}

func (m *meter) Write(p []byte) (int, error) {
	was := m.lines / 1000
	m.lines += bytes.Count(p, []byte("\n"))
	m.bytes += len(p)
	if m.lines/1000 > was {
		m.peak = max(m.peak, heap())
	}
	return len(p), nil
}

// A long run of a large world can be read with bounded memory.
func TestScale(t *testing.T) {
	const motes, steps, budget = 100_000, 10_000, 400 << 20
	if testing.Short() {
		t.Skip("records 10,000 steps of 100,000 entities")
	}
	clock := time.Now()
	lap := func(what string) {
		t.Logf("%-40s %v", what, time.Since(clock).Round(time.Millisecond))
		clock = time.Now()
	}
	cart := playtest.Cartridge(t, "pkg/archive/testdata/drift", map[string]abi.Value{"motes": abi.Int(motes)})
	run := playtest.Record(t, 1, cart, nil, engine.Options{FlushEvery: 500, CheckpointEvery: 2500})
	for run.E.Last().Step < steps {
		if _, err := run.E.Step(); err != nil {
			t.Fatal(err)
		}
	}
	path := run.Path
	run.Close()
	run = nil
	lap("recorded")

	r, err := archive.Open(path, archive.Options{CacheBudgetBytes: budget})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Refresh(); err != nil {
		t.Fatal(err)
	}
	lap("indexed")
	buckets, err := r.TimelineBuckets(0, steps, 200)
	if err != nil || len(buckets) > 200 || len(buckets) < 100 {
		t.Fatalf("%d buckets, %v", len(buckets), err)
	}
	n := uint64(0)
	for _, b := range buckets {
		n += b.Steps
	}
	if n != steps+1 {
		t.Errorf("the buckets hold %d steps", n)
	}
	lap("200 buckets")

	// Everything is exported in the memory that a tenth of it takes.
	before := heap()
	var peaks [2]int64
	for i, to := range []uint64{steps / 10, steps} {
		var out meter
		if _, err := story.JSONL(&out, r, story.Options{ToStep: to}); err != nil {
			t.Fatal(err)
		}
		if out.lines < int(to) {
			t.Errorf("%d lines of %d steps", out.lines, to)
		}
		peaks[i] = out.peak - before
		lap("exported")
	}
	if peaks[1] > peaks[0]+8<<20 {
		t.Errorf("the export took %d bytes of memory for a tenth of the run, %d for all", peaks[0], peaks[1])
	}
	var out meter
	if _, err := story.JSONL(&out, r, story.Options{FromStep: 7000, ToStep: 7100, MinSalience: 50}); err != nil || out.lines < 10 || out.lines > 60 {
		t.Errorf("a slice has %d lines, %v", out.lines, err)
	}
	lap("exported a slice")

	hashOf := func(st *store.State) store.Digest { return store.HashWorld(st.Graph).Root(st.Row.Time) }
	rng := rand.New(rand.NewPCG(3, 4))
	most := 0
	for i := range 30 {
		step := rng.Uint64N(steps + 1)
		if i%3 > 0 { // go on from the last place, as somebody who looks around does
			step = min(steps, 6100+uint64(i)*20)
		}
		st, _, err := r.StateAt(step)
		if err != nil {
			t.Fatal(err)
		}
		if st.Row.Step != step || hashOf(st) != st.Row.StateHash {
			t.Fatalf("state %d is wrong", step)
		}
		states, size := r.Cached()
		most = max(most, len(states))
		if size > budget {
			t.Errorf("%d states take %d bytes by estimate, more than %d", len(states), size, budget)
		}
	}
	lap("30 states")
	if most < 2 {
		t.Error("the cache never held two states")
	}
	states, _ := r.Cached()
	for _, st := range states {
		if hashOf(st) != st.Row.StateHash {
			t.Errorf("the cached state %d was changed", st.Row.Step)
		}
	}
	states = nil
	if used := heap() - before; used > budget {
		t.Errorf("%d bytes are in use, more than the budget", used)
	} else {
		t.Logf("%d MiB in use of %d MiB, export peaks %d and %d KiB", used>>20, budget>>20, peaks[0]>>10, peaks[1]>>10)
	}
}
