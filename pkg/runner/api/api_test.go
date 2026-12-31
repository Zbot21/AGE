package api_test

import (
	"bytes"
	"context"
	"database/sql"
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

	_ "modernc.org/sqlite"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runner"
	_ "github.com/Zbot21/AGE/pkg/runner/api"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

const (
	monbattleDir    = "../../../cartridges/monbattle"
	scarredWorldDir = "../../../cartridges/scarred_world"
)

// extractAffordancesFromPrompt parses the affordances JSON embedded in the user turn prompt.
func extractAffordancesFromPrompt(prompt string) []abi.Affordance {
	const header = "### Current Affordances (Legal Choices Now)\n"
	idx := strings.Index(prompt, header)
	if idx < 0 {
		return nil
	}
	rest := prompt[idx+len(header):]
	line, _, _ := strings.Cut(rest, "\n")
	var out []abi.Affordance
	_ = json.Unmarshal([]byte(line), &out)
	return out
}

func chooseActionFromAffordances(affs []abi.Affordance) (verb string, args map[string]any) {
	for _, a := range affs {
		switch a.Verb {
		case "use_move":
			if ms := a.DynamicEnums["move"]; len(ms) > 0 {
				return "use_move", map[string]any{"move": ms[0]}
			}
		case "switch_monster":
			if ms := a.DynamicEnums["monster"]; len(ms) > 0 {
				return "switch_monster", map[string]any{"monster": ms[0]}
			}
		case "mine":
			return "mine", map[string]any{"amount": 10}
		case "excavate":
			return "excavate", map[string]any{}
		}
	}
	return "", nil
}

func verifySave(t *testing.T, dbPath string) {
	t.Helper()
	b, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := engine.Verify(b, starlark.Load, engine.VerifyOptions{StarlarkVersion: starlark.Version}); err != nil {
		t.Fatalf("age replay --verify failed: %v", err)
	}
}

func TestOpenAICompatNativeAndJSONFallback(t *testing.T) {
	for _, mode := range []string{"native", "json_fallback"} {
		t.Run(mode, func(t *testing.T) {
			var sawAudienceWording atomic.Bool
			var sawForbiddenWording atomic.Bool
			var sawForcedToolChoice atomic.Bool
			var sawParamsPassthrough atomic.Bool
			var proseRetried atomic.Bool

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" {
					http.NotFound(w, r)
					return
				}
				raw, _ := io.ReadAll(r.Body)
				var req map[string]any
				_ = json.Unmarshal(raw, &req)

				if _, forced := req["tool_choice"]; forced {
					sawForcedToolChoice.Store(true)
				}
				if req["effort"] == "low" {
					sawParamsPassthrough.Store(true)
				}

				msgs, _ := req["messages"].([]any)
				var sysText, userText string
				if len(msgs) >= 2 {
					sysText, _ = msgs[0].(map[string]any)["content"].(string)
					userText, _ = msgs[1].(map[string]any)["content"].(string)
				}
				combined := strings.ToLower(sysText + "\n" + userText)
				if strings.Contains(combined, "for the audience of the match") {
					sawAudienceWording.Store(true)
				}
				if strings.Contains(combined, "private confessional") || strings.Contains(combined, "private inner thoughts") {
					sawForbiddenWording.Store(true)
				}

				// On first native call only, return prose without tool call to verify retry works!
				if mode == "native" && proseRetried.CompareAndSwap(false, true) {
					json.NewEncoder(w).Encode(map[string]any{
						"model": "mock-openai-v1",
						"choices": []map[string]any{{
							"finish_reason": "stop",
							"message":       map[string]any{"role": "assistant", "content": "Thinking out loud without calling a tool."},
						}},
						"usage": map[string]any{"prompt_tokens": 80, "completion_tokens": 12},
					})
					return
				}

				verb, args := chooseActionFromAffordances(extractAffordancesFromPrompt(userText))
				args["rationale"] = "Choosing the strongest opening move for the audience."
				args["notebook_update"] = "remembered move " + verb

				w.Header().Set("Content-Type", "application/json")
				if mode == "json_fallback" {
					respObj := map[string]any{
						"tool":            verb,
						"args":            args,
						"rationale":       args["rationale"],
						"notebook_update": args["notebook_update"],
					}
					encoded, _ := json.Marshal(respObj)
					json.NewEncoder(w).Encode(map[string]any{
						"model": "mock-local-qwen",
						"choices": []map[string]any{{
							"finish_reason": "stop",
							"message":       map[string]any{"role": "assistant", "content": "```json\n" + string(encoded) + "\n```"},
						}},
						"usage": map[string]any{
							"prompt_tokens":     120,
							"completion_tokens": 30,
							"prompt_tokens_details": map[string]any{
								"cached_tokens": 40,
							},
						},
					})
					return
				}

				argBytes, _ := json.Marshal(args)
				json.NewEncoder(w).Encode(map[string]any{
					"model": "mock-openai-v1",
					"choices": []map[string]any{{
						"finish_reason": "tool_calls",
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{{
								"id":   "call_1",
								"type": "function",
								"function": map[string]any{
									"name":      verb,
									"arguments": string(argBytes),
								},
							}},
						},
					}},
					"usage": map[string]any{
						"prompt_tokens":     150,
						"completion_tokens": 25,
						"prompt_tokens_details": map[string]any{
							"cached_tokens": 50,
						},
					},
				})
			}))
			defer srv.Close()

			dbPath := filepath.Join(t.TempDir(), "openai_"+mode+".sqlite")
			cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
