package harness_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runner"
	"github.com/Zbot21/AGE/pkg/runner/harness"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

const monbattleDir = "../../../cartridges/monbattle"

// TestHelperHarnessProcess is invoked as a fake CLI binary by harness tests.
// Controlled via FAKE_HARNESS_MODE (passed through pass_env):
//   - "play": verifies sandbox isolation (0700 workdir, env scrubbing, MCP config, prompt),
//     connects over live Streamable HTTP MCP, submits one move, outputs JSON with notebook_update.
//   - "play_and_hang": submits one move over live MCP, then sleeps forever (tests host-status-driven
//     single-action turn completion that terminates the subprocess after 1 move).
//   - "spawn_orphan_and_hang": spawns a child sleeper process, writes child PID to FAKE_CHILD_PID_FILE,
//     and hangs forever (tests Unix -pgid SIGTERM/SIGKILL orphan cleanup on timeout/SIGINT).
func TestHelperHarnessProcess(t *testing.T) {
	mode := os.Getenv("FAKE_HARNESS_MODE")
	if mode == "" {
		return
	}
	os.Exit(runFakeHarness(mode))
}

func runFakeHarness(mode string) int {
	// 1. Record inspection report if requested.
	if reportPath := os.Getenv("FAKE_REPORT_FILE"); reportPath != "" {
		wd, _ := os.Getwd()
		info, _ := os.Stat(wd)
		var modePerm uint32
		if info != nil {
			modePerm = uint32(info.Mode().Perm())
		}
		envMap := map[string]string{}
		for _, e := range os.Environ() {
			k, v, ok := strings.Cut(e, "=")
			if ok {
				envMap[k] = v
			}
		}
		promptBytes, _ := os.ReadFile(os.Getenv("AGE_PROMPT_FILE"))
		mcpCfgBytes, _ := os.ReadFile(os.Getenv("AGE_MCP_CONFIG"))
		var settingsBytes []byte
		if wd != "" {
			settingsBytes, _ = os.ReadFile(filepath.Join(wd, "agy_settings.json"))
		}
		report := map[string]any{
			"workdir":       wd,
			"workdir_perm":  modePerm,
			"args":          os.Args[1:],
			"env":           envMap,
			"prompt":        string(promptBytes),
			"mcp_config":    string(mcpCfgBytes),
			"agy_settings":  string(settingsBytes),
		}
		b, _ := json.Marshal(report)
		_ = os.WriteFile(reportPath, b, 0o600)
	}

	if mode == "spawn_orphan_and_hang" {
		// Spawn a child process in the same process group that ignores nothing and sleeps 60s.
		child := exec.Command("sleep", "60")
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "spawn child:", err)
			return 2
		}
		if pidFile := os.Getenv("FAKE_CHILD_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		// Hang until killed by parent's -pgid supervision.
		time.Sleep(time.Hour)
		return 0
	}

	// Connect strictly over AGE's public Streamable HTTP MCP endpoint using seat bearer token.
	mcpURL := os.Getenv("AGE_MCP_URL")
	token := os.Getenv("AGE_BEARER_TOKEN")
	reqID := os.Getenv("AGE_REQUEST_ID")
	stepStr := os.Getenv("AGE_STEP")
	step, _ := strconv.ParseUint(stepStr, 10, 64)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := runner.ConnectMCP(ctx, mcpURL, token)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect mcp:", err)
		return 3
	}
	defer client.Close()

	snap, _, err := client.ReadState(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read state:", err)
		return 4
	}
	if snap.Status == abi.GateEnded {
		return 0
	}

	verb, args := "", map[string]any{}
	for _, a := range snap.Affordances {
		if a.Verb == "use_move" && len(a.DynamicEnums["move"]) > 0 {
			verb = "use_move"
			args = map[string]any{"move": a.DynamicEnums["move"][0]}
			break
		}
		if a.Verb == "switch_monster" && len(a.DynamicEnums["monster"]) > 0 {
			verb = "switch_monster"
			args = map[string]any{"monster": a.DynamicEnums["monster"][0]}
			break
		}
	}
	if verb == "" {
		fmt.Fprintln(os.Stderr, "no legal affordance")
		return 5
	}
	args["request_id"] = reqID
	args["basis_step"] = step
	args["rationale"] = "Harness CLI picked the legal opening move for the audience."

	reply, err := client.CallTool(ctx, verb, args)
	if err != nil || reply.IsError {
		fmt.Fprintf(os.Stderr, "call tool failed: err=%v reply=%+v\n", err, reply)
		return 6
	}

	if mode == "play_and_hang" {
		// Deliberately refuse to exit after submitting 1 action (would try to stay alive forever).
		// The harness sandbox must complete the turn as soon as host reports pending/committed!
		time.Sleep(time.Hour)
		return 0
	}

	out, _ := json.Marshal(map[string]any{
		"model":             "fake-cli-v1",
		"prompt_tokens":     60,
		"completion_tokens": 15,
		"notebook_update":   fmt.Sprintf("cli-note-step-%d", step),
	})
	fmt.Println(string(out))
	return 0
}

