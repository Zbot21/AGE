package engine

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

func mustVerify(t testing.TB, b store.Backend, from *uint64) VerifyReport {
	t.Helper()
	rep, err := Verify(b, loadDuel, VerifyOptions{FromCheckpoint: from})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func u(n uint64) *uint64 { return &n }

// snapshot captures everything a resumed engine must have restored.
func snapshotOf(e *Engine) string {
	s := fmt.Sprintf("%+v %v %v %v %d", e.row, e.graph.Engine(), e.promptVerbs, e.connected, e.arrival)
	for _, in := range slices.Concat(e.pending, e.controls) {
		s += fmt.Sprintf("\n%+v", in.row)
	}
	g, err := e.gate()
	return fmt.Sprintf("%s\n%+v %v", s, g, err)
}

// TestReplayVersionFork is the 1,000-step acceptance run: random play with
// crash-restarts, a mid-run cartridge upgrade with a migration, full and
// checkpointed verification, and forks at many points.
func TestReplayVersionFork(t *testing.T) {
	db, path := createDB(t, store.SQLiteOptions{})
	opts := Options{CheckpointEvery: 100, RequestCache: 16}
	e, err := New(db, duel(t, duelBundle), trio, opts)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(1, 2))
	resumes, withPending := 0, 0
	for e.Last().Step < 1000 {
		playDuel(t, e, r, e.Last().Step+37)
		var up *Cartridge
		if at := e.Last().Step; at > 500 && len(mustVersions(t, db)) == 1 {
			c := duel(t, duelBundleV2)
			up = &c
		}
		// Leave one action pending and one control queued, then drop the engine
		// without closing it, as a crash would.
		if _, err := e.Submit(act("p1", fmt.Sprint("last", resumes), "hit", e.Last().Step, nil)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Control(abi.ControlInput{Kind: "connect", ActorID: "p2"}); err != nil {
			t.Fatal(err)
		}
		before := snapshotOf(e)
		if len(e.pending) > 0 {
			withPending++
		}
		db = openDB(t, path, store.SQLiteOptions{})
		if e, err = Resume(db, loadDuel, up, opts); err != nil {
			t.Fatal(err)
		}
		if up == nil {
			if after := snapshotOf(e); after != before {
				t.Fatalf("resume lost state:\nbefore %s\nafter  %s", before, after)
			}
		} else if got := e.Last(); got.StepKind != "migrate" || got.Time != 0 && got.Time < 1 || !peekBool(e, "m1", "migrated") {
			t.Fatalf("migration step: %+v", got)
		}
		resumes++
	}
	if resumes < 20 || withPending < 10 {
		t.Fatalf("weak run: %d resumes, %d with pending inputs", resumes, withPending)
	}
	statuses := map[string]int{}
	codes := map[string]int{}
	rows, _ := db.InputsAfter(0, 1<<20)
	for _, row := range rows {
		statuses[row.Status]++
		if _, code, ok := strings.Cut(string(row.Result), `"code":"`); ok {
			codes[code[:strings.IndexByte(code, '"')]]++
		}
	}
	t.Logf("%d steps, %d inputs, statuses %v, codes %v", e.Last().Step, len(rows), statuses, codes)
	for _, c := range []string{"stale_basis", "action_already_pending", "verb_not_allowed", "invariant_violation", "rule_rejected", "script_error", "unknown_control"} {
		if codes[c] == 0 {
			t.Errorf("the run never produced %q", c)
		}
	}

	last := e.Last().Step
	rep := mustVerify(t, db, nil)
	if rep.Steps != last+1 || rep.LastStep != last {
		t.Fatalf("verify report %+v, last step %d", rep, last)
	}
	for _, cp := range []uint64{150, 500, 600, 999} {
		if rep := mustVerify(t, db, u(cp)); rep.FirstStep != cp/100*100+1 {
			t.Fatalf("from checkpoint %d: %+v", cp, rep)
		}
	}

	upgraded := mustVersions(t, db)[1].FromStep
	for _, n := range []uint64{0, 1, 99, 100, 257, upgraded - 1, upgraded, upgraded + 1, upgraded + 2, last} {
		out := filepath.Join(t.TempDir(), "fork.sqlite")
		if err := ForkSQLite(path, nil, n, out, "what if", store.SQLiteOptions{}); err != nil {
			t.Fatalf("fork at %d: %v", n, err)
		}
		fork := openDB(t, out, store.SQLiteOptions{})
		parent, _ := db.Meta()
		if m, err := fork.Meta(); err != nil || m.ParentRunID != parent.RunID || m.RunID == parent.RunID || m.ForkStep == nil || *m.ForkStep != n || m.ForkNote != "what if" {
			t.Fatalf("fork lineage %+v %v", m, err)
		}
		kept, _ := fork.InputsAfter(0, 1<<20)
		for i, r := range kept {
			if r.Rationale != rows[i].Rationale || r.ModelID != rows[i].ModelID {
				t.Fatalf("fork at %d lost observer metadata of input %d", n, r.ArrivalSeq)
			}
		}
		wantVersions := 1
		if n > upgraded {
			wantVersions = 2
		}
		if got := len(mustVersions(t, fork)); got != wantVersions {
			t.Fatalf("fork at %d has %d cartridge versions, want %d", n, got, wantVersions)
		}
		fe, err := Resume(fork, loadDuel, nil, opts)
		if err != nil {
			t.Fatalf("resuming fork at %d: %v", n, err)
		}
		want, _ := db.Steps(n, n)
		if fe.Last() != want[0] {
			t.Fatalf("fork at %d: %+v, want %+v", n, fe.Last(), want[0])
		}
		playDuel(t, fe, rand.New(rand.NewPCG(n, 9)), n+30) // take a different path
		if rep := mustVerify(t, fork, nil); rep.LastStep != fe.Last().Step {
			t.Fatalf("fork at %d: %+v", n, rep)
		}
	}
	if err := Fork(db, nil, last+1, store.NewMem(store.Meta{})); err == nil {
		t.Fatal("forked past the end of the run")
	}
}

func peekBool(e *Engine, id, prop string) bool {
	ent, ok := peek(e).GetEntity(id)
	return ok && ent.Props[prop].Bool
}

func mustVersions(t testing.TB, b store.Backend) []store.CartridgeVersion {
	t.Helper()
	v, err := b.Versions()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestModesAgree plays the same inputs through SQLite, memory-only and grouped
// flushing, with every audit mode, and expects identical logs; memory-only runs verify and fork too.
func TestModesAgree(t *testing.T) {
	var logs [][]store.StepRow
	for _, mode := range []string{"sqlite", "memory", "flush8", "full", "off", "off, no checkpoints", "memory, off"} {
		var b store.Backend = store.NewMem(store.Meta{WorldSeed: 42})
		opts := Options{CheckpointEvery: 50}
		switch {
		case mode == "full":
			opts.AuditMode = store.AuditFull
		case mode == "off, no checkpoints":
			opts = Options{AuditMode: store.AuditOff}
		case strings.HasSuffix(mode, "off"):
			opts.AuditMode = store.AuditOff
		}
		if !strings.HasPrefix(mode, "memory") {
			b, _ = createDB(t, store.SQLiteOptions{AuditChunk: 20}) // most batches take several chunks
		}
		if mode == "flush8" {
			opts.FlushEvery = 8
		}
		e, err := New(b, duel(t, duelBundle), trio, opts)
		if err != nil {
			t.Fatal(err)
		}
		playDuel(t, e, rand.New(rand.NewPCG(3, 4)), 200)
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		mustVerify(t, b, nil)
		if opts.CheckpointEvery > 0 {
			mustVerify(t, b, u(120))
		}
		fork := store.NewMem(store.Meta{WorldSeed: 42})
		if err := Fork(b, nil, 77, fork); (err != nil) != (opts.AuditMode == store.AuditOff) {
			t.Fatalf("%s: fork without a loader: %v", mode, err)
		} else if err != nil {
			fork = store.NewMem(store.Meta{WorldSeed: 42})
			if err := Fork(b, loadDuel, 77, fork); err != nil {
				t.Fatalf("%s: %v", mode, err)
			}
		}
		if rep := mustVerify(t, fork, nil); rep.LastStep != 77 {
			t.Fatalf("%s fork: %+v", mode, rep)
		}
		rows, _ := b.Steps(0, 1000)
		if logs = append(logs, rows); !reflect.DeepEqual(logs[0], rows) {
			t.Fatalf("persistence mode %q changed the outcome", mode)
		}
		if _, err := Resume(fork, loadDuel, nil, opts); err != nil { // compares the state with its hash
			t.Errorf("%s: resuming the fork: %v", mode, err)
		}
	}
}

// tamper wraps a backend to simulate a corrupted or incompatible record.
type tamper struct {
	store.Backend
	steps    func([]store.StepRow)
	versions func([]store.CartridgeVersion)
}

func (x tamper) Steps(a, b uint64) ([]store.StepRow, error) {
	r, err := x.Backend.Steps(a, b)
	if x.steps != nil {
		x.steps(r)
	}
	return r, err
}

func (x tamper) Versions() ([]store.CartridgeVersion, error) {
	r, err := x.Backend.Versions()
	if x.versions != nil {
		x.versions(r)
	}
	return r, err
}

func TestVerifyDetectsDivergence(t *testing.T) {
	mem := store.NewMem(store.Meta{WorldSeed: 42})
	e, err := New(mem, duel(t, duelBundle), trio, Options{})
	if err != nil {
		t.Fatal(err)
	}
	playDuel(t, e, rand.New(rand.NewPCG(5, 6)), 60)
	corrupt := func(f func(r *store.StepRow)) store.Backend {
		return tamper{Backend: mem, steps: func(rows []store.StepRow) {
			for i := range rows {
				if rows[i].Step == 30 {
					f(&rows[i])
				}
			}
		}}
	}
	for name, b := range map[string]store.Backend{
		"state_hash":  corrupt(func(r *store.StepRow) { r.StateHash[0] ^= 1 }),
		"events_hash": corrupt(func(r *store.StepRow) { r.EventsHash[0] ^= 1 }),
	} {
		var d *Divergence
		if _, err := Verify(b, loadDuel, VerifyOptions{}); !errors.As(err, &d) || d.Step != 30 || !strings.Contains(d.Detail, name) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	// Different rules under the same log must be caught.
	other := func([]byte) (Cartridge, error) { return loadDuel([]byte(duelBundleV2)) }
	var d *Divergence
	if _, err := Verify(mem, other, VerifyOptions{}); !errors.As(err, &d) {
		t.Errorf("changed rules: got %v", err)
	}
	old := tamper{Backend: mem, versions: func(v []store.CartridgeVersion) { v[0].EngineVersion = "0.0.1" }}
	if _, err := Verify(old, loadDuel, VerifyOptions{}); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("engine version mismatch: got %v", err)
	}
	if _, err := Verify(mem, loadDuel, VerifyOptions{StarlarkVersion: "x"}); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("starlark version mismatch: got %v", err)
	}
}

// TestPromptStepAcrossDMEdit: p1 and p2 are prompted at step 1; a time+0 DM edit
// commits in between while p1's action waits, and p2's old basis stays valid.
func TestPromptStepAcrossDMEdit(t *testing.T) {
	db, path := createDB(t, store.SQLiteOptions{})
	e, err := New(db, duel(t, duelBundle), trio, Options{})
	if err != nil {
		t.Fatal(err)
	}
	run := func(want string, q ...abi.ActionRequest) {
		t.Helper()
		res, err := e.SubmitAndRun(q...)
		if err != nil {
			t.Fatal(err)
		}
		if got := res[len(res)-1]; got.Status != want {
			t.Fatalf("%s: got %+v, want %s", q[len(q)-1].RequestID, got, want)
		}
	}
	run("committed", act("p1", "a", "hit", 0, nil), act("p2", "a", "hit", 0, nil)) // step 1; both use request_id "a"
	run("pending", act("p1", "b", "hit", 1, nil))
	run("committed", act("dm", "b", "edit", 0, props{"by": abi.Int(1)})) // step 2, time +0, selects only the DM
	if l := e.Last(); l.Step != 2 || l.Time != 1 || l.StepKind != "dm" || len(e.pending) != 1 {
		t.Fatalf("after DM edit: %+v, %d pending", l, len(e.pending))
	}
	if p := e.graph.Engine().PromptSteps; p["p2"] != 1 {
		t.Fatalf("prompt steps %v, want p2 still at 1", p)
	}
	if e, err = Resume(openDB(t, path, store.SQLiteOptions{}), loadDuel, nil, Options{}); err != nil {
		t.Fatal(err)
	}
	run("rejected", act("p2", "old", "hit", 0, nil))
	run("committed", act("p2", "c", "hit", 1, nil)) // basis 1 predates step 2 but matches the prompt
	if res, _ := e.Submit(act("p1", "b", "hit", 1, nil)); res[0].Status != "committed" || res[0].Step != 3 {
		t.Fatalf("recovered pending action: %+v", res[0])
	}
	mustVerify(t, openDB(t, path, store.SQLiteOptions{}), nil)
}

func TestUpgradeChecks(t *testing.T) {
	mk := func(hooks []string, migrate func() (abi.ExecOutput, error)) *Cartridge {
		m := &mock{gate: awaitAll(1, []string{"go"}, "p1"), manifest: abi.CartridgeManifest{Hooks: hooks, InitHook: "init"},
			hook: func(name string, _ abi.ExecInput) (abi.ExecOutput, error) {
				if name == "init" {
					return out(schedule("s", 50, "bell"))
				}
				return migrate()
			}}
		if migrate != nil {
			m.manifest.MigrateHook = "mig"
		}
		return &Cartridge{Runtime: m, Bundle: fmt.Append(nil, hooks, migrate != nil)}
	}
	old := mk([]string{"bell"}, nil)
	load := func([]byte) (Cartridge, error) { return *old, nil }
	db, path := createDB(t, store.SQLiteOptions{})
	if _, err := New(db, *old, nil, Options{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Resume(db, load, mk([]string{"gong"}, nil), Options{}); err == nil || !strings.Contains(err.Error(), `"bell"`) {
		t.Fatalf("missing hook: %v", err)
	}
	bad := mk([]string{"bell", "x"}, func() (abi.ExecOutput, error) { return abi.ExecOutput{}, errors.New("boom") })
	if _, err := Resume(db, load, bad, Options{}); err == nil {
		t.Fatal("failed migration accepted")
	}
	db = openDB(t, path, store.SQLiteOptions{})
	if n := len(mustVersions(t, db)); n != 1 {
		t.Fatalf("failed upgrades recorded %d versions", n)
	}
	if e, err := Resume(db, load, nil, Options{}); err != nil || e.Last().Step != 0 {
		t.Fatalf("old cartridge no longer resumes: %v", err)
	}
}

// TestReplayManySeeds is a wider, shallower sweep of the same machinery.
func TestReplayManySeeds(t *testing.T) {
	for seed := range uint64(40) {
		style := duelStyles[seed%5]
		b := store.NewMem(store.Meta{WorldSeed: seed})
		opts := Options{CheckpointEvery: 7, RequestCache: 1 + int(seed), FlushEvery: int(seed % 5),
			AuditMode: []store.AuditMode{store.AuditZstd, store.AuditOff, store.AuditFull}[seed%3]}
		e, err := New(b, duel(t, duelBundle+style), trio, opts)
		if err != nil {
			t.Fatal(err)
		}
		r := rand.New(rand.NewPCG(seed, 11))
		for part := range 4 {
			playDuel(t, e, r, e.Last().Step+uint64(r.IntN(20)))
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			var up *Cartridge
			if part == int(seed%4) {
				c := duel(t, duelBundleV2+style)
				up = &c
			}
			if e, err = Resume(b, loadDuel, up, opts); err != nil {
				t.Fatal(err)
			}
		}
		e.Flush()
		last := e.Last().Step
		mustVerify(t, b, nil)
		for n := range last + 1 {
			mustVerify(t, b, u(n))
			fork := store.NewMem(store.Meta{WorldSeed: seed})
			if err := Fork(b, loadDuel, n, fork); err != nil {
				t.Fatalf("seed %d fork at %d: %v", seed, n, err)
			}
			mustVerify(t, fork, nil)
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// Between a checkpoint and an upgrade right after it the old cartridge still
// admits inputs, so a replay from there depends on its version too.
func TestForkFromCheckpointAtUpgrade(t *testing.T) {
	carts := map[string]*mock{}
	for _, name := range []string{"old", "new"} {
		carts[name] = &mock{gate: awaitAll(1, []string{"go"}, "p1", "p2"), verbs: []abi.VerbSpec{{Name: "go"}},
			verb: func(_ string, in abi.ExecInput) (abi.ExecOutput, error) { // a change, for the audit log to leave out
				return out(create(fmt.Sprint(in.ActorID, in.Step), "mark", nil, ""))
			}}
	}
	load := func(b []byte) (Cartridge, error) { return Cartridge{Runtime: carts[string(b)], Bundle: b}, nil }
	b := store.NewMem(store.Meta{WorldSeed: 1})
	opts := Options{AuditMode: store.AuditOff, CheckpointEvery: 2}
	e := must(New(b, must(load([]byte("old"))), trio, opts))
	turn := func(at uint64) {
		t.Helper()
		if res := must(e.SubmitAndRun(act("p1", fmt.Sprint(at), "go", at, nil), act("p2", fmt.Sprint(at), "go", at, nil))); res[1].Status != store.StatusCommitted {
			t.Fatal(res)
		}
	}
	turn(0)
	turn(1)
	must(e.Submit(act("p1", "early", "go", 2, nil))) // admitted by the old cartridge
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	cart := must(load([]byte("new")))
	e = must(Resume(b, load, &cart, opts))
	must(e.SubmitAndRun(act("p2", "2", "go", 2, nil)))
	if last := e.Last().Step; last != 3 {
		t.Fatalf("at step %d", last)
	}
	fork := func(b store.Backend) error { return Fork(b, load, 3, store.NewMem(store.Meta{WorldSeed: 1})) }
	if err := fork(b); err != nil {
		t.Error(err)
	}
	other := tamper{Backend: b, versions: func(v []store.CartridgeVersion) { v[0].EngineVersion = "other" }}
	if err := fork(other); err == nil || !strings.Contains(err.Error(), "other") {
		t.Errorf("a fork that depends on another engine: %v", err)
	}
}