require_rationale: true
record_views: true
backends:
  local:
    kind: openai-compat
    base_url: %s/v1
    tool_mode: %s
    model_id_prefix: ollama
    max_concurrent: 2
seats:
  p1:
    role: player
    backend: local
    model: qwen3:32b
    params: { effort: low }
  p2:
    role: player
    backend: bot:greedy
`, monbattleDir, dbPath, srv.URL, mode)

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
			}, engine.Options{FlushEvery: 1, RecordViews: true})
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
			if err != nil || !res.Ended {
				t.Fatalf("mode %s failed: res=%+v err=%v", mode, res, err)
			}
			verifySave(t, dbPath)

			if !sawAudienceWording.Load() {
				t.Errorf("missing audience-facing rationale wording in prompt")
			}
			if sawForbiddenWording.Load() {
				t.Errorf("forbidden private confessional wording appeared in prompt")
			}
			if sawForcedToolChoice.Load() {
				t.Errorf("openai-compat must never force tool_choice")
			}
			if !sawParamsPassthrough.Load() {
				t.Errorf("params passthrough (effort: low) missing from request body")
			}

			// Verify unpriced model recorded NULL cost and notebook was persisted.
			rawDB, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer rawDB.Close()
			var nonNullCost, nullCost, nbCount int
			_ = rawDB.QueryRow(`SELECT COUNT(*) FROM runner_telemetry WHERE estimated_cost_microusd IS NOT NULL`).Scan(&nonNullCost)
			_ = rawDB.QueryRow(`SELECT COUNT(*) FROM runner_telemetry WHERE estimated_cost_microusd IS NULL`).Scan(&nullCost)
			_ = rawDB.QueryRow(`SELECT COUNT(*) FROM seat_notebooks WHERE actor_id = 'p1'`).Scan(&nbCount)
			if nonNullCost != 0 || nullCost == 0 {
				t.Errorf("expected all unpriced telemetry rows to have SQL NULL cost (never 0), got null=%d nonNull=%d", nullCost, nonNullCost)
			}
			if nbCount == 0 {
				t.Errorf("expected seat_notebooks rows for p1, got 0")
			}
		})
	}
}

func TestGeminiNativeAgainstScarredWorld(t *testing.T) {
	t.Setenv("TEST_GEMINI_KEY", "fake-gemini-key")

	var sawAPIKey atomic.Bool
	var sawThinkingConfig atomic.Bool
	var sawAudienceWording atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ":generateContent") {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-goog-api-key") == "fake-gemini-key" {
			sawAPIKey.Store(true)
		}
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)

		if gc, ok := req["generationConfig"].(map[string]any); ok {
			if _, ok := gc["thinkingConfig"]; ok {
				sawThinkingConfig.Store(true)
			}
		}

		sysInst, _ := req["systemInstruction"].(map[string]any)
		sysParts, _ := sysInst["parts"].([]any)
		sysText := ""
		if len(sysParts) > 0 {
			sysText, _ = sysParts[0].(map[string]any)["text"].(string)
		}
		if strings.Contains(strings.ToLower(sysText), "for the audience of the match") {
			sawAudienceWording.Store(true)
		}

		contents, _ := req["contents"].([]any)
		userParts, _ := contents[0].(map[string]any)["parts"].([]any)
		userText, _ := userParts[0].(map[string]any)["text"].(string)

		verb, args := chooseActionFromAffordances(extractAffordancesFromPrompt(userText))
		args["rationale"] = "Strategic step explained clearly for the audience."
		args["notebook_update"] = "gemini notes for " + verb

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"modelVersion": "gemini-neon-001",
			"candidates": []map[string]any{{
				"finishReason": "STOP",
				"content": map[string]any{
					"role": "model",
					"parts": []map[string]any{{
						"functionCall": map[string]any{
							"name": verb,
							"args": args,
						},
					}},
				},
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":        200,
				"cachedContentTokenCount": 50,
				"candidatesTokenCount":    30,
				"thoughtsTokenCount":      10,
			},
		})
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "gemini_scarred.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 12
config:
  ore: 20
require_rationale: true
pricing:
  gemini-neon: { input: 1.25, cached_input: 0.31, cache_write: 0.00, output: 10.00 }
backends:
  gemini_api:
    kind: gemini
    base_url: %s
    api_key_env: TEST_GEMINI_KEY
    max_concurrent: 4
seats:
  asher:
    role: polity
    backend: gemini_api
    model: gemini-neon
    params:
      thinkingConfig: { thinkingBudget: 512 }
  brin:
    role: polity
    backend: bot:digger
new_actors:
  successor:
    backend: gemini_api
    model: gemini-neon
`, scarredWorldDir, dbPath, srv.URL)

	cfg, err := runner.ParseConfig([]byte(cfgYAML), ".")
	if err != nil {
		t.Fatal(err)
	}
	cart, err := starlark.LoadDir(cfg.Cartridge, cfg.Config)
	if err != nil {
		t.Fatal(err)
	}
	sf, err := store.CreateSQLite(dbPath, store.Meta{WorldSeed: 12}, store.SQLiteOptions{})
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
	orch, err := runner.NewOrchestrator(e, cfg, runner.RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := orch.Run(ctx)
	e.Close()
	sf.Close()
	if err != nil || !res.Ended {
		t.Fatalf("gemini scarred_world failed: res=%+v err=%v", res, err)
	}
	verifySave(t, dbPath)

	if !sawAPIKey.Load() {
		t.Error("expected x-goog-api-key header")
	}
	if !sawThinkingConfig.Load() {
		t.Error("expected thinkingConfig in generationConfig")
	}
	if !sawAudienceWording.Load() {
		t.Error("expected audience-facing rationale wording")
	}

	// Verify telemetry recorded cached tokens, thoughts tokens, responding_model, and priced cost.
	ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	tel, err := ro.RunnerTelemetry(0, 1000)
	if err != nil || len(tel) < 4 {
		t.Fatalf("expected >=4 gemini telemetry rows, got %d err=%v", len(tel), err)
	}
	// Expected cost per call: uncached(150)*1.25 + cached(50)*0.31 + completion(40)*10.0 = 187.5 + 15.5 + 400 = 603 microUSD.
	for _, row := range tel {
		if row.RespondingModel != "gemini-neon-001" {
			t.Errorf("responding_model=%q, want gemini-neon-001", row.RespondingModel)
		}
		if row.CachedTokens != 50 || row.CompletionTokens != 40 {
			t.Errorf("unexpected token counts: cached=%d completion=%d", row.CachedTokens, row.CompletionTokens)
		}
		if row.EstimatedCostMicroUSD == nil || *row.EstimatedCostMicroUSD != 603 {
			t.Errorf("estimated_cost_microusd=%v, want 603", row.EstimatedCostMicroUSD)
		}
	}
}

