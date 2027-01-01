package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/pkg/runner"
)

const (
	defaultAnthropicBaseURL   = "https://api.anthropic.com"
	defaultAnthropicVersion   = "2026-10-21"
	defaultAnthropicMaxTokens = 16000
)

// AnthropicRunner speaks the Anthropic Messages API (POST /v1/messages) using
// net/http only.
//
// It never asks for a server-side fallback model: a move made by another model
// would be recorded under this seat's model_id. A world that wants one can turn
// it on with params.
type AnthropicRunner struct {
	name   string
	cfg    runner.BackendConfig
	client *http.Client
}

// NewAnthropic constructs a native Messages API runner.
func NewAnthropic(name string, cfg runner.BackendConfig, _ runner.FactoryOptions) (runner.Runner, error) {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultAnthropicBaseURL
	}
	return &AnthropicRunner{name: name, cfg: cfg, client: &http.Client{}}, nil
}

func (r *AnthropicRunner) Kind() string       { return "anthropic" }
func (r *AnthropicRunner) MemoryMode() string { return "notebook" }
func (r *AnthropicRunner) Close() error       { return nil }

func (r *AnthropicRunner) CanonicalModelID(model string) string {
	return runner.CanonicalModelID(r.cfg.ModelIDPrefix, model)
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type anthropicBlock struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

type anthropicUsage struct {
	InputTokens              int64 `json:"input_tokens"` // neither read from nor written to the cache
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

type anthropicResponse struct {
	Model       string `json:"model"`
	StopReason  string `json:"stop_reason"`
	StopDetails *struct {
		Category string `json:"category"`
	} `json:"stop_details"`
	Content []json.RawMessage `json:"content"`
	Usage   *anthropicUsage   `json:"usage"`
}

var ephemeralCache = map[string]any{"type": "ephemeral"}

// compileAnthropicTools ends the list with a cache breakpoint. The list is the
// same every turn, for every seat of a role.
func compileAnthropicTools(tools []*sdk.Tool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		out = append(out, map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": t.InputSchema,
		})
	}
	if len(out) > 0 {
		out[len(out)-1]["cache_control"] = ephemeralCache
	}
	return out
}

// anthropicSystem puts the rules first, up to a cache breakpoint, so that seats
// on one model share them; what differs by seat comes after it.
func anthropicSystem(tc *runner.TurnContext) []map[string]any {
	rules, seat := runner.BuildSystemPromptParts(tc)
	var out []map[string]any
	if rules != "" {
		out = append(out, map[string]any{"type": "text", "text": rules, "cache_control": ephemeralCache})
	}
	return append(out, map[string]any{"type": "text", "text": seat})
}

// applyAnthropicParams copies a seat's params into the request. effort goes where
// the API wants it, betas and anthropic_version become headers, and everything
// else passes through as it is, except what the runner itself has to decide.
func applyAnthropicParams(params map[string]any, body map[string]any, headers map[string]string) {
	outputConfig := map[string]any{}
	for k, v := range params {
		switch k {
		case "model", "messages", "system", "tools", "tool_choice", "stream":
			// Never forced or overwritten.
		case "effort":
			outputConfig["effort"] = v
		case "output_config":
			if m, ok := v.(map[string]any); ok {
				for ck, cv := range m {
					if _, set := params["effort"]; set && ck == "effort" {
						continue
					}
					outputConfig[ck] = cv
				}
			}
		case "anthropic_version":
			if date, ok := v.(time.Time); ok { // what YAML makes of an unquoted date
				v = date.Format(time.DateOnly)
			}
			headers["anthropic-version"] = fmt.Sprint(v)
		case "betas":
			if list, ok := v.([]any); ok && len(list) == 0 {
				continue
			}
			if list, ok := v.([]any); ok {
				names := make([]string, len(list))
				for i, b := range list {
					names[i] = fmt.Sprint(b)
				}
				headers["anthropic-beta"] = strings.Join(names, ",")
			} else {
				headers["anthropic-beta"] = fmt.Sprint(v)
			}
		default:
			body[k] = v
		}
	}
	if len(outputConfig) > 0 {
		body["output_config"] = outputConfig
	}
}

// anthropicFailureOutcome tells failures that every retry would repeat from
// those that may pass.
func anthropicFailureOutcome(status int) runner.TurnOutcomeKind {
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden,
		http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return runner.OutcomeFailed
	}
	return runner.OutcomeTransport
}

