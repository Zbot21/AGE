package runner_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runner"
	_ "github.com/Zbot21/AGE/pkg/runner/api"
	_ "github.com/Zbot21/AGE/pkg/runner/harness"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

const (
	monbattleDir    = "../../cartridges/monbattle"
	scarredWorldDir = "../../cartridges/scarred_world"
)

// mockRunner is a configurable in-process test runner that interacts strictly
// over AGE's live MCP server via tc.MCP.
type mockRunner struct {
	kind      string
	prefix    string
	onTurn    func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error)
	callCount atomic.Int64
}

func (m *mockRunner) Kind() string       { return m.kind }
func (m *mockRunner) MemoryMode() string { return "notebook" }
func (m *mockRunner) Close() error       { return nil }
func (m *mockRunner) CanonicalModelID(model string) string {
	return runner.CanonicalModelID(m.prefix, model)
}
func (m *mockRunner) RunTurn(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
	m.callCount.Add(1)
	return m.onTurn(ctx, tc)
}

func registerTestBackend(t *testing.T, kind string, m *mockRunner) {
	t.Helper()
	runner.RegisterBackend(kind, func(name string, cfg runner.BackendConfig, opts runner.FactoryOptions) (runner.Runner, error) {
		return m, nil
	})
}

// pickMonbattleMove chooses the first legal monbattle affordance over MCP.
func pickMonbattleMove(ctx context.Context, tc *runner.TurnContext, rationale, notebook string) runner.TurnResult {
	for _, a := range tc.Affordances {
		switch a.Verb {
		case "use_move":
			if moves := a.DynamicEnums["move"]; len(moves) > 0 {
				args := map[string]any{
					"request_id": tc.RequestID,
					"basis_step": tc.BasisStep,
					"move":       moves[0],
					"rationale":  rationale,
				}
				reply, err := tc.MCP.CallTool(ctx, "use_move", args)
				if err != nil {
					return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorDetail: err.Error()}
				}
				var nb *string
				if notebook != "" {
					nb = &notebook
				}
				return runner.TurnResult{
					Outcome:        runner.OutcomeActed,
					ActionStatus:   reply.Status,
					ResolvedStep:   reply.Step,
					NotebookUpdate: nb,
					Calls: []runner.CallMetrics{{
						RespondingModel:  tc.Model,
						PromptTokens:     100,
						CompletionTokens: 20,
						UsageKnown:       true,
						LatencyMs:        5,
					}},
				}
			}
		case "switch_monster":
			if mons := a.DynamicEnums["monster"]; len(mons) > 0 {
				args := map[string]any{
					"request_id": tc.RequestID,
					"basis_step": tc.BasisStep,
					"monster":    mons[0],
					"rationale":  rationale,
				}
				reply, err := tc.MCP.CallTool(ctx, "switch_monster", args)
				if err != nil {
					return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorDetail: err.Error()}
				}
				return runner.TurnResult{
					Outcome:      runner.OutcomeActed,
					ActionStatus: reply.Status,
					ResolvedStep: reply.Step,
					Calls: []runner.CallMetrics{{
						RespondingModel:  tc.Model,
						PromptTokens:     100,
						CompletionTokens: 20,
						UsageKnown:       true,
						LatencyMs:        5,
					}},
				}
			}
		}
	}
	return runner.TurnResult{Outcome: runner.OutcomeValidation, ErrorKind: "no_affordance", ErrorDetail: "no legal move"}
}

func verifyDB(t *testing.T, dbPath string) {
	t.Helper()
	b, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("open for verify: %v", err)
	}
	defer b.Close()
	if _, err := engine.Verify(b, starlark.Load, engine.VerifyOptions{StarlarkVersion: starlark.Version}); err != nil {
		t.Fatalf("engine.Verify failed: %v", err)
	}
}

func TestStrictYAMLAndRelativePaths(t *testing.T) {
	baseDir := t.TempDir()

	// 1. Unknown key rejected strictly.
	badUnknown := `
version: 1
cartridge: ./cart
seed: 1
bogus_misspelled_key: true
seats:
  p1: { role: player, backend: bot:greedy }
`
	if _, err := runner.ParseConfig([]byte(badUnknown), baseDir); err == nil || !strings.Contains(err.Error(), "bogus_misspelled_key") {
		t.Fatalf("expected unknown-key error, got: %v", err)
	}

	// 2. Float in config rejected strictly as abi.ErrFloat.
	badFloat := `
version: 1
cartridge: ./cart
seed: 1
config:
  ore: 120.5
seats:
  p1: { role: polity, backend: bot:digger }
`
	if _, err := runner.ParseConfig([]byte(badFloat), baseDir); err == nil || !errors.Is(err, abi.ErrFloat) {
		t.Fatalf("expected abi.ErrFloat for float in config, got: %v", err)
	}

	// 3. Unknown backend kinds, and seats that do not say which model plays, are rejected.
	for backend, want := range map[string]string{
		"kind: carrier-pigeon":   "unknown kind",
		"kind: anthropic":        "model is required",
		`kind: "harness:claude"`: "model is required",
	} {
		world := fmt.Sprintf(`
version: 1
cartridge: ./cart
seed: 1
backends:
  c: { %s }
seats:
  p1: { role: player, backend: c }
`, backend)
		if _, err := runner.ParseConfig([]byte(world), baseDir); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: expected error with %q, got: %v", backend, want, err)
		}
	}

	// 4. Relative paths resolve against baseDir (YAML directory), not CWD.
	validYAML := `
version: 1
cartridge: ./my_cart
save: ./runs/out.sqlite
seed: 42
config:
  ore: 200
seats:
  asher: { role: polity, backend: bot:digger }
`
	cfg, err := runner.ParseConfig([]byte(validYAML), baseDir)
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if cfg.Cartridge != filepath.Join(baseDir, "my_cart") {
		t.Errorf("cartridge path = %q, want %q", cfg.Cartridge, filepath.Join(baseDir, "my_cart"))
	}
	if cfg.Save != filepath.Join(baseDir, "runs", "out.sqlite") {
		t.Errorf("save path = %q, want %q", cfg.Save, filepath.Join(baseDir, "runs", "out.sqlite"))
	}
	if cfg.Config["ore"].Kind != abi.ValInt64 || cfg.Config["ore"].Int64 != 200 {
		t.Errorf("config.ore = %+v, want int 200", cfg.Config["ore"])
	}
}