func TestSemaphoreQueueAndPeerWaitDoNotEatTurnTimeout(t *testing.T) {
	// max_concurrent: 1, turn_timeout: 280ms, each LLM call takes 180ms.
	// Both p1 and p2 act simultaneously on step 0:
	// - Second seat waits 180ms on semaphore + 180ms generating = 360ms (> 280ms turn_timeout!).
	// - First seat submits at 180ms and waits 180ms inside Host.Act for second seat = 360ms (> 280ms turn_timeout!).
	// BOTH must succeed with ZERO timeouts!
	var inflight atomic.Int32
	var maxSeen atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inflight.Add(1)
		for {
			old := maxSeen.Load()
			if cur <= old || maxSeen.CompareAndSwap(old, cur) {
				break
			}
		}
		defer inflight.Add(-1)

		time.Sleep(180 * time.Millisecond)

		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		msgs, _ := req["messages"].([]any)
		userText, _ := msgs[1].(map[string]any)["content"].(string)
		verb, args := chooseActionFromAffordances(extractAffordancesFromPrompt(userText))
		args["rationale"] = "Fair timeout test move."
		argBytes, _ := json.Marshal(args)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"model": "slow-local",
			"choices": []map[string]any{{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id":   "c1",
						"type": "function",
						"function": map[string]any{
							"name":      verb,
							"arguments": string(argBytes),
						},
					}},
				},
			}},
		})
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "fair_timeout.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
action_timeout: 5s
stop:
  max_steps: 2
