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
	"github.com/Zbot21/AGE/pkg/transport/host"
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
		var settingsBytes, agentsMCPBytes []byte
		if wd != "" {
			settingsBytes, _ = os.ReadFile(filepath.Join(wd, "agy_settings.json"))
			agentsMCPBytes, _ = os.ReadFile(filepath.Join(wd, ".agents", "mcp_config.json"))
		}
		report := map[string]any{
			"workdir":       wd,
			"workdir_perm":  modePerm,
			"args":          os.Args[1:],
			"env":           envMap,
			"prompt":        string(promptBytes),
			"mcp_config":    string(mcpCfgBytes),
			"agy_settings":  string(settingsBytes),
			"agents_mcp":    string(agentsMCPBytes),
		}
		b, _ := json.Marshal(report)
		_ = os.WriteFile(reportPath, b, 0o600)
	}

	if mode == "spawn_orphan_and_hang" {
		// Spawn a child process in the same process group that sleeps 60s.
		child := exec.Command("sleep", "60")
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "spawn child:", err)
			return 2
		}
		if pidFile := os.Getenv("FAKE_CHILD_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		time.Sleep(time.Hour)
		return 0
	}

	if mode == "setsid_hang" {
		// Spawn a child that detaches via Setsid while inheriting stdout/stderr,
		// reproducing the setsid hang bug if cmd.WaitDelay is not set!
		child := exec.Command("sleep", "10")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "spawn setsid child:", err)
			return 2
		}
		if pidFile := os.Getenv("FAKE_CHILD_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		time.Sleep(time.Hour)
		return 0
	}

	if mode == "spawn_stubborn_and_exit" {
		// Spawn a helper in the SAME process group that traps SIGTERM, then exit immediately!
		child := exec.Command("sh", "-c", "trap '' TERM; sleep 60")
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "spawn stubborn child:", err)
			return 2
		}
		if pidFile := os.Getenv("FAKE_CHILD_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		// Give shell a tiny moment to install trap, then exit without acting!
		time.Sleep(50 * time.Millisecond)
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
	if mode == "play_after_delay" {
		delayMs, _ := strconv.Atoi(os.Getenv("FAKE_DELAY_MS"))
		if delayMs > 0 {
			time.Sleep(time.Duration(delayMs) * time.Millisecond)
		}
		// Submit action (may block waiting on opponent if simultaneous!), then print usage + note.
		args["request_id"] = reqID
		args["basis_step"] = step
		args["rationale"] = "Delayed harness move for simultaneous test."
		reply, err := client.CallTool(ctx, verb, args)
		if err != nil || reply.IsError {
			fmt.Fprintf(os.Stderr, "delayed call tool failed: err=%v reply=%+v\n", err, reply)
			return 6
		}
		out, _ := json.Marshal(map[string]any{
			"model":             "delayed-cli",
			"prompt_tokens":     300,
			"completion_tokens": 50,
			"notebook_update":   fmt.Sprintf("delayed-note-%s-s%d", os.Getenv("AGE_ACTOR_ID"), step),
		})
		fmt.Println(string(out))
		return 0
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
		// Attempt a 2nd action right away (using step+1 if step 1 committed!) to prove
		// Host's single-action turn gate actively rejects it with turn_already_taken!
		if mode == "play_after_delay" {
		delayMs, _ := strconv.Atoi(os.Getenv("FAKE_DELAY_MS"))
		if delayMs > 0 {
			time.Sleep(time.Duration(delayMs) * time.Millisecond)
		}
		// Submit action (may block waiting on opponent if simultaneous!), then print usage + note.
		args["request_id"] = reqID
		args["basis_step"] = step
		args["rationale"] = "Delayed harness move for simultaneous test."
		reply, err := client.CallTool(ctx, verb, args)
		if err != nil || reply.IsError {
			fmt.Fprintf(os.Stderr, "delayed call tool failed: err=%v reply=%+v\n", err, reply)
			return 6
		}
		out, _ := json.Marshal(map[string]any{
			"model":             "delayed-cli",
			"prompt_tokens":     300,
			"completion_tokens": 50,
			"notebook_update":   fmt.Sprintf("delayed-note-%s-s%d", os.Getenv("AGE_ACTOR_ID"), step),
		})
		fmt.Println(string(out))
		return 0
	}

	args["request_id"] = reqID + "-second"
		args["basis_step"] = reply.State.Step
		reply2, _ := client.CallTool(ctx, verb, args)
		if secondReport := os.Getenv("FAKE_SECOND_ACTION_FILE"); secondReport != "" {
			if f, ferr := os.OpenFile(secondReport, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
				_, _ = f.WriteString(reply2.Raw + "\n")
				_ = f.Close()
			}
		}
		// Deliberately refuse to exit after submitting 1 action.
		time.Sleep(time.Hour)
		return 0
	}

	if mode == "play_slow_agy_json" {
		// Sleep 600ms after submitting move (longer than old 150ms grace!), then emit
		// real `agy --output-format stream-json` envelopes with usage + notebook_update.
		time.Sleep(600 * time.Millisecond)
		fmt.Println(`{"event":"init","conversation_id":"c1","init":{"model":"gemini-4-neon-low"}}`)
		fmt.Println(`{"event":"result","result":{"status":"SUCCESS","response":"{\"notebook_update\":\"agy-note-preserved\"}","usage":{"input_tokens":500,"output_tokens":80,"thinking_tokens":20,"cache_read_tokens":100}}}`)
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
				AgentsMCP   string            `json:"agents_mcp"`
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
			for _, required := range []string{"AGE_MCP_URL", "AGE_TOKEN", "AGE_BEARER_TOKEN", "AGE_ACTOR_ID", "AGE_ROLE", "AGE_MODEL_ID", "AGE_WORKDIR", "AGE_STEP", "AGE_PROMPT_FILE", "AGE_MCP_CONFIG_PATH"} {
				if rep.Env[required] == "" {
					t.Errorf("required seat env %s is empty", required)
				}
			}

			// Rule 3: Prompt contains rules.md + audience rationale wording; agy writes
			// .agents/mcp_config.json and real agy_settings.json permission deny rules.
			if !strings.Contains(strings.ToLower(rep.Prompt), "for the audience of the match") {
				t.Errorf("harness prompt missing audience-facing rationale wording")
			}
			if kind == "harness:agy" {
				if !strings.Contains(rep.AgentsMCP, `"serverUrl"`) || !strings.Contains(rep.AgentsMCP, `"Authorization"`) {
					t.Errorf("harness:agy missing .agents/mcp_config.json serverUrl/Authorization:\n%s", rep.AgentsMCP)
				}
				if !strings.Contains(rep.AgySettings, `"mcp(age/*)"`) || !strings.Contains(rep.AgySettings, `"command(*)"`) {
					t.Errorf("harness:agy settings missing documented permission rules:\n%s", rep.AgySettings)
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
	secondFile := filepath.Join(t.TempDir(), "second_action.txt")
	t.Setenv("FAKE_HARNESS_MODE", "play_and_hang")
	t.Setenv("FAKE_SECOND_ACTION_FILE", secondFile)

	dbPath := filepath.Join(t.TempDir(), "single_action.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_steps: 2
backends:
  hanging_cli:
    kind: harness:cmd
    command: %s
    pass_env: ["FAKE_HARNESS_MODE", "FAKE_SECOND_ACTION_FILE"]
    args_template: ["-test.run=^TestHelperHarnessProcess$"]
seats:
  p1:
    role: player
    backend: hanging_cli
    model: hang-cli
    turn_timeout: 25s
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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := orch.Run(ctx)
	elapsed := time.Since(t0)
	e.Close()
	sf.Close()
	if err != nil || !res.Paused || res.Step != 2 {
		t.Fatalf("expected clean pause at step 2, got res=%+v err=%v", res, err)
	}
	// Each step waits only postSubmitGrace (~5s), never the 25s turn_timeout.
	if elapsed > 16*time.Second {
		t.Errorf("harness turn did not complete promptly on host status transition: took %v", elapsed)
	}
	// Verify Host's single-action turn gate actively rejected the subprocess's 2nd move attempt
	// with turn_already_taken (server is still alive on step 1 -> step 2)!
	secondRaw, err := os.ReadFile(secondFile)
	if err != nil {
		t.Fatalf("expected subprocess to record 2nd action attempt result: %v", err)
	}
	if !strings.Contains(string(secondRaw), "turn_already_taken") {
		t.Errorf("expected 2nd action attempt to be rejected with turn_already_taken, got: %s", string(secondRaw))
	}
	verifySave(t, dbPath)
}

func TestHarnessPendingPeerWaitAndMaxConcurrent1PreservesUsageAndNotes(t *testing.T) {
	exe := testBinaryPath(t)
	t.Setenv("FAKE_HARNESS_MODE", "play_after_delay")

	// 1. Direct Sandbox test: PostSubmitGrace=100ms, peer stays SeatPending for 500ms
	// before settling to SeatCommitted, then harness prints usage+note 40ms later.
	// Proves PostSubmitGrace starts ONLY after SeatCommitted (never killing during pending peer wait!).
	t.Run("pending_does_not_start_post_submit_grace", func(t *testing.T) {
		scriptPath := filepath.Join(t.TempDir(), "slow_peer_harness.sh")
		script := `#!/bin/sh
sleep 0.55
echo '{"model":"m","prompt_tokens":200,"completion_tokens":40,"notebook_update":"survived-slow-peer"}'
`
		if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		var slotReleasedAt time.Duration
		sb := &harness.Sandbox{
			KillGrace:       150 * time.Millisecond,
			WaitDelay:       200 * time.Millisecond,
			PollInterval:    20 * time.Millisecond,
			PostSubmitGrace: 100 * time.Millisecond,
		}
		tc := &runner.TurnContext{
			ActorID:       "p1",
			Role:          "player",
			RequestID:     "p1-s0",
			MCPURL:        "http://127.0.0.1:1",
			BearerToken:   "tok",
			TurnTimeout:   2 * time.Second,
			ActionTimeout: 2 * time.Second,
			AcquireSlot: func(ctx context.Context) (func(), error) {
				return func() {
					if slotReleasedAt == 0 {
						slotReleasedAt = time.Since(start)
					}
				}, nil
			},
			CheckSeatStatus: func() (host.SeatStatus, error) {
				d := time.Since(start)
				if d < 50*time.Millisecond {
					return host.SeatMissing, nil
				}
				if d < 500*time.Millisecond {
					return host.SeatPending, nil
				}
				return host.SeatCommitted, nil
			},
		}
		res, err := sb.Run(context.Background(), tc, func(prep *harness.SeatPrep) (harness.Invocation, error) {
			return harness.Invocation{Command: scriptPath}, nil
		})
		if err != nil || res.Outcome != runner.OutcomeActed {
			t.Fatalf("expected OutcomeActed, got res=%+v err=%v", res, err)
		}
		if slotReleasedAt == 0 || slotReleasedAt > 250*time.Millisecond {
			t.Errorf("backend slot was not freed promptly on SeatPending! released at %v", slotReleasedAt)
		}
		if len(res.Calls) != 1 || !res.Calls[0].UsageKnown || res.Calls[0].PromptTokens != 200 || res.Calls[0].CompletionTokens != 40 {
			t.Errorf("usage lost during slow peer wait: %+v", res.Calls)
		}
		if res.NotebookUpdate == nil || *res.NotebookUpdate != "survived-slow-peer" {
			t.Errorf("notebook lost during slow peer wait: %v", res.NotebookUpdate)
		}
	})

	// 1b. Canceling ctx while seat is SeatPending must still grant postSubmitGrace
	// so the subprocess can flush usage & notebook instead of being killed immediately!
	t.Run("cancel_while_pending_preserves_usage_and_notes", func(t *testing.T) {
		scriptPath := filepath.Join(t.TempDir(), "cancel_pending_harness.sh")
		script := `#!/bin/sh
sleep 0.25
echo '{"model":"m","prompt_tokens":150,"completion_tokens":30,"notebook_update":"survived-cancel-while-pending"}'
`
		if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		sb := &harness.Sandbox{
			KillGrace:       150 * time.Millisecond,
			WaitDelay:       200 * time.Millisecond,
			PollInterval:    20 * time.Millisecond,
			PostSubmitGrace: 1 * time.Second,
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()
		tc := &runner.TurnContext{
			ActorID:       "p1",
			Role:          "player",
			RequestID:     "p1-s0",
			MCPURL:        "http://127.0.0.1:1",
			BearerToken:   "tok",
			TurnTimeout:   2 * time.Second,
			ActionTimeout: 2 * time.Second,
			CheckSeatStatus: func() (host.SeatStatus, error) {
				if time.Since(start) < 40*time.Millisecond {
					return host.SeatMissing, nil
				}
				return host.SeatPending, nil
			},
		}
		res, err := sb.Run(ctx, tc, func(prep *harness.SeatPrep) (harness.Invocation, error) {
			return harness.Invocation{Command: scriptPath}, nil
		})
		if err != nil || res.Outcome != runner.OutcomeActed {
			t.Fatalf("expected OutcomeActed on cancel-while-pending, got res=%+v err=%v", res, err)
		}
		if len(res.Calls) != 1 || !res.Calls[0].UsageKnown || res.Calls[0].PromptTokens != 150 || res.Calls[0].CompletionTokens != 30 {
			t.Errorf("usage lost when run stopped while pending: %+v", res.Calls)
		}
		if res.NotebookUpdate == nil || *res.NotebookUpdate != "survived-cancel-while-pending" {
			t.Errorf("notebook lost when run stopped while pending: %v", res.NotebookUpdate)
		}
	})

	// 2. End-to-end simultaneous match with max_concurrent: 1 and two harness seats
	// where the second seat takes 500ms: proves p1 releases the slot on SeatPending
	// so p2 runs right away and BOTH seats preserve their usage and notebooks!
	t.Run("max_concurrent_1_both_harnesses_preserve_usage_and_notes", func(t *testing.T) {
		t.Setenv("FAKE_DELAY_MS", "250")
		dbPath := filepath.Join(t.TempDir(), "max_conc1_harness.sqlite")
		cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
action_timeout: 5s
stop:
  max_steps: 1
pricing:
  delayed-cli: { input: 1.00, cached_input: 0.0, cache_write: 0.0, output: 10.00 }
backends:
  shared_cli:
    kind: harness:cmd
    command: %s
    max_concurrent: 1
    pass_env: ["FAKE_HARNESS_MODE", "FAKE_DELAY_MS"]
    args_template: ["-test.run=^TestHelperHarnessProcess$"]
seats:
  p1: { role: player, backend: shared_cli, model: delayed-cli, turn_timeout: 15s }
  p2: { role: player, backend: shared_cli, model: delayed-cli, turn_timeout: 15s }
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
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		res, err := orch.Run(ctx)
		elapsed := time.Since(t0)
		e.Close()
		sf.Close()
		if err != nil || !res.Paused || res.Step != 1 {
			t.Fatalf("max_concurrent=1 harness run failed: res=%+v err=%v", res, err)
		}
		// Must finish quickly (~0.6s), NOT stall 5s waiting for postSubmitGrace!
		if elapsed > 3*time.Second {
			t.Errorf("max_concurrent=1 harness stalled on pending seat: took %v", elapsed)
		}
		ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer ro.Close()
		tel, _ := ro.RunnerTelemetry(0, 10)
		if len(tel) != 2 {
			t.Fatalf("expected 2 telemetry rows, got %d", len(tel))
		}
		for _, r := range tel {
			if r.PromptTokens != 300 || r.CompletionTokens != 50 || r.EstimatedCostMicroUSD == nil || *r.EstimatedCostMicroUSD != 800 {
				t.Errorf("seat %s lost usage/cost under max_concurrent=1: %+v", r.ActorID, r)
			}
		}
		for _, id := range []string{"p1", "p2"} {
			nb, ok, _ := ro.LatestSeatNotebook(id)
			if !ok || !strings.Contains(nb.Content, "delayed-note-"+id) {
				t.Errorf("seat %s lost notebook under max_concurrent=1: ok=%v nb=%+v", id, ok, nb)
			}
		}
	})
}

func TestHarnessSlowAgyEnvelopeAndUsagePreserved(t *testing.T) {
	exe := testBinaryPath(t)
	t.Setenv("FAKE_HARNESS_MODE", "play_slow_agy_json")

	dbPath := filepath.Join(t.TempDir(), "slow_agy.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_steps: 1
pricing:
  gemini-4-neon-low: { input: 1.00, cached_input: 0.25, cache_write: 0.00, output: 10.00 }
backends:
  agy_fake:
    kind: harness:cmd
    command: %s
    pass_env: ["FAKE_HARNESS_MODE"]
    args_template: ["-test.run=^TestHelperHarnessProcess$"]
seats:
  p1: { role: player, backend: agy_fake, model: gemini-4-neon-low, turn_timeout: 15s }
  p2: { role: player, backend: bot:greedy }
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
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := orch.Run(ctx)
	e.Close()
	sf.Close()
	if err != nil || !res.Paused || res.Step != 1 {
		t.Fatalf("slow agy run failed: res=%+v err=%v", res, err)
	}

	ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	tel, err := ro.RunnerTelemetry(0, 10)
	if err != nil || len(tel) != 1 {
		t.Fatalf("expected 1 telemetry row, got %d err=%v", len(tel), err)
	}
	row := tel[0]
	// Real agy stream-json usage: input=500, cached=100, output=80 (already includes thinking=20!).
	// Cost = uncached(400)*1.00 + cached(100)*0.25 + completion(80)*10.00 = 400 + 25 + 800 = 1225 microUSD.
	if row.PromptTokens != 500 || row.CachedTokens != 100 || row.CompletionTokens != 80 {
		t.Errorf("lost agy usage fields: %+v", row)
	}
	if row.EstimatedCostMicroUSD == nil || *row.EstimatedCostMicroUSD != 1225 {
		t.Errorf("expected cost=1225 microUSD, got %v", row.EstimatedCostMicroUSD)
	}
	nb, ok, err := ro.LatestSeatNotebook("p1")
	if err != nil || !ok || nb.Content != "agy-note-preserved" {
		t.Errorf("lost agy notebook update: ok=%v nb=%+v err=%v", ok, nb, err)
	}
}

func TestHarnessAgyDefaultArgvAnd200KBPromptNoE2BIG(t *testing.T) {
	// Test default harness:agy invocation (NO args_template) with a 200 KB prompt
	// (>140 KB Linux MAX_ARG_STRLEN) via a tiny shell wrapper script as `command:`.
	dir := t.TempDir()
	argsOut := filepath.Join(dir, "argv.txt")
	stdinOut := filepath.Join(dir, "stdin.txt")
	scriptPath := filepath.Join(dir, "fake_agy.sh")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\ncat > %q\nexit 0\n", argsOut, stdinOut)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	agyRunner, err := harness.NewAgy("agy_cli", runner.BackendConfig{
		Kind:    "harness:agy",
		Command: scriptPath,
	}, runner.FactoryOptions{})
	if err != nil {
		t.Fatal(err)
	}

	hugeRules := strings.Repeat("Rule text line for E2BIG test.\n", 7000) // ~217 KB
	tc := &runner.TurnContext{
		ActorID:        "p1",
		Role:           "player",
		BasisStep:      0,
		RequestID:      "p1-nonce-s0-a0",
		MCPURL:         "http://127.0.0.1:9999",
		BearerToken:    "tok123",
		Model:          "gemini-4-neon-low",
		CanonicalModel: "harness:agy/gemini-4-neon-low",
		Params:         map[string]any{"effort": "low"},
		Rules:          hugeRules,
		StateJSON:      "{}",
		TurnTimeout:    5 * time.Second,
	}

	res, err := agyRunner.RunTurn(context.Background(), tc)
	if err != nil {
		t.Fatalf("200KB prompt failed to start (E2BIG?): %v (res=%+v)", err, res)
	}
	argvRaw, err := os.ReadFile(argsOut)
	if err != nil {
		t.Fatalf("fake_agy did not record argv: %v", err)
	}
	argvStr := string(argvRaw)
	for _, want := range []string{"--input-format", "stream-json", "--output-format", "--disable-slash-commands", "--settings", "--sandbox", "--model", "gemini-4-neon-low", "--effort", "low"} {
		if !strings.Contains(argvStr, want) {
			t.Errorf("default harness:agy argv missing %q:\n%s", want, argvStr)
		}
	}
	stdinRaw, err := os.ReadFile(stdinOut)
	if err != nil || len(stdinRaw) < 200_000 || !strings.Contains(string(stdinRaw), `"event":"user"`) {
		t.Errorf("expected >200KB stream-json user prompt on stdin, got len=%d err=%v", len(stdinRaw), err)
	}
}

func TestHarnessSetsidDoesNotHangAndStubbornHelperIsKilled(t *testing.T) {
	exe := testBinaryPath(t)

	// 1. Detached setsid child holding stdout/stderr must NOT hang timeout!
	t.Run("setsid_no_hang", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "setsid.pid")
		t.Setenv("FAKE_HARNESS_MODE", "setsid_hang")
		t.Setenv("FAKE_CHILD_PID_FILE", pidFile)

		sb := &harness.Sandbox{
			KillGrace:    150 * time.Millisecond,
			WaitDelay:    200 * time.Millisecond,
			PollInterval: 20 * time.Millisecond,
		}
		tc := &runner.TurnContext{
			ActorID:     "p1",
			Role:        "player",
			RequestID:   "p1-s0",
			MCPURL:      "http://127.0.0.1:1",
			BearerToken: "tok",
			TurnTimeout: 250 * time.Millisecond,
		}
		t0 := time.Now()
		res, err := sb.Run(context.Background(), tc, func(prep *harness.SeatPrep) (harness.Invocation, error) {
			return harness.Invocation{
				Command: exe,
				Args:    []string{"-test.run=^TestHelperHarnessProcess$"},
				PassEnv: []string{"FAKE_HARNESS_MODE", "FAKE_CHILD_PID_FILE"},
			}, nil
		})
		elapsed := time.Since(t0)
		// Clean up the setsid sleeper created by this test.
		if raw, rerr := os.ReadFile(pidFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && p > 0 {
				_ = syscall.Kill(p, syscall.SIGKILL)
			}
		}
		if err != nil || res.Outcome != runner.OutcomeTimeout {
			t.Fatalf("expected OutcomeTimeout, got res=%+v err=%v", res, err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("setsid child hung Sandbox.Run for %v!", elapsed)
		}
	})

	// 2. Stubborn helper ignoring SIGTERM left behind when main process exits MUST be SIGKILLed!
	t.Run("stubborn_helper_killed_on_exit", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "stubborn.pid")
		t.Setenv("FAKE_HARNESS_MODE", "spawn_stubborn_and_exit")
		t.Setenv("FAKE_CHILD_PID_FILE", pidFile)

		sb := &harness.Sandbox{
			KillGrace:    150 * time.Millisecond,
			WaitDelay:    200 * time.Millisecond,
			PollInterval: 20 * time.Millisecond,
		}
		tc := &runner.TurnContext{
			ActorID:     "p1",
			Role:        "player",
			RequestID:   "p1-s0",
			MCPURL:      "http://127.0.0.1:1",
			BearerToken: "tok",
			TurnTimeout: 5 * time.Second,
		}
		_, _ = sb.Run(context.Background(), tc, func(prep *harness.SeatPrep) (harness.Invocation, error) {
			return harness.Invocation{
				Command: exe,
				Args:    []string{"-test.run=^TestHelperHarnessProcess$"},
				PassEnv: []string{"FAKE_HARNESS_MODE", "FAKE_CHILD_PID_FILE"},
			}, nil
		})
		rawPID, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("stubborn child pid not recorded: %v", err)
		}
		childPID, _ := strconv.Atoi(strings.TrimSpace(string(rawPID)))
		alive := true
		for range 30 {
			if err := syscall.Kill(childPID, 0); err == syscall.ESRCH {
				alive = false
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if alive {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("stubborn helper pid=%d survived process-group SIGKILL cleanup!", childPID)
		}
	})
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