func TestDynamicActorAssignmentAndModelIDOnScarredWorld(t *testing.T) {
	var seenReqIDs []string
	var reqMu sync.Mutex

	mockKind := "mock-scarred-successor"
	mock := &mockRunner{
		kind:   mockKind,
		prefix: "mockprov",
		onTurn: func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
			reqMu.Lock()
			seenReqIDs = append(seenReqIDs, tc.RequestID)
			reqMu.Unlock()
			reply, err := tc.MCP.CallTool(ctx, "excavate", map[string]any{
				"request_id": tc.RequestID,
				"basis_step": tc.BasisStep,
				"rationale":  "Excavating relic for the audience.",
			})
			if err != nil {
				return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorDetail: err.Error()}, err
			}
			nb := fmt.Sprintf("excavated at step %d", tc.BasisStep)
			return runner.TurnResult{
				Outcome:        runner.OutcomeActed,
				ActionStatus:   reply.Status,
				ResolvedStep:   reply.Step,
				NotebookUpdate: &nb,
				Calls: []runner.CallMetrics{{
					RespondingModel:  "succ-model-v1",
					PromptTokens:     50,
					CompletionTokens: 10,
					LatencyMs:        4,
				}},
			}, nil
		},
	}
	registerTestBackend(t, mockKind, mock)

	dbPath := filepath.Join(t.TempDir(), "scarred_dyn.sqlite")
	seed := uint64(7)
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: %d
config:
  ore: 20
require_rationale: true
backends:
  succ_backend:
    kind: %s
seats:
  asher:
    role: polity
    backend: bot:digger
  brin:
    role: polity
    backend: bot:digger
new_actors:
  successor:
    backend: succ_backend
    model: succ-model-v1
  default:
    backend: external
