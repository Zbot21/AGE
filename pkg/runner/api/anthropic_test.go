package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runner"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

type claudeRequest struct {
	header http.Header
	raw    string
	body   map[string]any
}

// prompt is the text of the turn's first user message.
func (r claudeRequest) prompt() string {
	msgs, _ := r.body["messages"].([]any)
	first, _ := msgs[0].(map[string]any)
	text, _ := first["content"].(string)
	return text
}

// messagesAPI serves POST /v1/messages; reply gets each request with its number, from 1.
func messagesAPI(t *testing.T, reply func(n int, req claudeRequest) (int, any)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		req := claudeRequest{header: r.Header, raw: string(raw)}
		if err := json.Unmarshal(raw, &req.body); err != nil {
			t.Errorf("request is not JSON: %v", err)
		}
		status, body := reply(int(calls.Add(1)), req)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func claudeMessage(stop string, usage map[string]any, content ...map[string]any) map[string]any {
	if content == nil {
		content = []map[string]any{}
	}
	return map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-test-5",
		"stop_reason": stop, "content": content, "usage": usage,
	}
}

func claudeMove(req claudeRequest, usage map[string]any) map[string]any {
	verb, args := chooseActionFromAffordances(extractAffordancesFromPrompt(req.prompt()))
	args["rationale"] = "The strongest opening move for the audience."
	args["notebook_update"] = "played " + verb
	return claudeMessage("tool_use", usage,
		map[string]any{"type": "text", "text": "Here goes."},
		map[string]any{"type": "tool_use", "id": "toolu_1", "name": verb, "input": args})
}

// playWorld runs a world to its end or stop limit and reopens the verified save.
func playWorld(t *testing.T, cfgYAML string) (runner.RunResult, *store.SQLite, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "claude.sqlite")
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
	var actors []abi.ActorRecord
	for _, id := range []string{"p1", "p2"} {
		if s, ok := cfg.Seats[id]; ok {
			actors = append(actors, abi.ActorRecord{ActorID: id, Role: s.Role})
		}
	}
	e, err := engine.New(sf, cart, actors, engine.Options{FlushEvery: 1})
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
	if err != nil {
		t.Fatalf("run failed: %v\n%s", err, logBuf.String())
	}
	verifySave(t, dbPath)
	ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ro.Close() })
	return res, ro, logBuf.String()
}

func anthropicMonbattle(url, extra, params string) string {
	return fmt.Sprintf(`
version: 1
cartridge: %s
seed: 42
require_rationale: true
%s
pricing:
  claude-test: { input: 2.00, cached_input: 0.10, cache_write: 2.50, output: 10.00 }
backends:
  claude: { kind: anthropic, base_url: %s, api_key_env: TEST_ANTHROPIC_KEY }
seats:
  p1: { role: player, backend: claude, model: claude-test, params: %s }
  p2: { role: player, backend: bot:greedy }
on_failure: { retries: 3 }
`, monbattleDir, extra, url, params)
}