backends:
  local:
    kind: openai-compat
    base_url: %s/v1
    max_concurrent: 1
seats:
  p1: { role: player, backend: local, model: slow-local, turn_timeout: 280ms }
  p2: { role: player, backend: local, model: slow-local, turn_timeout: 280ms }
`, monbattleDir, dbPath, srv.URL)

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
		t.Fatalf("expected clean pause at step 2, got res=%+v err=%v\nlog:\n%s", res, err, logBuf.String())
	}
	if maxSeen.Load() > 1 {
		t.Errorf("max_concurrent=1 violated: saw %d concurrent requests", maxSeen.Load())
	}

	// Assert zero timeout errors in telemetry and zero default_action fallbacks!
	ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	tel, _ := ro.RunnerTelemetry(0, 100)
	for _, row := range tel {
		if row.ErrorKind != "" {
			t.Errorf("unexpected telemetry error (semaphore/peer wait ate turn_timeout?): %+v", row)
		}
	}
	inputs, _ := ro.InputsAfter(0, 100)
	for _, in := range inputs {
		if in.ModelID == engine.ModelDefault {
			t.Errorf("seat timed out and fell back to default_action: %+v", in)
		}
	}
}

func TestAPIRefusalWithoutRetryLoop(t *testing.T) {
	var openaiCalls atomic.Int32
	var geminiCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/chat/completions" {
			openaiCalls.Add(1)
			json.NewEncoder(w).Encode(map[string]any{
				"model": "refusing-openai",
				"choices": []map[string]any{{
					"finish_reason": "stop",
					"message": map[string]any{
						"role":    "assistant",
						"refusal": "I cannot participate in battle simulations.",
					},
				}},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, ":generateContent") {
			geminiCalls.Add(1)
			json.NewEncoder(w).Encode(map[string]any{
				"modelVersion": "refusing-gemini",
				"candidates": []map[string]any{{
					"finishReason": "SAFETY",
					"content":      map[string]any{"role": "model", "parts": []map[string]any{}},
				}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "refusals.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_steps: 1
backends:
  oa:
    kind: openai-compat
    base_url: %s/v1
  gm:
    kind: gemini
    base_url: %s
seats:
  p1: { role: player, backend: oa, model: refusing-openai }
  p2: { role: player, backend: gm, model: refusing-gemini }
on_failure:
  retries: 5
  then: default_action
`, monbattleDir, dbPath, srv.URL, srv.URL)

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
		t.Fatalf("expected pause at step 1 after forced default_action, got res=%+v err=%v", res, err)
	}
	verifySave(t, dbPath)

	// With retries: 5, a bug retrying refusals would make 6 calls per seat.
	// Refusal must NEVER retry -> exactly 1 call each!
	if openaiCalls.Load() != 1 {
		t.Errorf("openai-compat retried refusal! calls=%d, want 1", openaiCalls.Load())
	}
	if geminiCalls.Load() != 1 {
		t.Errorf("gemini retried refusal! calls=%d, want 1", geminiCalls.Load())
	}

	ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	tel, err := ro.RunnerTelemetry(0, 10)
	if err != nil || len(tel) != 2 {
		t.Fatalf("expected 2 refusal telemetry rows, got %d err=%v", len(tel), err)
	}
	for _, row := range tel {
		if row.ErrorKind != "refusal" {
			t.Errorf("expected error_kind=refusal, got %q", row.ErrorKind)
		}
		if row.EstimatedCostMicroUSD != nil {
			t.Errorf("expected NULL cost for unpriced refusing model, got %v", *row.EstimatedCostMicroUSD)
		}
	}
}