`, scarredWorldDir, dbPath, seed, mockKind)

	cfg, err := runner.ParseConfig([]byte(cfgYAML), ".")
	if err != nil {
		t.Fatal(err)
	}
	cart, err := starlark.LoadDir(cfg.Cartridge, cfg.Config)
	if err != nil {
		t.Fatal(err)
	}
	sf, err := store.CreateSQLite(dbPath, store.Meta{WorldSeed: seed}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(sf, cart, []abi.ActorRecord{
		{ActorID: "asher", Role: "polity"},
		{ActorID: "brin", Role: "polity"},
	}, engine.Options{FlushEvery: 1})
	if err != nil {
		sf.Close()
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	orch, err := runner.NewOrchestrator(e, cfg, runner.RunOptions{Log: &logBuf})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := orch.Run(ctx)
	e.Close()
	sf.Close()
	if err != nil {
		t.Fatalf("orch.Run failed: %v\nlog:\n%s", err, logBuf.String())
	}
	if !res.Ended || !strings.Contains(res.EndReason, "successors know") {
		t.Fatalf("expected scarred_world to end cleanly, got %+v\nlog:\n%s", res, logBuf.String())
	}
	verifyDB(t, dbPath)

	// Verify successor's very first excavate action recorded non-empty canonical model_id,
	// and launch-unique request_id format <actor_id>-<16hex>-s<step>-a<attempt>.
	reqRe := regexp.MustCompile(`^heir_\d+-[0-9a-f]{16}-s\d+-a0$`)
	if len(seenReqIDs) != 3 {
		t.Fatalf("expected 3 excavate turns, got %d (%v)", len(seenReqIDs), seenReqIDs)
	}
	for _, id := range seenReqIDs {
		if !reqRe.MatchString(id) {
			t.Errorf("request_id %q does not match launch-unique format", id)
		}
	}

	ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	inputs, err := ro.InputsAfter(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	excavates := 0
	for _, in := range inputs {
		if in.Verb == "excavate" {
			excavates++
			if in.ModelID != "mockprov/succ-model-v1" {
				t.Errorf("excavate #%d recorded model_id=%q, want %q", excavates, in.ModelID, "mockprov/succ-model-v1")
			}
		}
	}
	if excavates != 3 {
		t.Errorf("expected 3 logged excavate actions, got %d", excavates)
	}
	// Verify unpriced model recorded NULL cost (never 0).
	tel, err := ro.RunnerTelemetry(0, 1000)
	if err != nil || len(tel) != 3 {
		t.Fatalf("expected 3 telemetry rows, got %d, err=%v", len(tel), err)
	}
	for i, row := range tel {
		if row.EstimatedCostMicroUSD != nil {
			t.Errorf("telemetry[%d] unpriced model has cost=%v, want nil (NULL)", i, *row.EstimatedCostMicroUSD)
		}
	}
}

func TestResumeSaveAuthorityAfterRetirement(t *testing.T) {
	mockKind := "mock-resume-succ"
	mock := &mockRunner{
		kind:   mockKind,
		prefix: "resumed",
		onTurn: func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
			reply, err := tc.MCP.CallTool(ctx, "excavate", map[string]any{
				"request_id": tc.RequestID,
				"basis_step": tc.BasisStep,
				"rationale":  "Continuing after resume.",
			})
			if err != nil {
				return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorDetail: err.Error()}, err
			}
			return runner.TurnResult{
				Outcome:      runner.OutcomeActed,
				ActionStatus: reply.Status,
				ResolvedStep: reply.Step,
			}, nil
		},
	}
	registerTestBackend(t, mockKind, mock)

	dbPath := filepath.Join(t.TempDir(), "scarred_resume.sqlite")
	// Step 1: Run scarred_world (ore: 20) with stop.max_steps: 4 so asher & brin retire and heir_2 spawns.
	yaml1 := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 9
config:
  ore: 20
stop:
  max_steps: 4
backends:
  succ_b:
    kind: %s
seats:
  asher: { role: polity, backend: bot:digger }
  brin:  { role: polity, backend: bot:digger }
new_actors:
  successor:
    backend: succ_b
    model: succ-v2
`, scarredWorldDir, dbPath, mockKind)

	cfg1, err := runner.ParseConfig([]byte(yaml1), ".")
	if err != nil {
		t.Fatal(err)
	}
	cart, err := starlark.LoadDir(cfg1.Cartridge, cfg1.Config)
	if err != nil {
		t.Fatal(err)
	}
	sf, err := store.CreateSQLite(dbPath, store.Meta{WorldSeed: 9}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(sf, cart, []abi.ActorRecord{
		{ActorID: "asher", Role: "polity"},
		{ActorID: "brin", Role: "polity"},
	}, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	orch1, err := runner.NewOrchestrator(e, cfg1, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res1, err := orch1.Run(ctx)
	e.Close()
	sf.Close()
	if err != nil || !res1.Paused || res1.Step != 4 {
		t.Fatalf("expected pause at step 4, got res=%+v err=%v", res1, err)
	}

	// Verify asher is retired in the save file.
	ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	actors, err := ro.Actors()
	ro.Close()
	if err != nil {
		t.Fatal(err)
	}
	asherRetired := false
	for _, a := range actors {
		if a.ActorID == "asher" && !a.Active {
			asherRetired = true
		}
	}
	if !asherRetired {
		t.Fatalf("expected asher to be retired at step 4, actors=%+v", actors)
	}

	// Step 2: Resume with YAML that STILL lists asher and brin in seats (no stop limit).
	// Save must govern active actors/roles without failing with `actor "asher" has been retired`.
	yaml2 := strings.Replace(yaml1, "max_steps: 4", "max_steps: 0", 1)
	cfg2, err := runner.ParseConfig([]byte(yaml2), ".")
	if err != nil {
		t.Fatal(err)
	}
	sf2, err := store.OpenSQLite(dbPath, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := engine.Resume(sf2, starlark.Load, nil, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	orch2, err := runner.NewOrchestrator(e2, cfg2, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := orch2.Run(ctx)
	e2.Close()
	sf2.Close()
	if err != nil || !res2.Ended {
		t.Fatalf("expected resumed run to finish cleanly, got res=%+v err=%v", res2, err)
	}
	verifyDB(t, dbPath)
}

func TestCoordinatedFailureBarrierAndDMOnEvent(t *testing.T) {
	// (a) When p1 fails while p2 is still thinking, p2 is NOT clobbered with default_action.
	// (b) Once all missing seats fail, forcing advances cleanly.
	// (d) dm seat with act_when: manual or on_event never spins in a self-wake loop.
	var p1Turn atomic.Int32
	var p2Turn atomic.Int32
	var dmCalls atomic.Int32

	p1Kind := "mock-barrier-p1"
	p2Kind := "mock-barrier-p2"
	dmKind := "mock-barrier-dm"

	p1Mock := &mockRunner{
		kind:   p1Kind,
		prefix: "m",
		onTurn: func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
			n := p1Turn.Add(1)
			// Turn 1: p1 refuses immediately (should NOT clobber slow p2!).
			// Turn 2: p1 refuses again (both p1 & p2 refuse -> both forced together!).
			if n <= 2 {
				return runner.TurnResult{
					Outcome:     runner.OutcomeRefusal,
					ErrorKind:   "refusal",
					ErrorDetail: "mock refusal",
					Calls:       []runner.CallMetrics{{ErrorKind: "refusal", LatencyMs: 1}},
				}, nil
			}
			return pickMonbattleMove(ctx, tc, "p1 plays normally", ""), nil
		},
	}
	p2Mock := &mockRunner{
		kind:   p2Kind,
		prefix: "m",
		onTurn: func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
			n := p2Turn.Add(1)
			if n == 1 {
				// Sleep 150ms while p1 has ALREADY failed! p2 must NOT be clobbered.
				select {
				case <-time.After(150 * time.Millisecond):
				case <-ctx.Done():
					return runner.TurnResult{Outcome: runner.OutcomeCanceled}, nil
				}
				return pickMonbattleMove(ctx, tc, "p2 took its time and chose", ""), nil
			}
			if n == 2 {
				// Both p1 and p2 fail on turn 2 -> barrier forces both cleanly!
				return runner.TurnResult{
					Outcome:     runner.OutcomeRefusal,
					ErrorKind:   "refusal",
					ErrorDetail: "p2 refusal",
					Calls:       []runner.CallMetrics{{ErrorKind: "refusal", LatencyMs: 1}},
				}, nil
			}
			return pickMonbattleMove(ctx, tc, "p2 plays normally", ""), nil
		},
	}
	dmMock := &mockRunner{
		kind:   dmKind,
		prefix: "m",
		onTurn: func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
			c := dmCalls.Add(1)
			if c > 10 {
				return runner.TurnResult{Outcome: runner.OutcomeValidation, ErrorDetail: "loop guard"}, nil
			}
			// Submit one DM weather edit when woken by external turn events.
			reply, err := tc.MCP.CallTool(ctx, "set_arena_weather", map[string]any{
				"request_id": tc.RequestID,
				"basis_step": tc.BasisStep,
				"weather":    "rain",
				"rationale":  "The referee adjusts the weather for dramatic tension.",
			})
			if err != nil {
				return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorDetail: err.Error()}, err
			}
			return runner.TurnResult{
				Outcome:      runner.OutcomeActed,
				ActionStatus: reply.Status,
				ResolvedStep: reply.Step,
			}, nil
		},
	}
	registerTestBackend(t, p1Kind, p1Mock)
	registerTestBackend(t, p2Kind, p2Mock)
	registerTestBackend(t, dmKind, dmMock)

	dbPath := filepath.Join(t.TempDir(), "barrier.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_steps: 4
backends:
  b1: { kind: %s }
  b2: { kind: %s }
  bdm: { kind: %s }
seats:
  p1: { role: player, backend: b1, model: p1-m }
  p2: { role: player, backend: b2, model: p2-m }
  ref: { role: dm, backend: bdm, model: dm-m, act_when: on_event }
on_failure:
  retries: 2
  then: default_action
  if_stuck: pause
`, monbattleDir, dbPath, p1Kind, p2Kind, dmKind)

	cfg, err := runner.ParseConfig([]byte(cfgYAML), ".")
	if err != nil {
		t.Fatal(err)
	}
	cart, err := starlark.LoadDir(cfg.Cartridge, nil)
	if err != nil {
		t.Fatal(err)
	}
	sf, err := store.CreateSQLite(dbPath, store.Meta{WorldSeed: 42}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(sf, cart, []abi.ActorRecord{
		{ActorID: "p1", Role: "player"},
		{ActorID: "p2", Role: "player"},
		{ActorID: "ref", Role: "dm"},
	}, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	orch, err := runner.NewOrchestrator(e, cfg, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := orch.Run(ctx)
	e.Close()
	sf.Close()
	if err != nil {
		t.Fatalf("barrier run failed: %v", err)
	}
	if !res.Paused && !res.Ended {
		t.Fatalf("unexpected result: %+v", res)
	}
	verifyDB(t, dbPath)

	// Inspect input_log:
	// - Step 1: p1 got engine:default_action, p2 got its REAL model m/p2-m (NOT clobbered!).
	// - Later step: both p1 and p2 got engine:default_action.
	// - DM never self-woke infinitely (dmCalls <= 3).
	ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	inputs, err := ro.InputsAfter(0, 1000)
	if err != nil {
		t.Fatal(err)
	}

	var p1FirstModel, p2FirstModel string
	bothForcedStep := false
	defaultsByStep := map[uint64]int{}
	for _, in := range inputs {
		if in.Kind != store.KindAction {
			continue
		}
		if in.ActorID == "p1" && p1FirstModel == "" {
			p1FirstModel = in.ModelID
		}
		if in.ActorID == "p2" && p2FirstModel == "" {
			p2FirstModel = in.ModelID
		}
		if in.ModelID == engine.ModelDefault {
			defaultsByStep[in.ResolvedStep]++
			if defaultsByStep[in.ResolvedStep] >= 2 {
				bothForcedStep = true
			}
		}
	}
	if p1FirstModel != engine.ModelDefault {
		t.Errorf("turn 1 p1 model = %q, want %q", p1FirstModel, engine.ModelDefault)
	}
	if p2FirstModel != "m/p2-m" {
		t.Errorf("turn 1 p2 was clobbered! model = %q, want %q", p2FirstModel, "m/p2-m")
	}
	if !bothForcedStep {
		t.Errorf("expected a step where both failed seats were forced together; defaultsByStep=%v", defaultsByStep)
	}
	if dmCalls.Load() > 4 {
		t.Errorf("DM act_when:on_event spun in a self-wake loop! calls=%d", dmCalls.Load())
	}
	// Verify refusal telemetry recorded error_kind="refusal" and p1 did NOT retry on turn 1.
	tel, err := ro.RunnerTelemetry(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	refusalRows := 0
	for _, row := range tel {
		if row.ErrorKind == "refusal" {
			refusalRows++
		}
	}
	if refusalRows < 2 {
		t.Errorf("expected at least 2 refusal telemetry rows, got %d", refusalRows)
	}
}

func TestStuckStepGuardOnScarredWorldSuccessor(t *testing.T) {
	// (c) scarred_world successor has NO DefaultAction -> force_advance_step makes zero progress.
	// Verify if_stuck: pause pauses cleanly and logs blocking actor; if_stuck: abort returns *StuckError.
	failKind := "mock-always-refuse"
	failMock := &mockRunner{
		kind:   failKind,
		prefix: "m",
		onTurn: func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
			return runner.TurnResult{
				Outcome:     runner.OutcomeRefusal,
				ErrorKind:   "refusal",
				ErrorDetail: "cannot excavate",
				Calls:       []runner.CallMetrics{{ErrorKind: "refusal"}},
			}, nil
		},
	}
	registerTestBackend(t, failKind, failMock)

	for _, mode := range []string{"pause", "abort"} {
		t.Run("if_stuck_"+mode, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "stuck_"+mode+".sqlite")
			cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 5
config:
  ore: 20
backends:
  refuser: { kind: %s }
seats:
  asher: { role: polity, backend: bot:digger }
  brin:  { role: polity, backend: bot:digger }
new_actors:
  successor:
    backend: refuser
    model: ref-m
on_failure:
  retries: 0
  then: default_action
  if_stuck: %s
`, scarredWorldDir, dbPath, failKind, mode)

			cfg, err := runner.ParseConfig([]byte(cfgYAML), ".")
			if err != nil {
				t.Fatal(err)
			}
			cart, err := starlark.LoadDir(cfg.Cartridge, cfg.Config)
			if err != nil {
				t.Fatal(err)
			}
			sf, err := store.CreateSQLite(dbPath, store.Meta{WorldSeed: 5}, store.SQLiteOptions{})
			if err != nil {
				t.Fatal(err)
			}
			e, err := engine.New(sf, cart, []abi.ActorRecord{
				{ActorID: "asher", Role: "polity"},
				{ActorID: "brin", Role: "polity"},
			}, engine.Options{FlushEvery: 1})
			if err != nil {
				t.Fatal(err)
			}
			var logBuf bytes.Buffer
			orch, err := runner.NewOrchestrator(e, cfg, runner.RunOptions{Log: &logBuf})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			res, runErr := orch.Run(ctx)
			e.Close()
			sf.Close()

			if mode == "pause" {
				if runErr != nil || !res.Paused || !slices.ContainsFunc(res.StuckActors, func(s string) bool { return strings.HasPrefix(s, "heir_") }) {
					t.Fatalf("if_stuck=pause: got res=%+v err=%v\nlog:\n%s", res, runErr, logBuf.String())
				}
				if !strings.Contains(logBuf.String(), "heir_") {
					t.Errorf("expected log to name blocking actor, got:\n%s", logBuf.String())
				}
				verifyDB(t, dbPath)
			} else {
				var stuck *runner.StuckError
				if !errors.As(runErr, &stuck) {
					t.Fatalf("if_stuck=abort: expected *runner.StuckError, got res=%+v err=%v", res, runErr)
				}
				if len(stuck.Actors) == 0 || !strings.HasPrefix(stuck.Actors[0], "heir_") {
					t.Errorf("unexpected stuck actors: %v", stuck.Actors)
				}
			}
		})
	}
}

