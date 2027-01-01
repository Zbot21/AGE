package harness_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runner"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

type fakeClaudeReport struct {
	Args   []string          `json:"args"`
	Env    map[string]string `json:"env"`
	Prompt string            `json:"prompt"`
	MCP    string            `json:"mcp"`
	Files  []string          `json:"files"`
}

// TestHelperClaudeProcess is the fake `claude`. Its output has the shape of a real
// `claude -p --output-format stream-json --include-partial-messages`.
func TestHelperClaudeProcess(t *testing.T) {
	mode := os.Getenv("FAKE_CLAUDE_MODE")
	if mode == "" {
		return
	}
	os.Exit(fakeClaude(mode))
}

func fakeClaude(mode string) int {
	emit := func(line string) { fmt.Println(line) }
	start := func(id, usage string) {
		emit(fmt.Sprintf(`{"type":"stream_event","event":{"type":"message_start","message":{"model":"claude-test-5","id":%q,"role":"assistant","content":[],"usage":%s}}}`, id, usage))
	}
	delta := func(stop, usage string) {
		emit(fmt.Sprintf(`{"type":"stream_event","event":{"type":"message_delta","delta":%s,"usage":%s}}`, stop, usage))
	}
	emit(`{"type":"system","subtype":"init","model":"claude-from-init","tools":["mcp__age__use_move"]}`)

	switch mode {
	case "refuse", "refuse_other_result", "refuse_no_partials":
		usage := `{"input_tokens":2,"cache_creation_input_tokens":900,"cache_read_input_tokens":4000,"output_tokens":0}`
		refusal := `"stop_reason":"refusal","stop_details":{"type":"refusal","category":"reasoning_extraction"}`
		if mode != "refuse_no_partials" {
			start("msg_1", usage)
			delta("{"+refusal+"}", usage)
		}
		emit(`{"type":"assistant","message":{"id":"x","model":"<synthetic>",` + refusal + `,"content":[{"type":"text","text":"API Error"}],"usage":{"input_tokens":0,"output_tokens":0}}}`)
		resultStop := "refusal"
		if mode != "refuse" {
			resultStop = "stop_sequence"
		}
		emit(`{"type":"result","subtype":"success","is_error":true,"stop_reason":"` + resultStop + `","terminal_reason":"api_error","api_error_status":null,"result":"API Error","usage":` + usage + `,"modelUsage":{"claude-test-5":{"inputTokens":2,"outputTokens":0,"cacheReadInputTokens":4000,"cacheCreationInputTokens":900}}}`)
		return 1
	case "signed_out":
		emit(`{"type":"assistant","error":"authentication_failed","message":{"id":"x","model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"Not logged in"}]}}`)
		emit(`{"type":"result","subtype":"success","is_error":true,"stop_reason":"stop_sequence","terminal_reason":"api_error","api_error_status":null,"result":"Not logged in · Please run /login","usage":{"input_tokens":0,"output_tokens":0},"modelUsage":{}}`)
		return 1
	case "no_model":
		emit(`{"type":"assistant","error":"model_not_found","message":{"id":"x","model":"<synthetic>","stop_reason":"stop_sequence","content":[]}}`)
		emit(`{"type":"result","subtype":"success","is_error":true,"stop_reason":"stop_sequence","terminal_reason":"api_error","api_error_status":404,"result":"There's an issue with the selected model","modelUsage":{}}`)
		return 1
	case "gave_up":
		emit(`{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"other","result":"reason given"}`)
		return 1
	case "overloaded":
		emit(`{"type":"result","subtype":"success","is_error":true,"stop_reason":"stop_sequence","terminal_reason":"api_error","api_error_status":529,"result":"Overloaded","modelUsage":{}}`)
		return 1
	case "hang":
		start("msg_1", `{"input_tokens":2,"cache_creation_input_tokens":100,"cache_read_input_tokens":0,"output_tokens":1}`)
		delta(`{"stop_reason":"tool_use"}`, `{"output_tokens":30}`) // the API may leave out what message_start gave
		start("msg_2", `{"input_tokens":2,"cache_creation_input_tokens":10,"cache_read_input_tokens":100,"output_tokens":1}`)
		time.Sleep(time.Hour)
	case "hang_no_partials":
		for range 2 { // one line for each content block, with the same usage
			emit(`{"type":"assistant","message":{"id":"msg_1","model":"claude-test-5","stop_reason":null,"content":[],"usage":{"input_tokens":2,"cache_creation_input_tokens":100,"cache_read_input_tokens":50,"output_tokens":3}}}`)
		}
		time.Sleep(time.Hour)
	}

	// Play, as told by the arguments and by stdin alone.
	flag := func(name string) string {
		if i := slices.Index(os.Args, name); i >= 0 && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
		return ""
	}
	prompt, _ := io.ReadAll(os.Stdin)
	mcpRaw, err := os.ReadFile(flag("--mcp-config"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	var mcp struct {
		Servers map[string]struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	_ = json.Unmarshal(mcpRaw, &mcp)
	report := fakeClaudeReport{Prompt: string(prompt), MCP: string(mcpRaw), Env: map[string]string{}}
	if i := slices.Index(os.Args, "--"); i >= 0 {
		report.Args = os.Args[i+1:]
	}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		report.Env[k] = v
	}
	files, _ := filepath.Glob("*")
	report.Files = files
	raw, _ := json.Marshal(report)
	_ = os.WriteFile(os.Getenv("FAKE_REPORT_FILE"), raw, 0o600)

	quoted := func(before string) string {
		_, rest, _ := strings.Cut(report.Prompt, before)
		s, _ := strconv.QuotedPrefix(rest)
		s, _ = strconv.Unquote(s)
		return s
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := runner.ConnectMCP(ctx, mcp.Servers["age"].URL, strings.TrimPrefix(mcp.Servers["age"].Headers["Authorization"], "Bearer "))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}
	defer client.Close()
	snap, _, err := client.ReadState(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 5
	}
	move := ""
	for _, a := range snap.Affordances {
		if a.Verb == "use_move" {
			move = a.DynamicEnums["move"][0]
		}
	}
	act := func(id, move string) runner.MCPToolReply {
		reply, err := client.CallTool(ctx, "use_move", map[string]any{
			"request_id": id, "basis_step": snap.Step, "move": move, "rationale": "For the audience.",
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		return reply
	}
	// An illegal move first: only the second request_id of the prompt can recover.
	usage := func(out int) string {
		return fmt.Sprintf(`{"input_tokens":5,"cache_creation_input_tokens":1000,"cache_read_input_tokens":2000,"output_tokens":%d}`, out)
	}
	if r := act(quoted("Use request_id: "), "no_such_move"); r.Status != "rejected" {
		fmt.Fprintf(os.Stderr, "illegal move: %+v\n", r)
		return 6
	}
	start("msg_1", usage(1))
	emit(`{"type":"assistant","message":{"id":"msg_1","model":"claude-test-5","stop_reason":null,"content":[{"type":"tool_use","name":"mcp__age__use_move","input":{}}],"usage":` + usage(3) + `}}`)
	delta(`{"stop_reason":"tool_use"}`, usage(40))
	if r := act(quoted("with a new request_id: "), move); r.Status != "committed" {
		fmt.Fprintf(os.Stderr, "legal move: %+v\n", r)
		return 7
	}
	// More output than the shared capture keeps, before the lines that matter.
	filler := `{"type":"system","subtype":"noise","content":"` + strings.Repeat("x", 1<<20) + `"}`
	for range 5 {
		emit(filler)
	}
	emit(`{"type":"assistant","message":{"id":"msg_2","model":"claude-test-5","stop_reason":null,"content":[{"type":"text","text":"My move {tackle} is in.\n\n{\"notebook_update\": \"they lead with {water}\"}"}],"usage":` + usage(3) + `}}`)
	// The last line comes without a newline.
	fmt.Print(`{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn","terminal_reason":"completed","result":"...","usage":` + usage(100) + `,"modelUsage":{"claude-test-5[1m]":{"inputTokens":10,"outputTokens":100,"cacheReadInputTokens":4000,"cacheCreationInputTokens":2000},"claude-small-5":{"inputTokens":7,"outputTokens":1,"cacheReadInputTokens":0,"cacheCreationInputTokens":0}}}`)
	return 0
}

// playClaude plays a first step of monbattle with a fake Claude Code as p1.
func playClaude(t *testing.T, mode, backendExtra, seatExtra string) (report *fakeClaudeReport, ro *store.SQLite, log string) {
	t.Helper()
	dir := t.TempDir()
	reportFile := filepath.Join(dir, "report.json")
	dbPath := filepath.Join(dir, "claude.sqlite")
	// The default argv goes to a script, which hands it on to the test binary.
	script := filepath.Join(dir, "claude")
	if err := os.WriteFile(script, []byte(fmt.Sprintf("#!/bin/sh\nexec %q '-test.run=^TestHelperClaudeProcess$' -- \"$@\"\n", testBinaryPath(t))), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_CLAUDE_MODE", mode)
	t.Setenv("FAKE_REPORT_FILE", reportFile)
	t.Setenv("CLAUDE_CONFIG_DIR", "/seat/claude-config")
	t.Setenv("ANTHROPIC_API_KEY", "sk-must-not-leak")
	t.Setenv("PEER_BEARER_TOKEN", "peer-secret")
	t.Setenv("AGE_DM_TOKEN", "dm-secret")
	t.Setenv("SAVE_SQLITE_PATH", dbPath)

	cfg, err := runner.ParseConfig([]byte(fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
action_timeout: 40s
require_rationale: true
stop: { max_steps: 1 }
pricing:
  claude-test: { input: 1.00, cached_input: 0.10, cache_write: 1.25, output: 5.00 }
  "harness:claude/claude-test": { input: 1.00, cached_input: 0.10, cache_write: 2.00, output: 5.00 }
backends:
  cc: { kind: "harness:claude", pass_env: [FAKE_CLAUDE_MODE, FAKE_REPORT_FILE]%s }
seats:
  p1: { role: player, backend: cc, model: claude-test, params: { effort: low }%s }
  p2: { role: player, backend: bot:greedy }
on_failure: { retries: 1 }
`, monbattleDir, dbPath, backendExtra, seatExtra)), ".")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Validate(context.Background(), cfg, runner.ValidateOptions{}); err != nil {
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
	e, err := engine.New(sf, cart, []abi.ActorRecord{{ActorID: "p1", Role: "player"}, {ActorID: "p2", Role: "player"}}, engine.Options{FlushEvery: 1})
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
	if err != nil || !res.Paused || res.Step != 1 {
		t.Fatalf("res=%+v err=%v\n%s", res, err, logBuf.String())
	}
	verifySave(t, dbPath)
	ro, err = store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ro.Close() })
	if raw, err := os.ReadFile(reportFile); err == nil {
		report = &fakeClaudeReport{}
		if err := json.Unmarshal(raw, report); err != nil {
			t.Fatal(err)
		}
	}
	return report, ro, logBuf.String()
}

func TestHarnessClaudeIsolationAndTurn(t *testing.T) {
	rep, ro, log := playClaude(t, "play", "", "")
	if rep == nil {
		t.Fatalf("the fake never ran\n%s", log)
	}

	// argv
	for _, want := range [][]string{
		{"-p"},
		{"--tools", ""},
		{"--strict-mcp-config"},
		{"--mcp-config", filepath.Join(rep.Env["AGE_WORKDIR"], "mcp_config.json")},
		{"--allowedTools", "mcp__age__*"},
		{"--disallowedTools", "mcp__age__wait_for_turn"},
		{"--setting-sources", ""},
		{"--settings", `{"autoMemoryEnabled":false,"switchModelsOnFlag":false}`},
		{"--no-session-persistence"},
		{"--output-format", "stream-json"},
		{"--verbose"},
		{"--include-partial-messages"},
		{"--disable-slash-commands"},
		{"--model", "claude-test"},
		{"--effort", "low"},
	} {
		if i := slices.Index(rep.Args, want[0]); i < 0 || i+len(want) > len(rep.Args) || !slices.Equal(rep.Args[i:i+len(want)], want) {
			t.Errorf("argv lacks %q: %q", want, rep.Args)
		}
	}

	// Environment: signed in, and nothing of anybody else's.
	if got := rep.Env["CLAUDE_CONFIG_DIR"]; got != "/seat/claude-config" {
		t.Errorf("CLAUDE_CONFIG_DIR = %q", got)
	}
	for k, v := range rep.Env {
		switch k {
		case "ANTHROPIC_API_KEY", "PEER_BEARER_TOKEN", "AGE_DM_TOKEN", "SAVE_SQLITE_PATH":
			t.Errorf("env leaks %s", k)
		}
		if strings.Contains(v, ".sqlite") {
			t.Errorf("env %s leaks the save path", k)
		}
	}

	// The seat's own server, with time enough for the slowest action.
	var mcp struct {
		Servers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(rep.MCP), &mcp); err != nil {
		t.Fatal(err)
	}
	if age := mcp.Servers["age"]; len(mcp.Servers) != 1 || age["type"] != "http" || age["url"] != rep.Env["AGE_MCP_URL"] || age["timeout"] != 100_000.0 {
		t.Errorf("mcp config = %s", rep.MCP)
	}

	rules, err := os.ReadFile(filepath.Join(monbattleDir, "rules.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{strings.TrimSpace(string(rules)), "for the audience of the match", "### Current State Snapshot", `{"notebook_update": "<your notes>"}`} {
		if !strings.Contains(rep.Prompt, want) {
			t.Errorf("prompt lacks %.60q", want)
		}
	}
	if strings.Contains(rep.Prompt, "notebook_update field") {
		t.Error("prompt names a tool field that the MCP tools do not have")
	}

	tel, err := ro.RunnerTelemetry(0, 10)
	if err != nil || len(tel) != 1 {
		t.Fatalf("telemetry %+v, err=%v", tel, err)
	}
	row := tel[0]
	if row.RunnerKind != "harness:claude" || row.RequestedModel != "harness:claude/claude-test" || row.RespondingModel != "claude-test-5" || row.ErrorKind != "" {
		t.Errorf("telemetry %+v", row)
	}
	if row.PromptTokens != 4017 || row.CachedTokens != 4000 || row.CacheWriteTokens != 2000 || row.CompletionTokens != 101 {
		t.Errorf("tokens %+v", row)
	}
	// 17 new, 4000 cached at 0.10, 2000 written at the harness's own 2.00, 101 out at 5.00.
	if row.EstimatedCostMicroUSD == nil || *row.EstimatedCostMicroUSD != 17+400+4000+505 {
		t.Errorf("cost %v", row.EstimatedCostMicroUSD)
	}
	if !strings.Contains(log, "claude-small-5") || strings.Contains(log, "claude-test-5[1m]") {
		t.Errorf("log should name the second model only:\n%s", log)
	}
	if nb, ok, err := ro.LatestSeatNotebook("p1"); err != nil || !ok || nb.Content != "they lead with {water}" {
		t.Errorf("notebook %+v, %v, %v", nb, ok, err)
	}
	inputs, err := ro.InputsAfter(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range inputs {
		if in.ActorID == "p1" && in.Kind == store.KindAction && in.ModelID != "harness:claude/claude-test" {
			t.Errorf("p1's input is recorded under %q", in.ModelID)
		}
	}
}

func TestHarnessClaudeWithHostTools(t *testing.T) {
	rep, _, log := playClaude(t, "play", ", allow_host_tools: true", "")
	if rep == nil {
		t.Fatal(log)
	}
	if slices.Contains(rep.Args, "--tools") {
		t.Errorf("host tools are allowed, but argv has --tools: %q", rep.Args)
	}
	// What keeps another model or another server out of the seat stays.
	for _, want := range []string{"--strict-mcp-config", "--setting-sources", "--settings"} {
		if !slices.Contains(rep.Args, want) {
			t.Errorf("argv lacks %s: %q", want, rep.Args)
		}
	}
}

func TestHarnessClaudeFailures(t *testing.T) {
	for _, tc := range []struct {
		mode, seat, errorKind string
		launches              int
		usage                 [4]int64 // prompt, cached, written, completion
		log                   string
	}{
		{"refuse", "", "refusal", 1, [4]int64{4002, 4000, 900, 0}, "reasoning_extraction"},
		{"refuse_other_result", "", "refusal", 1, [4]int64{4002, 4000, 900, 0}, "reasoning_extraction"},
		{"no_model", "", "model_not_found", 1, [4]int64{}, "selected model"},
		{"gave_up", "", "harness_exit", 2, [4]int64{}, "reason given"},
		{"signed_out", "", "authentication_failed", 1, [4]int64{}, "Please run /login"},
		{"overloaded", "", "http_529", 2, [4]int64{}, "Overloaded"},
		{"refuse_no_partials", "", "refusal", 1, [4]int64{4002, 4000, 900, 0}, "reasoning_extraction"},
		{"hang_no_partials", ", turn_timeout: 2s", "timeout", 1, [4]int64{52, 50, 100, 3}, "turn_timeout"},
		{"hang", ", turn_timeout: 2s", "timeout", 1, [4]int64{104, 100, 110, 31}, "turn_timeout"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			_, ro, log := playClaude(t, tc.mode, "", tc.seat)
			tel, err := ro.RunnerTelemetry(0, 10)
			if err != nil || len(tel) != tc.launches {
				t.Fatalf("%d launches, want %d (err=%v)\n%s", len(tel), tc.launches, err, log)
			}
			row := tel[0]
			if row.ErrorKind != tc.errorKind || strings.Contains(row.RespondingModel, "synthetic") {
				t.Errorf("telemetry %+v", row)
			}
			if got := [4]int64{row.PromptTokens, row.CachedTokens, row.CacheWriteTokens, row.CompletionTokens}; got != tc.usage {
				t.Errorf("usage %v, want %v", got, tc.usage)
			}
			if !strings.Contains(log, tc.log) {
				t.Errorf("log lacks %q:\n%s", tc.log, log)
			}
		})
	}
}
