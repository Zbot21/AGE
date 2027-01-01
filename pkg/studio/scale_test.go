package studio

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
)

func heap() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// A long run of a large world, or of a chatty one, can be looked through without
// waiting. Run it with -v to see how long everything took.
func TestScale(t *testing.T) {
	if testing.Short() {
		t.Skip("records three times 10,000 steps, two of them of 100,000 entities")
	}
	const steps = 10_000
	for _, world := range []struct {
		name                 string
		nodes, links, events int64
		forward              time.Duration
	}{
		{"sparse: 100k entities, no relations", 100_000, 0, 1, 50 * time.Millisecond},
		{"dense: 100k entities, 400k relations", 100_000, 4, 1, 100 * time.Millisecond},
		{"chatty: 1.2M events", 100, 0, 120, 50 * time.Millisecond},
	} {
		t.Run(world.name, func(t *testing.T) {
			if raceDetector { // it is there to find races, not to measure
				world.nodes, world.events = max(100, world.nodes/50), max(1, world.events/20)
				t.Logf("with the race detector: only %d entities, %d events a step", world.nodes, world.events)
			}
			clock := time.Now()
			run := playtest.Record(t, 1, playtest.Cartridge(t, "pkg/studio/testdata/mesh", obj{
				"nodes": abi.Int(world.nodes), "links": abi.Int(world.links), "events": abi.Int(world.events),
			}), nil, engine.Options{FlushEvery: 500, CheckpointEvery: 2500})
			for run.E.Last().Step < steps {
				if _, err := run.E.Step(); err != nil {
					t.Fatal(err)
				}
			}
			run.Close()
			info, err := os.Stat(run.Path)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%-52s %v, %d MB", "recorded", time.Since(clock).Round(time.Second), info.Size()>>20)
			run.E, run.B = nil, nil
			before := heap()

			var s *site
			// timed asks several questions and reports how long the middle and the
			// slowest one took.
			timed := func(what string, limit time.Duration, paths ...string) {
				t.Helper()
				var took []time.Duration
				size := 0
				for _, path := range paths {
					start := time.Now()
					code, body := s.get(path)
					took, size = append(took, time.Since(start)), max(size, len(body))
					if code != 200 || len(body) > 4<<20 {
						t.Fatalf("%s: %d, %d bytes: %.200s", path, code, len(body), body)
					}
				}
				slices.Sort(took)
				middle := took[len(took)/2]
				t.Logf("%-52s median %8.1f ms, slowest %8.1f ms of %d, at most %d kB", what, float64(middle.Microseconds())/1000, float64(took[len(took)-1].Microseconds())/1000, len(took), size>>10)
				if limit > 0 && middle > limit && !raceDetector {
					t.Errorf("%s: %v, more than %v", what, middle, limit)
				}
			}
			frames := func(from, by, n int) (out []string) {
				for i := range n {
					out = append(out, fmt.Sprintf("frame?step=%d&entity_limit=500", from+i*by))
				}
				return out
			}
			const load = "timeline/buckets?from=0&to=10000&buckets=500"

			start := time.Now()
			s = serve(t, Options{Save: run.Path})
			s.get("meta")
			s.get(load)
			t.Logf("%-52s %.1f ms", "first load ever, the index is built", float64(time.Since(start).Microseconds())/1000)

			// With an index, a Studio that has just been started.
			start = time.Now()
			s = serve(t, Options{Save: run.Path})
			opened := time.Since(start)
			s.get("meta")
			s.get(load)
			whole := time.Since(start)
			t.Logf("%-52s %.1f ms, of it %.1f ms to open the save", "first load with an index: meta + buckets", float64(whole.Microseconds())/1000, float64(opened.Microseconds())/1000)
			if whole > 200*time.Millisecond && !raceDetector {
				t.Errorf("the first load takes %v", whole)
			}
			timed("500 buckets of the whole run", 50*time.Millisecond, load, load, load, load, load)
			var zoomed []string
			for i := range 20 {
				zoomed = append(zoomed, fmt.Sprintf("timeline/buckets?from=%d&to=%d&buckets=500", i*400, i*400+2000))
			}
			timed("500 buckets of 2,000 steps", 50*time.Millisecond, zoomed...)
			timed("cold jump, 100 steps after a checkpoint", 2*time.Second, frames(2600, 2500, 3)...)
			timed("step forward, raw, 500 entities", world.forward, frames(7601, 1, 100)...)
			timed("step forward, 300 steps on", world.forward, frames(7701, 1, 300)...)
			timed("the same steps again", world.forward, frames(7601, 1, 100)...)
			timed("cold jump, 1,200 steps after a checkpoint", 0, frames(3700, 2500, 2)...)
			timed("the next page of entities", 50*time.Millisecond, "frame?step=7700&entity_cursor=node_5", "frame?step=7700&entity_cursor=node_7", "frame?step=7700&kind=node&entity_cursor=node_8")
			timed("entities in a box, with the bounds", 0, "frame?step=7700&bbox=10,10,30,30&bounds=1", "frame?step=7700&bbox=50,50,70,70&bounds=1", "frame?step=7700&bbox=90,90,99,99")
			timed("a page of events", 50*time.Millisecond, "events?from=0&to=10000", "events?from=9000&to=10000&order=desc", "events?at_step=5000", "events?min_salience=80")
			held := heap() - before
			t.Logf("%-52s %d MB of the 512 MB it may use", "memory held after all that", held>>20)
			if held > 512<<20 {
				t.Errorf("Studio holds %d bytes", held)
			}
		})
	}
}