func TestSingleWriterStressForkSlicingAndStopCostLimit(t *testing.T) {
	mockKind := "mock-priced-notebook"
	mock := &mockRunner{
		kind:   mockKind,
		prefix: "m",
		onTurn: func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
			nb := fmt.Sprintf("notes-for-%s-at-step-%d", tc.ActorID, tc.BasisStep)
			return pickMonbattleMove(ctx, tc, "Audience-friendly move rationale.", nb), nil
		},
	}
	registerTestBackend(t, mockKind, mock)

	dbPath := filepath.Join(t.TempDir(), "stress_fork.sqlite")
	// Pricing: input = $1000/1M, output = $5000/1M -> 100 prompt + 20 completion = 200,000 microUSD ($0.20) per call!
	// With max_cost_usd: 0.60, run should pause cleanly after ~3-4 calls (~2 steps), then resume cleanly.
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_cost_usd: 0.60
pricing:
  priced-m: { input: 1000.0, cached_input: 100.0, cache_write: 0.0, output: 5000.0 }
backends:
  b: { kind: %s }
seats:
  p1: { role: player, backend: b, model: priced-m }
  p2: { role: player, backend: b, model: priced-m }
`, monbattleDir, dbPath, mockKind)

	cfg, err := runner.ParseConfig([]byte(cfgYAML), ".")
	if err != nil {
		t.Fatal(err)
	}
	cart, err := starlark.LoadDir(cfg.Cartridge, nil)
	if err != nil {
		t.Fatal(err)
	}
	sf, err := store.CreateSQLite(dbPath, store.Meta{WorldSeed: 42}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(sf, cart, []abi.ActorRecord{
		{ActorID: "p1", Role: "player"},
		{ActorID: "p2", Role: "player"},
	}, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}

	// Single-writer stress: hammer e.RecordRunnerCommit concurrently from 8 goroutines
	// while the orchestrator is actively stepping and writing telemetry + notebooks!
	var stressErr atomic.Value
	var stressWG sync.WaitGroup
	stopStress := make(chan struct{})
	for g := range 8 {
		stressWG.Add(1)
		go func(id int) {
			defer stressWG.Done()
			for n := 0; n < 40; n++ {
				select {
				case <-stopStress:
					return
				default:
				}
				err := e.RecordRunnerCommit(store.RunnerCommit{
					Telemetry: []store.RunnerTelemetryRow{{
						Step:           0,
						ActorID:        fmt.Sprintf("stress-%d", id),
						RunnerKind:     "stress",
						RequestedModel: "unpriced-stress-model",
					}},
					Notebooks: []store.SeatNotebookRow{{
						Step:    uint64(n % 2),
						ActorID: fmt.Sprintf("stress-%d", id),
						Content: fmt.Sprintf("burst-%d-%d", id, n),
					}},
				})
				if err != nil {
					stressErr.Store(err)
					return
				}
			}
		}(g)
	}

	orch, err := runner.NewOrchestrator(e, cfg, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res1, err := orch.Run(ctx)
	close(stopStress)
	stressWG.Wait()
	e.Close()
	sf.Close()

	if v := stressErr.Load(); v != nil {
		t.Fatalf("single-writer stress hit SQLite error: %v", v)
	}
	if err != nil || !res1.Paused || !strings.Contains(res1.PauseReason, "max_cost_usd") {
		t.Fatalf("expected pause on max_cost_usd, got res=%+v err=%v", res1, err)
	}
	verifyDB(t, dbPath)

	// Resume with unlimited cost budget so the match finishes cleanly.
	cfg2, err := runner.ParseConfig([]byte(strings.Replace(cfgYAML, "max_cost_usd: 0.60", "max_cost_usd: 0", 1)), ".")
	if err != nil {
		t.Fatal(err)
	}
	sf2, err := store.OpenSQLite(dbPath, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := engine.Resume(sf2, starlark.Load, nil, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	orch2, err := runner.NewOrchestrator(e2, cfg2, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	res2, err := orch2.Run(ctx)
	e2.Close()
	sf2.Close()
	if err != nil || !res2.Ended {
		t.Fatalf("expected resumed run to finish, got res=%+v err=%v", res2, err)
	}
	verifyDB(t, dbPath)

	// Fork at step 2 and verify seat_notebooks, runner_telemetry, and runner_seats
	// are copied strictly for step <= 2 (and nothing from step > 2).
	forkPath := filepath.Join(t.TempDir(), "fork_step2.sqlite")
	if err := engine.ForkSQLite(dbPath, starlark.Load, 2, forkPath, "branch at 2", store.SQLiteOptions{}); err != nil {
		t.Fatalf("ForkSQLite failed: %v", err)
	}
	verifyDB(t, forkPath)

	forkDB, err := store.OpenSQLite(forkPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer forkDB.Close()

	telAll, err := forkDB.RunnerTelemetry(0, 10000)
	if err != nil || len(telAll) == 0 {
		t.Fatalf("forked telemetry missing: len=%d err=%v", len(telAll), err)
	}
	for _, r := range telAll {
		if r.Step > 2 {
			t.Errorf("forked telemetry leaked future step %d > 2", r.Step)
		}
	}
	nbAll, err := forkDB.SeatNotebooks(0, 10000)
	if err != nil || len(nbAll) == 0 {
		t.Fatalf("forked notebooks missing: len=%d err=%v", len(nbAll), err)
	}
	for _, n := range nbAll {
		if n.Step > 2 {
			t.Errorf("forked notebook leaked future step %d > 2", n.Step)
		}
	}
	seatsAll, err := forkDB.RunnerSeats(10000)
	if err != nil || len(seatsAll) == 0 {
		t.Fatalf("forked runner_seats missing: len=%d err=%v", len(seatsAll), err)
	}
	for _, s := range seatsAll {
		if s.FromStep > 2 {
			t.Errorf("forked runner_seats leaked future from_step %d > 2", s.FromStep)
		}
	}

	// Verify SQLite NULL vs priced cost in raw SQL AND verify fork step-indexing:
	// notes & telemetry are stamped with targetStep = basisStep + 1, so step 3's
	// move (chosen at basisStep=2) must NOT appear in a fork at step 2!
	for _, n := range nbAll {
		if strings.Contains(n.Content, "at-step-2") {
			t.Errorf("fork at step 2 leaked notebook written while deciding step 3: %+v", n)
		}
	}
	rawDB, err := sql.Open("sqlite", forkPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var nullCount, pricedCount int
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM runner_telemetry WHERE estimated_cost_microusd IS NULL`).Scan(&nullCount); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.QueryRow(`SELECT COUNT(*) FROM runner_telemetry WHERE estimated_cost_microusd = 200000`).Scan(&pricedCount); err != nil {
		t.Fatal(err)
	}
	if nullCount == 0 || pricedCount == 0 {
		t.Errorf("expected both NULL unpriced rows and priced=200000 rows; got null=%d priced=%d", nullCount, pricedCount)
	}
}