func TestAnthropicAgainstMonbattle(t *testing.T) {
	t.Setenv("TEST_ANTHROPIC_KEY", "fake-claude-key")

	srv, calls := messagesAPI(t, func(n int, req claudeRequest) (int, any) {
		if got := req.header.Get("x-api-key"); got != "fake-claude-key" {
			t.Errorf("x-api-key = %q", got)
		}
		if got := req.header.Get("anthropic-version"); got != "2026-10-21" {
			t.Errorf("anthropic-version = %q", got)
		}
		if got := req.header.Get("anthropic-beta"); got != "beta-one,beta-two" {
			t.Errorf("anthropic-beta = %q", got)
		}
		for _, absent := range []string{"tool_choice", "thinking_budget", "effort", "betas", "fallbacks", "stream"} {
			if _, ok := req.body[absent]; ok {
				t.Errorf("request has %q, want none", absent)
			}
		}
		if oc, _ := req.body["output_config"].(map[string]any); oc["effort"] != "low" {
			t.Errorf("output_config = %v, want effort low", req.body["output_config"])
		}
		if req.body["future_param"] != "kept" || req.body["model"] != "claude-test" || req.body["max_tokens"] != 16000.0 {
			t.Errorf("params: future_param=%v model=%v max_tokens=%v", req.body["future_param"], req.body["model"], req.body["max_tokens"])
		}

		// The rules come first and end in a breakpoint; the seat's own text has none.
		system, _ := req.body["system"].([]any)
		if len(system) != 2 {
			t.Fatalf("system has %d blocks, want 2", len(system))
		}
		rules, seat := system[0].(map[string]any), system[1].(map[string]any)
		if !strings.HasPrefix(rules["text"].(string), "## Game Rules") || rules["cache_control"] == nil || strings.Contains(rules["text"].(string), "You are actor") {
			t.Errorf("rules block = %.200v", rules)
		}
		if !strings.Contains(seat["text"].(string), `You are actor "p1"`) || !strings.Contains(seat["text"].(string), "for the audience of the match") || seat["cache_control"] != nil {
			t.Errorf("seat block = %v", seat)
		}
		tools, _ := req.body["tools"].([]any)
		for i, tool := range tools {
			if marked := tool.(map[string]any)["cache_control"] != nil; marked != (i == len(tools)-1) {
				t.Errorf("tool %d of %d: cache breakpoint = %v", i, len(tools), marked)
			}
		}

		switch n {
		case 1: // prose only: retried, not forced
			return 200, claudeMessage("end_turn", map[string]any{"input_tokens": 100, "output_tokens": 10},
				map[string]any{"type": "text", "text": "I would use a strong move."})
		case 2: // the first cache write
			return 200, claudeMove(req, map[string]any{"input_tokens": 100, "cache_creation_input_tokens": 2000, "cache_read_input_tokens": 0, "output_tokens": 50})
		default:
			return 200, claudeMove(req, map[string]any{"input_tokens": 100, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 2000, "output_tokens": 50})
		}
	})

	res, ro, log := playWorld(t, anthropicMonbattle(srv.URL, "", `{ effort: low, betas: [beta-one, beta-two], future_param: kept, tool_choice: { type: any }, model: other }`))
	if !res.Ended {
		t.Fatalf("game did not end: %+v\n%s", res, log)
	}
	tel, err := ro.RunnerTelemetry(0, 1000)
	if err != nil || len(tel) != int(calls.Load()) || len(tel) < 3 {
		t.Fatalf("%d telemetry rows for %d calls, err=%v", len(tel), calls.Load(), err)
	}
	for i, want := range []struct{ prompt, cached, written, completion, cost int64 }{
		{100, 0, 0, 10, 200 + 100},
		{100, 0, 2000, 50, 200 + 5000 + 500},
		{2100, 2000, 0, 50, 200 + 200 + 500},
	} {
		row := tel[i]
		if row.PromptTokens != want.prompt || row.CachedTokens != want.cached || row.CacheWriteTokens != want.written || row.CompletionTokens != want.completion {
			t.Errorf("call %d: tokens %+v, want %+v", i+1, row, want)
		}
		if row.EstimatedCostMicroUSD == nil || *row.EstimatedCostMicroUSD != want.cost {
			t.Errorf("call %d: cost %v, want %d", i+1, row.EstimatedCostMicroUSD, want.cost)
		}
		if row.RespondingModel != "claude-test-5" || row.RunnerKind != "anthropic" {
			t.Errorf("call %d: %+v", i+1, row)
		}
	}
	if tel[0].Attempt != 0 || tel[1].Attempt != 1 {
		t.Errorf("attempts %d, %d; want the prose answer retried once", tel[0].Attempt, tel[1].Attempt)
	}
	if nb, ok, err := ro.LatestSeatNotebook("p1"); err != nil || !ok || !strings.HasPrefix(nb.Content, "played ") {
		t.Errorf("notebook = %+v, %v, %v", nb, ok, err)
	}
}