func TestGeminiPreservesThoughtSignatureAcrossReadChannel(t *testing.T) {
	// Test Gemini 3 thoughtSignature round-trip: round 1 returns read_channel +
	// thoughtSignature; round 2 rejects with HTTP 400 if thoughtSignature is missing!
	t.Setenv("TEST_GEMINI_SIG_KEY", "fake-key")

	cartDir := t.TempDir()
	cartSrc := `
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
    name = "sigtest",
    version = "1.0.0",
    entity_kinds = ["state", "channel", "message", "phase"],
    init = init,
    check_gate = check_gate,
    project_view = project_view,
    **reg
)
`
	if err := os.WriteFile(filepath.Join(cartDir, "cartridge.star"), []byte(cartSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	var round atomic.Int32
	var verifiedSig atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := round.Add(1)
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			json.NewEncoder(w).Encode(map[string]any{
				"modelVersion": "gemini-3-test",
				"candidates": []map[string]any{{
					"finishReason": "STOP",
					"content": map[string]any{
						"role": "model",
						"parts": []map[string]any{{
							"thoughtSignature": "sig-gemini3-required-xyz",
							"functionCall": map[string]any{
								"name": "read_channel",
								"args": map[string]any{"channel_id": "ch_pub"},
							},
						}},
					},
				}},
				"usageMetadata": map[string]any{"promptTokenCount": 50, "candidatesTokenCount": 10},
			})
			return
		}
		// Round 2 MUST echo thoughtSignature back on the model's functionCall part!
		if !strings.Contains(string(raw), `"thoughtSignature":"sig-gemini3-required-xyz"`) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"code":400,"message":"missing thoughtSignature on model part"}}`))
			return
		}
		verifiedSig.Store(true)
		json.NewEncoder(w).Encode(map[string]any{
			"modelVersion": "gemini-3-test",
			"candidates": []map[string]any{{
				"finishReason": "STOP",
				"content": map[string]any{
					"role": "model",
					"parts": []map[string]any{{
						"functionCall": map[string]any{
							"name": "finish",
							"args": map[string]any{"rationale": "Read the channel and finished cleanly."},
						},
					}},
				},
			}},
			"usageMetadata": map[string]any{"promptTokenCount": 70, "candidatesTokenCount": 15},
		})
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "gemini_sig.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 1
backends:
  gm:
    kind: gemini
    base_url: %s
    api_key_env: TEST_GEMINI_SIG_KEY
seats:
  p1: { role: player, backend: gm, model: gemini-3-test }
`, cartDir, dbPath, srv.URL)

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
	e, err := engine.New(sf, cart, []abi.ActorRecord{{ActorID: "p1", Role: "player"}}, engine.Options{FlushEvery: 1})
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
	res, err := orch.Run(ctx)
	e.Close()
	sf.Close()
	if err != nil || !res.Ended {
		t.Fatalf("expected clean finish after read_channel + thoughtSignature, got res=%+v err=%v\nlog:\n%s", res, err, logBuf.String())
	}
	if !verifiedSig.Load() {
		t.Fatal("thoughtSignature was not echoed on round 2")
	}
	verifySave(t, dbPath)
}