func TestResumeDoesNotReplayOldChronicleAndBoundsLargeHistory(t *testing.T) {
	// 1. Unit-test chronicle bounding keeps the most recent events within maxBytes.
	var huge []store.ActorEvent
	for i := uint64(1); i <= 200; i++ {
		huge = append(huge, store.ActorEvent{
			Seq:     i,
			Step:    i,
			EventID: fmt.Sprintf("ev-%04d", i),
			Type:    "big_event",
			Payload: map[string]abi.Value{"msg": abi.Str(strings.Repeat("x", 200))},
		})
	}
	bounded, omitted := runner.BoundChronicleEvents(huge, 2000)
	if !omitted || len(bounded) == 0 || len(bounded) >= len(huge) {
		t.Fatalf("expected chronicle to be bounded: omitted=%v len=%d/%d", omitted, len(bounded), len(huge))
	}
	if bounded[len(bounded)-1].Seq != 200 {
		t.Errorf("expected newest event seq=200 to be preserved, got %d", bounded[len(bounded)-1].Seq)
	}

	// 2. Resume at step 2: first resumed turn must skip step 1 events (already seen
	// before pausing at step 2) while STILL delivering step 2's events (the outcome
	// of p1's last move at basisStep=1)!
	var capturedMu sync.Mutex
	var firstResumedEvents []store.ActorEvent
	var captureChronicle atomic.Bool

	mockKind := "mock-resume-chronicle"
	mock := &mockRunner{
		kind:   mockKind,
		prefix: "m",
		onTurn: func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
			if captureChronicle.CompareAndSwap(true, false) {
				capturedMu.Lock()
				firstResumedEvents = slices.Clone(tc.Chronicle)
				capturedMu.Unlock()
			}
			return pickMonbattleMove(ctx, tc, "Testing resume chronicle cursor.", ""), nil
		},
	}
	registerTestBackend(t, mockKind, mock)

	dbPath := filepath.Join(t.TempDir(), "resume_chron.sqlite")
	yaml1 := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_steps: 2