func TestAnthropicFailures(t *testing.T) {
	t.Setenv("TEST_ANTHROPIC_KEY", "fake-claude-key")
	apiError := func(kind string) map[string]any {
		return map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": "says " + kind}}
	}
	usage := map[string]any{"input_tokens": 100, "output_tokens": 0}

	for _, tc := range []struct {
		name      string
		first     func(req claudeRequest) (int, any) // later calls make a legal move
		calls     int32
		errorKind string
		played    bool // by the model, not by default
	}{
		{"refusal", func(req claudeRequest) (int, any) {
			// Even with a move in the content: refused is refused.
			m := claudeMove(req, usage)
			m["stop_reason"], m["stop_details"] = "refusal", map[string]any{"type": "refusal", "category": "cyber"}
			return 200, m
		}, 1, "refusal", false},
		{"bad key", func(claudeRequest) (int, any) { return 401, apiError("authentication_error") }, 1, "http_401", false},
		{"bad request", func(claudeRequest) (int, any) { return 400, apiError("invalid_request_error") }, 1, "http_400", false},
		{"overloaded", func(claudeRequest) (int, any) { return 529, apiError("overloaded_error") }, 2, "http_529", true},
		{"cut off", func(req claudeRequest) (int, any) {
			m := claudeMove(req, usage)
			m["stop_reason"] = "max_tokens"
			return 200, m
		}, 2, "max_tokens", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, calls := messagesAPI(t, func(n int, req claudeRequest) (int, any) {
				if n == 1 {
					return tc.first(req)
				}
				return 200, claudeMove(req, usage)
			})
			res, ro, log := playWorld(t, anthropicMonbattle(srv.URL, "stop: { max_steps: 1 }", "{}"))
			if !res.Paused || res.Step != 1 || calls.Load() != tc.calls {
				t.Fatalf("res=%+v, %d calls, want step 1 after %d\n%s", res, calls.Load(), tc.calls, log)
			}
			tel, err := ro.RunnerTelemetry(0, 10)
			if err != nil || len(tel) != int(tc.calls) || tel[0].ErrorKind != tc.errorKind {
				t.Fatalf("telemetry %+v, err=%v", tel, err)
			}
			inputs, err := ro.InputsAfter(0, 100)
			if err != nil {
				t.Fatal(err)
			}
			for _, in := range inputs {
				if in.ActorID == "p1" && in.Kind == store.KindAction && (in.ModelID != engine.ModelDefault) != tc.played {
					t.Errorf("p1's move came from %q, want by the model: %v", in.ModelID, tc.played)
				}
			}
			if strings.HasPrefix(tc.errorKind, "http_") && !strings.Contains(log, "says ") {
				t.Errorf("log does not give the provider's reason:\n%s", log)
			}
		})
	}
}