func TestAPIRetryAfterHonoredAndCappedWhenExcessive(t *testing.T) {
	// 1. Excessive Retry-After (3600s) with turn_timeout: 1s must NOT stall the run!
	// It logs the exceeded cap and marks the seat failed immediately.
	t.Run("excessive_retry_after_fails_fast", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"message":"try again in 1 hour"}}`))
		}))
		defer srv.Close()

		dbPath := filepath.Join(t.TempDir(), "retry_cap.sqlite")
		cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_steps: 1
backends:
  busy:
    kind: openai-compat
    base_url: %s/v1
seats:
  p1: { role: player, backend: busy, model: busy-model, turn_timeout: 1s }
  p2: { role: player, backend: bot:greedy }
on_failure:
  retries: 3
  then: default_action
`, monbattleDir, dbPath, srv.URL)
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
		t0 := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := orch.Run(ctx)
		elapsed := time.Since(t0)
		e.Close()
		sf.Close()
		if err != nil || !res.Paused || res.Step != 1 {
			t.Fatalf("expected immediate failure-barrier advance at step 1, got res=%+v err=%v", res, err)
		}
		if elapsed > 1500*time.Millisecond {
			t.Errorf("excessive Retry-After stalled the run for %v!", elapsed)
		}
		if calls.Load() != 1 {
			t.Errorf("expected 1 call before failing on excessive Retry-After, got %d", calls.Load())
		}
		if !strings.Contains(logBuf.String(), "Retry-After") || !strings.Contains(logBuf.String(), "exceeding cap") {
			t.Errorf("expected log explaining capped Retry-After, got:\n%s", logBuf.String())
		}
	})

	// 2. HTTP 429 with Retry-After: 1 must actually wait >= ~900ms before retrying (never hammer in 10ms!).
	var calls atomic.Int32
	var firstCallTime, secondCallTime atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			firstCallTime.Store(time.Now().UnixMilli())
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"message":"rate limited"}}`))
			return
		}
		if n == 2 {
			secondCallTime.Store(time.Now().UnixMilli())
		}
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		msgs, _ := req["messages"].([]any)
		userText, _ := msgs[1].(map[string]any)["content"].(string)
		verb, args := chooseActionFromAffordances(extractAffordancesFromPrompt(userText))
		args["rationale"] = "Recovered cleanly after Retry-After."
		argBytes, _ := json.Marshal(args)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"model": "busy-model",
			"choices": []map[string]any{{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id":   "c1",
						"type": "function",
						"function": map[string]any{
							"name":      verb,
							"arguments": string(argBytes),
						},
					}},
				},
			}},
			"usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10},
		})
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "retry_after.sqlite")
	cfgYAML := fmt.Sprintf(`
version: 1
cartridge: %s
save: %s
seed: 42
stop:
  max_steps: 1
backends:
  busy:
    kind: openai-compat
    base_url: %s/v1
seats:
  p1: { role: player, backend: busy, model: busy-model }
  p2: { role: player, backend: bot:greedy }
on_failure:
  retries: 2
`, monbattleDir, dbPath, srv.URL)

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
		t.Fatalf("expected clean step 1 after Retry-After recovery, got res=%+v err=%v", res, err)
	}
	gapMs := secondCallTime.Load() - firstCallTime.Load()
	if gapMs < 850 {
		t.Errorf("Retry-After: 1 was not honored! gap between attempt 1 and 2 was only %dms", gapMs)
	}
	// Verify p1 did NOT fall back to default_action!
	ro, err := store.OpenSQLite(dbPath, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	inputs, _ := ro.InputsAfter(0, 100)
	ro.Close()
	for _, in := range inputs {
		if in.ActorID == "p1" && in.ModelID == engine.ModelDefault {
			t.Errorf("p1 fell back to default_action instead of succeeding after Retry-After")
		}
	}
}