backends:
  b: { kind: %s }
seats:
  p1: { role: player, backend: b, model: m1 }
  p2: { role: player, backend: bot:greedy }
`, monbattleDir, dbPath, mockKind)

	cfg1, err := runner.ParseConfig([]byte(yaml1), ".")
	if err != nil {
		t.Fatal(err)
	}
	cart, err := starlark.LoadDir(cfg1.Cartridge, nil)
	if err != nil {
		t.Fatal(err)
	}
	sf, err := store.CreateSQLite(dbPath, store.Meta{WorldSeed: 42}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e1, err := engine.New(sf, cart, []abi.ActorRecord{
		{ActorID: "p1", Role: "player"},
		{ActorID: "p2", Role: "player"},
	}, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	orch1, err := runner.NewOrchestrator(e1, cfg1, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := orch1.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e1.Close()
	sf.Close()

	// Resume at step 2 with max_steps: 3 and verify first turn sees ONLY step 2's
	// events (outcome of p1's last move) and ZERO step 1 events!
	captureChronicle.Store(true)
	cfg2, err := runner.ParseConfig([]byte(strings.Replace(yaml1, "max_steps: 2", "max_steps: 3", 1)), ".")
	if err != nil {
		t.Fatal(err)
	}
	sf2, err := store.OpenSQLite(dbPath, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := engine.Resume(sf2, starlark.Load, nil, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	orch2, err := runner.NewOrchestrator(e2, cfg2, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch2.Run(ctx); err != nil {
		t.Fatal(err)
	}
	e2.Close()
	sf2.Close()

	capturedMu.Lock()
	evs := firstResumedEvents
	capturedMu.Unlock()
	if len(evs) == 0 {
		t.Fatalf("first turn after resume missed step 2 outcome events (got 0 events)")
	}
	for _, ev := range evs {
		if ev.Step < 2 {
			t.Errorf("first turn after resume replayed old step %d event as new: %+v", ev.Step, ev)
		}
	}
}

func TestDynamicBotInNewActorsAndExternalTurnTimeout(t *testing.T) {
	// 1. Dynamic cartridge bot assigned via new_actors on spawn_actor (including connect log).
	cartDir := t.TempDir()
	cartSrc := `