func TestAnthropicEchoesThinkingAcrossReadChannel(t *testing.T) {
	t.Setenv("TEST_ANTHROPIC_KEY", "fake-claude-key")
	cartDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cartDir, "cartridge.star"), []byte(`
load("@age/messages.star", "messages")

def init(ctx, world):
    return [
        mut.create("state", "state", {"done": False}),
        messages.channel("ch_pub", "Public", visibility_mode = "public", history_policy = "full_on_join"),
        messages.phase(name = "day", mode = "open_floor", active_actor_ids = ["p1"]),
    ]

def check_gate(world, pending, controls):
    if world.get_entity("state").get("done"):
        return gate.ended("done")
    if not pending:
        return gate.wait({"p1": ["finish"]})
    return gate.run("turn", 1, requests = pending)

def finish(ctx, world, args):
    return [mut.set_prop("state", "done", True)]

def project_view(ctx, world):
    return lens.view(entities = list(world.entities_by_kind("state")) + messages.project_channels(ctx.actor_id, ctx.role, world))

reg = {"verbs": [verb("finish", finish, roles = ["player"])]}
messages.register_verbs(reg, roles = ["player"])

cartridge(
    name = "echotest",
    version = "1.0.0",
    entity_kinds = ["state", "channel", "message", "phase"],
    init = init,
    check_gate = check_gate,
    project_view = project_view,
    **reg
)
`), 0o600); err != nil {
		t.Fatal(err)
	}

	usage := map[string]any{"input_tokens": 10, "output_tokens": 5}
	srv, calls := messagesAPI(t, func(n int, req claudeRequest) (int, any) {
		if system, _ := req.body["system"].([]any); len(system) != 1 {
			t.Errorf("a cartridge without rules got %d system blocks, want 1", len(system))
		}
		if n == 1 {
			return 200, claudeMessage("tool_use", usage,
				map[string]any{"type": "thinking", "thinking": "", "signature": "sig-xyz", "field_from_the_future": true},
				map[string]any{"type": "tool_use", "id": "toolu_a", "name": "read_channel", "input": map[string]any{"channel_id": "ch_pub"}},
				map[string]any{"type": "tool_use", "id": "toolu_b", "name": "read_channel", "input": map[string]any{"channel_id": "no_such"}})
		}
		msgs, _ := req.body["messages"].([]any)
		if len(msgs) != 3 {
			t.Fatalf("second request has %d messages, want 3", len(msgs))
		}
		if !strings.Contains(req.raw, `{"field_from_the_future":true,"signature":"sig-xyz","thinking":"","type":"thinking"}`) {
			t.Errorf("thinking block changed on its way back:\n%s", req.raw)
		}
		results, _ := msgs[2].(map[string]any)["content"].([]any)
		if len(results) != 2 {
			t.Fatalf("got %d tool results in one message, want 2", len(results))
		}
		for i, want := range []struct {
			id  string
			bad bool
		}{{"toolu_a", false}, {"toolu_b", true}} {
			if r := results[i].(map[string]any); r["tool_use_id"] != want.id || r["is_error"] != want.bad {
				t.Errorf("tool result %d = %v, want %+v", i, r, want)
			}
		}
		return 200, claudeMessage("tool_use", usage,
			map[string]any{"type": "tool_use", "id": "toolu_c", "name": "finish", "input": map[string]any{"rationale": "Done reading."}})
	})

	res, _, log := playWorld(t, fmt.Sprintf(`
version: 1
cartridge: %s
seed: 1
backends:
  claude: { kind: anthropic, base_url: %s/v1/, api_key_env: TEST_ANTHROPIC_KEY }
seats:
  p1: { role: player, backend: claude, model: claude-test }
`, cartDir, srv.URL))
	if !res.Ended || calls.Load() != 2 {
		t.Fatalf("res=%+v after %d calls\n%s", res, calls.Load(), log)
	}
}

func TestAnthropicNeedsKeyForItsOwnEndpoint(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	world := `
version: 1
cartridge: ` + monbattleDir + `
seed: 1
backends:
  claude: { kind: anthropic%s }
seats:
  p1: { role: player, backend: claude, model: claude-test }
  p2: { role: player, backend: bot:greedy }
`
	for extra, wantErr := range map[string]string{
		"":                                 "ANTHROPIC_API_KEY is not set",
		`, base_url: "http://127.0.0.1:1"`: "",
	} {
		cfg, err := runner.ParseConfig([]byte(fmt.Sprintf(world, extra)), ".")
		if err != nil {
			t.Fatal(err)
		}
		_, err = runner.Validate(context.Background(), cfg, runner.ValidateOptions{SkipProbe: true})
		if wantErr == "" && err != nil || wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)) {
			t.Errorf("backend %q: err = %v, want %q", extra, err, wantErr)
		}
	}
}

func TestAnthropicHeadersFromParams(t *testing.T) {
	t.Setenv("TEST_ANTHROPIC_KEY", "fake-claude-key")
	// YAML reads an unquoted date as a time.
	for _, params := range []string{`{ anthropic_version: 2023-06-01, betas: [] }`, `{ anthropic_version: "2023-06-01" }`} {
		srv, calls := messagesAPI(t, func(_ int, req claudeRequest) (int, any) {
			if got := req.header.Get("anthropic-version"); got != "2023-06-01" {
				t.Errorf("params %s: anthropic-version = %q", params, got)
			}
			if got, ok := req.header["Anthropic-Beta"]; ok {
				t.Errorf("params %s: anthropic-beta = %q, want no such header", params, got)
			}
			return 200, claudeMove(req, map[string]any{"input_tokens": 1, "output_tokens": 1})
		})
		playWorld(t, anthropicMonbattle(srv.URL, "stop: { max_steps: 1 }", params))
		if calls.Load() == 0 {
			t.Errorf("params %s: no call", params)
		}
	}
}