func (r *AnthropicRunner) RunTurn(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
	mcpTools, err := tc.MCP.ListTools(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return runner.TurnResult{Outcome: runner.OutcomeCanceled}, nil
		}
		return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorKind: "mcp_error", ErrorDetail: err.Error()}, err
	}

	endpoint := strings.TrimSuffix(strings.TrimRight(r.cfg.BaseURL, "/"), "/v1") + "/v1/messages"
	headers := map[string]string{"anthropic-version": defaultAnthropicVersion}
	if r.cfg.APIKeyEnv != "" {
		if key := os.Getenv(r.cfg.APIKeyEnv); key != "" {
			headers["x-api-key"] = key
		}
	}
	messages := []anthropicMessage{{Role: "user", Content: runner.BuildTurnPrompt(tc)}}
	body := map[string]any{
		"model":      tc.Model,
		"max_tokens": defaultAnthropicMaxTokens,
		"system":     anthropicSystem(tc),
	}
	if tools := compileAnthropicTools(runner.PrepareActionTools(mcpTools, tc.RequireRationale, tc.NotebookMaxBytes)); len(tools) > 0 {
		body["tools"] = tools
	}
	applyAnthropicParams(tc.Params, body, headers)

	remaining := tc.TurnTimeout
	if remaining <= 0 {
		remaining = runner.DefaultTurnTimeout
	}

	var result runner.TurnResult
	finish := func(outcome runner.TurnOutcomeKind, kind, detail string) (runner.TurnResult, error) {
		result.Outcome, result.ErrorKind, result.ErrorDetail = outcome, kind, detail
		return result, nil
	}

	for round := 0; round < maxInnerToolRounds; round++ {
		body["messages"] = messages
		status, respBytes, retryAfter, latencyMs, timedOut, err := doJSONPost(ctx, r.client, endpoint, headers, body, &remaining, tc.AcquireSlot)
		metrics := runner.CallMetrics{LatencyMs: latencyMs}
		record := func(errKind string) {
			metrics.ErrorKind = errKind
			result.Calls = append(result.Calls, metrics)
		}
		if timedOut {
			record("timeout")
			return finish(runner.OutcomeTimeout, "timeout", "turn_timeout exceeded waiting for the Messages API")
		}
		if err != nil {
			if ctx.Err() != nil {
				result.Outcome = runner.OutcomeCanceled
				return result, nil
			}
			record("transport")
			return finish(runner.OutcomeTransport, "transport", err.Error())
		}
		if status < 200 || status >= 300 {
			kind := httpErrorKind(status)
			record(kind)
			result.RetryAfter = retryAfter
			return finish(anthropicFailureOutcome(status), kind, fmt.Sprintf("HTTP %d: %s", status, strings.TrimSpace(string(respBytes))))
		}

		var parsed anthropicResponse
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			record("decode_error")
			return finish(runner.OutcomeValidation, "decode_error", fmt.Sprintf("invalid Messages API response: %v", err))
		}
		metrics.RespondingModel = parsed.Model
		if metrics.RespondingModel == "" {
			metrics.RespondingModel = tc.Model
		}
		if u := parsed.Usage; u != nil {
			// PromptTokens includes the cached ones, as with other providers; what
			// went into the cache is priced on its own and stays separate.
			metrics.UsageKnown = true
			metrics.PromptTokens = u.InputTokens + u.CacheReadInputTokens
			metrics.CachedTokens = u.CacheReadInputTokens
			metrics.CacheWriteTokens = u.CacheCreationInputTokens
			metrics.CompletionTokens = u.OutputTokens
		}

		switch parsed.StopReason {
		case "refusal": // checked before the content, which may be empty or cut off
			record("refusal")
			detail := "stop_reason=refusal"
			if parsed.StopDetails != nil && parsed.StopDetails.Category != "" {
				detail += " category=" + parsed.StopDetails.Category
			}
			return finish(runner.OutcomeRefusal, "refusal", detail)
		case "max_tokens", "model_context_window_exceeded":
			// A tool call at the end may lack part of its input, so run none.
			record(parsed.StopReason)
			return finish(runner.OutcomeValidation, parsed.StopReason, "the response was cut off ("+parsed.StopReason+") before a complete move")
		}
		record("")

		var toolResults []map[string]any
		for _, raw := range parsed.Content {
			block, err := decodeAnthropicBlock(raw)
			if err != nil {
				return finish(runner.OutcomeValidation, "decode_error", fmt.Sprintf("invalid content block: %v", err))
			}
			if block.Type != "tool_use" {
				continue
			}
			execRes := executeToolCall(ctx, tc, block.Name, block.Input)
			if !execRes.isReadOnly {
				result.NotebookUpdate = execRes.notebookUpdate
				result.ActionStatus = execRes.actionStatus
				result.ResolvedStep = execRes.resolvedStep
				return finish(execRes.outcome, execRes.errorKind, execRes.errorDetail)
			}
			toolResults = append(toolResults, map[string]any{
				"type":        "tool_result",
				"tool_use_id": block.ID,
				"content":     execRes.toolReply.Raw,
				"is_error":    execRes.toolReply.IsError,
			})
		}
		if len(toolResults) == 0 {
			return finish(runner.OutcomeValidation, "validation", "the model answered in prose without calling a tool")
		}
		// The model's own turn goes back exactly as it came: thinking blocks are signed.
		messages = append(messages,
			anthropicMessage{Role: "assistant", Content: parsed.Content},
			anthropicMessage{Role: "user", Content: toolResults})
	}
	return finish(runner.OutcomeValidation, "validation", "exceeded maximum read-only tool rounds without submitting an action")
}

func decodeAnthropicBlock(raw json.RawMessage) (anthropicBlock, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var b anthropicBlock
	err := dec.Decode(&b)
	return b, err
}