def init(ctx, world):
    return [mut.create("state", "state", {"phase": "founder", "done": 0})]

def check_gate(world, pending, controls):
    st = world.get_entity("state")
    if st.get("done") >= 2:
        return gate.ended("heir finished")
    if st.get("phase") == "founder":
        if not pending:
            return gate.wait({"founder": ["summon"]})
        return gate.run("turn", 1, requests = pending)
    if st.get("phase") == "waiting_connect":
        if "heir" not in world.connected_actors():
            return gate.wait({"heir": []})
        return gate.run("arrival", 0)
    if not pending:
        return gate.wait({"heir": ["work"]})
    return gate.run("turn", 1, requests = pending)

def summon(ctx, world, args):
    return [
        mut.spawn_actor("heir", "successor"),
        mut.retire_actor("founder"),
        mut.set_prop("state", "phase", "waiting_connect"),
    ]

def arrival(ctx, world):
    return [mut.set_prop("state", "phase", "heir")]

def work(ctx, world, args):
    return [mut.add("state", "done", 1)]

def project_view(ctx, world):
    return lens.view(entities = world.entities_by_kind("state"))

def helper_bot(ctx, view):
    if ctx.role == "founder":
        return action("summon", rationale = "passing torch")
    return action("work", rationale = "doing successor work")