func testBinaryPath(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func verifySave(t *testing.T, dbPath string) {
	t.Helper()
	b, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := engine.Verify(b, starlark.Load, engine.VerifyOptions{StarlarkVersion: starlark.Version}); err != nil {
		t.Fatalf("engine.Verify failed: %v", err)
	}
}

func TestHarnessCmdAndAgyEndToEndIsolation(t *testing.T) {
	exe := testBinaryPath(t)

	for _, kind := range []string{"harness:cmd", "harness:agy"} {
		t.Run(kind, func(t *testing.T) {
			tmpDir := t.TempDir()
			reportFile := filepath.Join(tmpDir, "report.json")
			dbPath := filepath.Join(tmpDir, "match.sqlite")

			// Inject sensitive secrets into parent process environment that MUST be scrubbed!
			t.Setenv("OPENAI_API_KEY", "sk-secret-must-not-leak")
			t.Setenv("PEER_BEARER_TOKEN", "peer-secret-token")
			t.Setenv("AGE_DM_TOKEN", "dm-secret-token")
			t.Setenv("SAVE_SQLITE_PATH", dbPath)
			t.Setenv("ALLOWED_CUSTOM_VAR", "explicitly-allowed")
			t.Setenv("FAKE_HARNESS_MODE", "play")
			t.Setenv("FAKE_REPORT_FILE", reportFile)

			var argsSection string
			if kind == "harness:cmd" {
				argsSection = `args_template: ["-test.run=^TestHelperHarnessProcess$", "--", "--step={{STEP}}", "--prompt={{PROMPT_FILE}}"]`
			} else {
				argsSection = `args_template: ["-test.run=^TestHelperHarnessProcess$", "--", "--agy-config={{MCP_CONFIG}}"]`
			}

			cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
require_rationale: true
stop:
  max_steps: 2
backends:
  cli_runner:
    kind: %s
    command: %s
    allow_host_tools: false
    pass_env: ["FAKE_HARNESS_MODE", "FAKE_REPORT_FILE", "ALLOWED_CUSTOM_VAR"]
    %s
seats:
  p1:
    role: player
    backend: cli_runner
    model: test-cli
    turn_timeout: 15s
  p2:
    role: player
    backend: bot:greedy
`, monbattleDir, dbPath, kind, exe, argsSection)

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
			if err != nil || !res.Paused || res.Step != 2 {
				t.Fatalf("%s run failed: res=%+v err=%v\nlog:\n%s", kind, res, err, logBuf.String())
			}
			verifySave(t, dbPath)

			// Inspect captured subprocess sandbox report.
			rawRep, err := os.ReadFile(reportFile)
			if err != nil {
				t.Fatalf("missing harness report: %v", err)
			}
			var rep struct {
				WorkDir     string            `json:"workdir"`
				WorkDirPerm uint32            `json:"workdir_perm"`
				Env         map[string]string `json:"env"`
				Prompt      string            `json:"prompt"`
				MCPConfig   string            `json:"mcp_config"`
				AgySettings string            `json:"agy_settings"`
			}
			if err := json.Unmarshal(rawRep, &rep); err != nil {
				t.Fatal(err)
			}

			// Rule 1: Isolated 0700 workdir, wiped on exit!
			if rep.WorkDirPerm != 0o700 {
				t.Errorf("workdir perm = %#o, want 0700", rep.WorkDirPerm)
			}
			if _, err := os.Stat(rep.WorkDir); !os.IsNotExist(err) {
				t.Errorf("workdir %q was not wiped on exit (KeepWorkDirs=false)", rep.WorkDir)
			}

			// Rule 2: Strict env scrubbing!
			for _, forbidden := range []string{"OPENAI_API_KEY", "PEER_BEARER_TOKEN", "AGE_DM_TOKEN", "SAVE_SQLITE_PATH"} {
				if v, leaked := rep.Env[forbidden]; leaked {
					t.Errorf("env leaked %s=%q into harness subprocess!", forbidden, v)
				}
			}
			for k, v := range rep.Env {
				if strings.Contains(v, ".sqlite") {
					t.Errorf("env %s=%q leaked .sqlite save path!", k, v)
				}
			}
			if rep.Env["ALLOWED_CUSTOM_VAR"] != "explicitly-allowed" {
				t.Errorf("pass_env var ALLOWED_CUSTOM_VAR missing: %q", rep.Env["ALLOWED_CUSTOM_VAR"])
			}
			for _, required := range []string{"AGE_MCP_URL", "AGE_BEARER_TOKEN", "AGE_ACTOR_ID", "AGE_ROLE", "AGE_MODEL_ID", "AGE_WORKDIR", "AGE_STEP", "AGE_PROMPT_FILE"} {
				if rep.Env[required] == "" {
					t.Errorf("required seat env %s is empty", required)
				}
			}

			// Rule 3: Prompt contains rules.md + audience rationale wording; agy_settings locks out host tools.
			if !strings.Contains(strings.ToLower(rep.Prompt), "for the audience of the match") {
				t.Errorf("harness prompt missing audience-facing rationale wording")
			}
			if kind == "harness:agy" {
				if !strings.Contains(rep.AgySettings, `"allowHostTools": false`) || !strings.Contains(rep.AgySettings, `"mcp__age__*"`) {
					t.Errorf("harness:agy settings missing host-tool lockout:\n%s", rep.AgySettings)
				}
			}

			// Verify p1 actually played via harness (not default_action) with canonical model_id!
			ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			inputs, _ := ro.InputsAfter(0, 100)
			ro.Close()
			harnessActions := 0
			wantModel := kind + "/test-cli"
			for _, in := range inputs {
				if in.ActorID == "p1" && in.Kind == store.KindAction {
					if in.ModelID != wantModel {
						t.Errorf("p1 action model_id = %q, want %q", in.ModelID, wantModel)
					}
					harnessActions++
				}
			}
			if harnessActions != 2 {
				t.Errorf("expected 2 harness actions from p1, got %d", harnessActions)
			}

			// Verify notebook persisted on step 0 and injected on step 1!
			if !strings.Contains(rep.Prompt, "cli-note-step-0") {
				t.Errorf("step 1 harness prompt did not inject step 0 seat notebook:\n%s", rep.Prompt)
			}
		})
	}
}

func TestHarnessHostStatusSingleActionCompletion(t *testing.T) {
	exe := testBinaryPath(t)
	t.Setenv("FAKE_HARNESS_MODE", "play_and_hang")

	dbPath := filepath.Join(t.TempDir(), "single_action.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_steps: 1
backends:
  hanging_cli:
    kind: harness:cmd
    command: %s
    pass_env: ["FAKE_HARNESS_MODE"]
    args_template: ["-test.run=^TestHelperHarnessProcess$"]
seats:
  p1:
    role: player
    backend: hanging_cli
    model: hang-cli
    turn_timeout: 15s
  p2:
    role: player
    backend: bot:greedy
`, monbattleDir, dbPath, exe)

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
	orch, err := runner.NewOrchestrator(e, cfg, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := orch.Run(ctx)
	elapsed := time.Since(t0)
	e.Close()
	sf.Close()
	if err != nil || !res.Paused || res.Step != 1 {
		t.Fatalf("expected clean pause at step 1, got res=%+v err=%v", res, err)
	}
	// If it had waited for the 15s turn_timeout instead of host-status-driven completion,
	// elapsed would be >= 15s. It should finish in well under 4 seconds!
	if elapsed > 6*time.Second {
		t.Errorf("harness turn did not complete promptly on host status transition: took %v", elapsed)
	}
	verifySave(t, dbPath)
}

func TestHarnessProcessGroupOrphanCleanupOnTimeout(t *testing.T) {
	exe := testBinaryPath(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("FAKE_HARNESS_MODE", "spawn_orphan_and_hang")
	t.Setenv("FAKE_CHILD_PID_FILE", pidFile)

	sb := &harness.Sandbox{
		KillGrace:    200 * time.Millisecond,
		PollInterval: 20 * time.Millisecond,
	}
	tc := &runner.TurnContext{
		ActorID:     "p1",
		Role:        "player",
		BasisStep:   0,
		RequestID:   "p1-nonce-s0-a0",
		MCPURL:      "http://127.0.0.1:1",
		BearerToken: "tok",
		TurnTimeout: 300 * time.Millisecond,
	}

	res, err := sb.Run(context.Background(), tc, func(prep *harness.SeatPrep) (harness.Invocation, error) {
		return harness.Invocation{
			Command: exe,
			Args:    []string{"-test.run=^TestHelperHarnessProcess$"},
			PassEnv: []string{"FAKE_HARNESS_MODE", "FAKE_CHILD_PID_FILE"},
		}, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Outcome != runner.OutcomeTimeout || res.ErrorKind != "timeout" {
		t.Fatalf("expected OutcomeTimeout, got %+v", res)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child pid file not written: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || childPID <= 0 {
		t.Fatalf("bad child pid %q: %v", string(rawPID), err)
	}

	// Wait briefly for OS reaping and verify child process is completely gone (ESRCH)!
	alive := true
	for range 30 {
		if err := syscall.Kill(childPID, 0); err == syscall.ESRCH {
			alive = false
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if alive {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("orphan child process pid=%d survived -pgid cleanup!", childPID)
	}
}