cartridge(
    name = "dynbot",
    version = "1.0.0",
    entity_kinds = ["state"],
    init = init,
    check_gate = check_gate,
    project_view = project_view,
    bots = {"helper": helper_bot},
    verbs = [
        verb("summon", summon, roles = ["founder"]),
        verb("work", work, roles = ["successor"]),
    ],
    on_step_end = [hook("arrival", arrival, step_kinds = ["arrival"])],
)
`
	if err := writeFileHelper(filepath.Join(cartDir, "cartridge.star"), []byte(cartSrc)); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "dynbot.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 1
seats:
  founder: { role: founder, backend: bot:helper }
new_actors:
  successor: { backend: bot:helper }
`, cartDir, dbPath)
	cfg, err := runner.ParseConfig([]byte(cfgYAML), ".")
	if err != nil {
		t.Fatal(err)
	}
	cart, err := starlark.LoadDir(cfg.Cartridge, nil)
	if err != nil {
		t.Fatal(err)
	}
	sf, err := store.CreateSQLite(dbPath, store.Meta{WorldSeed: 1}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(sf, cart, []abi.ActorRecord{{ActorID: "founder", Role: "founder"}}, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	orch, err := runner.NewOrchestrator(e, cfg, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := orch.Run(ctx)
	e.Close()
	sf.Close()
	if err != nil || !res.Ended || res.EndReason != "heir finished" {
		t.Fatalf("dynamic bot in new_actors failed: res=%+v err=%v", res, err)
	}
	verifyDB(t, dbPath)

	// 2. External player seat with explicit turn_timeout and act_when: awaited times out cleanly.
	dbExt := filepath.Join(t.TempDir(), "ext_timeout.sqlite")
	extYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_steps: 1
seats:
  p1: { role: player, backend: external, act_when: awaited, turn_timeout: 150ms }
  p2: { role: player, backend: bot:greedy }
on_failure:
  then: default_action
`, monbattleDir, dbExt)
	cfgExt, err := runner.ParseConfig([]byte(extYAML), ".")
	if err != nil {
		t.Fatal(err)
	}
	monCart, err := starlark.LoadDir(cfgExt.Cartridge, nil)
	if err != nil {
		t.Fatal(err)
	}
	sfExt, err := store.CreateSQLite(dbExt, store.Meta{WorldSeed: 42}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	eExt, err := engine.New(sfExt, monCart, []abi.ActorRecord{
		{ActorID: "p1", Role: "player"},
		{ActorID: "p2", Role: "player"},
	}, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	orchExt, err := runner.NewOrchestrator(eExt, cfgExt, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	resExt, err := orchExt.Run(ctx)
	eExt.Close()
	sfExt.Close()
	if err != nil || !resExt.Paused || resExt.Step != 1 {
		t.Fatalf("expected external player timeout to force step 1, got res=%+v err=%v", resExt, err)
	}
	verifyDB(t, dbExt)
}

func writeFileHelper(path string, data []byte) error {
	return os.WriteFile(path, data, 0o600)
}

// A step that force_advance_step runs need not settle the seats that failed: a dm
// edit that came in just before goes first. They must then be forced in the next
// step, without asking their models again.
func TestFailedSeatIsForcedAgainAfterAnotherStep(t *testing.T) {
	m, res, err, models := runForceTest(t, 1)
	if err != nil || !res.Ended {
		t.Fatalf("run: %+v, %v", res, err)
	}
	// The refused turn is the default action's, and the next turn is the model's again.
	if want := []string{engine.ModelDefault, "m/p1-m"}; !slices.Equal(models, want) || m.callCount.Load() != 2 {
		t.Errorf("actions by %q after %d model calls, want %q after 2", models, m.callCount.Load(), want)
	}
}

// Forced steps that never settle the failed seat do not go on for ever.
func TestForcingStopsWhenItNeverSettlesTheSeat(t *testing.T) {
	m, res, err, models := runForceTest(t, 1000)
	var stuck *runner.StuckError
	if !errors.As(err, &stuck) || len(models) != 0 || m.callCount.Load() != 1 {
		t.Errorf("run: %+v, %v; actions by %q after %d model calls, want a StuckError after 1", res, err, models, m.callCount.Load())
	}
}

// runForceTest plays a cartridge whose first edits forced steps are not the seat's,
// with a model that refuses its first turn. It returns who took each action.
func runForceTest(t *testing.T, edits int) (*mockRunner, runner.RunResult, error, []string) {
	t.Helper()
	cartDir := t.TempDir()
	// A forced step is an edit of its own, as when it meets one of a dm. No time
	// passes, so the seat's two turns have the same prompt step.
	if err := os.WriteFile(filepath.Join(cartDir, "cartridge.star"), fmt.Appendf(nil, `
EDITS = %d

def init(ctx, world):
    return [mut.create("state", "state", {"turns": 0, "edits": 0})]

def check_gate(world, pending, controls):
    state = world.get_entity("state")
    awaited = {"p1": ["finish"]}
    if state.get("turns") == 2:
        return gate.ended("done")
    if any([c.kind == "force_advance_step" for c in controls]) and state.get("edits") < EDITS:
        return gate.run("edit", 0, awaited = awaited)
    if pending:
        return gate.run("turn", 0, requests = pending, awaited = awaited)
    return gate.wait(awaited)

def edit(ctx, world):
    return [mut.set_prop("state", "edits", world.get_entity("state").get("edits") + 1)]

def finish(ctx, world, args):
    return [mut.set_prop("state", "turns", world.get_entity("state").get("turns") + 1)]

def default_action(ctx, world):
    return action("finish", {}) if world.get_entity("state").get("edits") == EDITS else None

def project_view(ctx, world):
    return lens.view(entities = list(world.entities_by_kind("state")))

cartridge(
    name = "forcetest",
    version = "1.0.0",
    entity_kinds = ["state"],
    verbs = [verb("finish", finish, roles = ["player"])],
    init = init,
    check_gate = check_gate,
    default_action = default_action,
    project_view = project_view,
    on_step_end = [hook("edit", edit, step_kinds = ["edit"])],
)
`, edits), 0o600); err != nil {
		t.Fatal(err)
	}

	m := &mockRunner{kind: fmt.Sprintf("mock-force-%d", edits), prefix: "m"}
	m.onTurn = func(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
		if m.callCount.Load() == 1 {
			return runner.TurnResult{Outcome: runner.OutcomeRefusal, ErrorKind: "refusal"}, nil
		}
		reply, err := tc.MCP.CallTool(ctx, "finish", map[string]any{
			"request_id": tc.RequestID, "basis_step": tc.BasisStep, "rationale": "done",
		})
		if err != nil {
			return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorDetail: err.Error()}, err
		}
		return runner.TurnResult{Outcome: runner.OutcomeActed, ActionStatus: reply.Status, ResolvedStep: reply.Step}, nil
	}
	registerTestBackend(t, m.kind, m)

	cfg, err := runner.ParseConfig([]byte(fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop: { max_steps: 100 }
backends:
  b1: { kind: %s }
seats:
  p1: { role: player, backend: b1, model: p1-m }
on_failure: { then: default_action, if_stuck: abort }
`, cartDir, filepath.Join(t.TempDir(), "force.sqlite"), m.kind)), ".")
	if err != nil {
		t.Fatal(err)
	}
	cart, err := starlark.LoadDir(cfg.Cartridge, nil)
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMem(store.Meta{WorldSeed: 42})
	e, err := engine.New(st, cart, []abi.ActorRecord{{ActorID: "p1", Role: "player"}}, engine.Options{FlushEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	orch, err := runner.NewOrchestrator(e, cfg, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, runErr := orch.Run(ctx)
	inputs, err := st.InputsAfter(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var models []string
	for _, in := range inputs {
		if in.Kind == store.KindAction {
			models = append(models, in.ModelID)
		}
	}
	return m, res, runErr, models
}

// A connection left open holds up the shutdown of the server at the end of a run.
func TestMCPClientCloseEndsItsConnections(t *testing.T) {
	var mu sync.Mutex
	open := map[net.Conn]http.ConnState{}
	opened := 0
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	srv := httptest.NewUnstartedServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, nil))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		switch s {
		case http.StateNew:
			opened++
			open[c] = s
		case http.StateClosed:
			delete(open, c)
		default:
			open[c] = s
		}
	}
	srv.Start()
	defer srv.Close()

	c, err := runner.ConnectMCP(context.Background(), srv.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		mu.Lock()
		left, n := len(open), opened
		mu.Unlock()
		if left == 0 && n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d connections still open after Close", left, n)
		}
	}
}
