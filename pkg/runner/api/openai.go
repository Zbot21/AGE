package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/pkg/runner"
)

// OpenAICompatRunner speaks OpenAI Chat Completions (/v1/chat/completions)
// for Ollama, vLLM, llama.cpp, LM Studio, OpenAI, and OpenRouter.
// Supports both "native" tool calling and "json_fallback" modes.
type OpenAICompatRunner struct {
	name   string
	cfg    runner.BackendConfig
	client *http.Client
}

// NewOpenAICompat constructs an OpenAI-compatible API runner.
func NewOpenAICompat(name string, cfg runner.BackendConfig, _ runner.FactoryOptions) (runner.Runner, error) {
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("backend %q (openai-compat): base_url is required", name)
	}
	if cfg.ToolMode == "" {
		cfg.ToolMode = "native"
	}
	if cfg.ToolMode != "native" && cfg.ToolMode != "json_fallback" {
		return nil, fmt.Errorf("backend %q (openai-compat): unsupported tool_mode %q", name, cfg.ToolMode)
	}
	if cfg.APIKeyEnv != "" && os.Getenv(cfg.APIKeyEnv) == "" {
		return nil, fmt.Errorf("backend %q (openai-compat): environment variable %s is not set", name, cfg.APIKeyEnv)
	}
	return &OpenAICompatRunner{
		name:   name,
		cfg:    cfg,
		client: &http.Client{},
	}, nil
}

func (r *OpenAICompatRunner) Kind() string       { return "openai-compat" }
func (r *OpenAICompatRunner) MemoryMode() string { return "notebook" }
func (r *OpenAICompatRunner) Close() error       { return nil }

func (r *OpenAICompatRunner) CanonicalModelID(model string) string {
	return runner.CanonicalModelID(r.cfg.ModelIDPrefix, model)
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	Refusal    string           `json:"refusal,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string        `json:"finish_reason"`
		Message      openAIMessage `json:"message"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		PromptTokensDetails struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error,omitempty"`
}

func compileOpenAITools(tools []*sdk.Tool) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		params := map[string]any{}
		if raw, err := json.Marshal(t.InputSchema); err == nil {
			_ = json.Unmarshal(raw, &params)
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  params,
			},
		})
	}
	return out
}

func (r *OpenAICompatRunner) RunTurn(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
	mcpTools, err := tc.MCP.ListTools(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return runner.TurnResult{Outcome: runner.OutcomeCanceled}, nil
		}
		return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorKind: "mcp_error", ErrorDetail: err.Error()}, err
	}

	actionTools := runner.PrepareActionTools(mcpTools, tc.RequireRationale, tc.NotebookMaxBytes)
	jsonFallback := r.cfg.ToolMode == "json_fallback"

	messages := []openAIMessage{
		{Role: "system", Content: runner.BuildSystemPrompt(tc, jsonFallback, actionTools)},
		{Role: "user", Content: runner.BuildTurnPrompt(tc)},
	}

	endpoint := strings.TrimRight(r.cfg.BaseURL, "/") + "/chat/completions"
	headers := map[string]string{}
	if r.cfg.APIKeyEnv != "" {
		if key := os.Getenv(r.cfg.APIKeyEnv); key != "" {
			headers["Authorization"] = "Bearer " + key
		}
	}

	remaining := tc.TurnTimeout
	if remaining <= 0 {
		remaining = runner.DefaultTurnTimeout
	}

	var result runner.TurnResult
	compiledTools := compileOpenAITools(actionTools)

	for round := 0; round < maxInnerToolRounds; round++ {
		body := map[string]any{
			"model":    tc.Model,
			"messages": messages,
		}
		// Generic params passthrough (never overwrites core structural keys).
		for k, v := range tc.Params {
			if k == "model" || k == "messages" || k == "tools" {
				continue
			}
			body[k] = v
		}
		if !jsonFallback && len(compiledTools) > 0 {
			body["tools"] = compiledTools
			// Deliberately never force tool_choice so models that reject it work cleanly.
		}

		status, respBytes, retryAfter, latencyMs, timedOut, err := doJSONPost(ctx, r.client, endpoint, headers, body, &remaining, tc.AcquireSlot)
		if timedOut {
			result.Calls = append(result.Calls, runner.CallMetrics{LatencyMs: latencyMs, ErrorKind: "timeout"})
			result.Outcome = runner.OutcomeTimeout
			result.ErrorKind = "timeout"
			result.ErrorDetail = "turn_timeout exceeded waiting for model response"
			return result, nil
		}
		if err != nil {
			if ctx.Err() != nil {
				result.Outcome = runner.OutcomeCanceled
				return result, nil
			}
			result.Calls = append(result.Calls, runner.CallMetrics{LatencyMs: latencyMs, ErrorKind: "transport"})
			result.Outcome = runner.OutcomeTransport
			result.ErrorKind = "transport"
			result.ErrorDetail = err.Error()
			return result, err
		}
		if status < 200 || status >= 300 {
			ek := httpErrorKind(status)
			result.Calls = append(result.Calls, runner.CallMetrics{LatencyMs: latencyMs, ErrorKind: ek})
			result.Outcome = runner.OutcomeTransport
			result.ErrorKind = ek
			result.RetryAfter = retryAfter
			result.ErrorDetail = fmt.Sprintf("HTTP %d: %s", status, strings.TrimSpace(string(respBytes)))
			return result, nil
		}

		var parsed openAIResponse
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			result.Calls = append(result.Calls, runner.CallMetrics{LatencyMs: latencyMs, ErrorKind: "decode_error"})
			result.Outcome = runner.OutcomeValidation
			result.ErrorKind = "decode_error"
			result.ErrorDetail = fmt.Sprintf("invalid response JSON: %v", err)
			return result, nil
		}
		if parsed.Error != nil && len(parsed.Choices) == 0 {
			result.Calls = append(result.Calls, runner.CallMetrics{LatencyMs: latencyMs, ErrorKind: "api_error"})
			result.Outcome = runner.OutcomeTransport
			result.ErrorKind = "api_error"
			result.ErrorDetail = parsed.Error.Message
			return result, nil
		}

		metrics := runner.CallMetrics{
			RespondingModel: parsed.Model,
			LatencyMs:       latencyMs,
		}
		if parsed.Usage != nil {
			metrics.UsageKnown = true
			metrics.PromptTokens = parsed.Usage.PromptTokens
			metrics.CachedTokens = parsed.Usage.PromptTokensDetails.CachedTokens
			metrics.CompletionTokens = parsed.Usage.CompletionTokens
		}
		if len(parsed.Choices) == 0 {
			metrics.ErrorKind = "empty_response"
			result.Calls = append(result.Calls, metrics)
			result.Outcome = runner.OutcomeValidation
			result.ErrorKind = "empty_response"
			result.ErrorDetail = "model returned no choices"
			return result, nil
		}

		choice := parsed.Choices[0]
		// First-class refusal detection: record error_kind="refusal" and skip retries.
		if choice.Message.Refusal != "" || choice.FinishReason == "content_filter" || choice.FinishReason == "refusal" {
			metrics.ErrorKind = "refusal"
			result.Calls = append(result.Calls, metrics)
			result.Outcome = runner.OutcomeRefusal
			result.ErrorKind = "refusal"
			detail := choice.Message.Refusal
			if detail == "" {
				detail = "finish_reason=" + choice.FinishReason
			}
			result.ErrorDetail = detail
			return result, nil
		}

		result.Calls = append(result.Calls, metrics)

		if jsonFallback {
			toolName, args, perr := parseJSONFallback(choice.Message.Content)
			if perr != nil {
				result.Outcome = runner.OutcomeValidation
				result.ErrorKind = "validation"
				result.ErrorDetail = perr.Error()
				return result, nil
			}
			execRes := executeToolCall(ctx, tc, toolName, args)
			if execRes.isReadOnly {
				messages = append(messages,
					openAIMessage{Role: "assistant", Content: choice.Message.Content},
					openAIMessage{Role: "user", Content: fmt.Sprintf("Result of %s:\n%s\nNow submit your action as JSON.", toolName, execRes.toolReply.Raw)},
				)
				continue
			}
			result.Outcome = execRes.outcome
			result.ErrorKind = execRes.errorKind
			result.ErrorDetail = execRes.errorDetail
			result.NotebookUpdate = execRes.notebookUpdate
			result.ActionStatus = execRes.actionStatus
			result.ResolvedStep = execRes.resolvedStep
			return result, nil
		}

		// Native tool calling mode.
		if len(choice.Message.ToolCalls) == 0 {
			// Model output prose without calling a tool -> retryable validation failure.
			result.Outcome = runner.OutcomeValidation
			result.ErrorKind = "validation"
			result.ErrorDetail = "model responded with prose without invoking a tool"
			return result, nil
		}

		// Append assistant message with tool_calls in case read_channel requires another round.
		messages = append(messages, choice.Message)

		// Process tool calls: execute read_channel inline, stop on first action verb.
		continued := false
		for _, call := range choice.Message.ToolCalls {
			args, aerr := decodeJSONObject(call.Function.Arguments)
			if aerr != nil {
				result.Outcome = runner.OutcomeValidation
				result.ErrorKind = "validation"
				result.ErrorDetail = fmt.Sprintf("tool %q arguments are not valid JSON: %v", call.Function.Name, aerr)
				return result, nil
			}
			execRes := executeToolCall(ctx, tc, call.Function.Name, args)
			if execRes.isReadOnly {
				messages = append(messages, openAIMessage{
					Role:       "tool",
					ToolCallID: call.ID,
					Content:    execRes.toolReply.Raw,
				})
				continued = true
				continue
			}
			result.Outcome = execRes.outcome
			result.ErrorKind = execRes.errorKind
			result.ErrorDetail = execRes.errorDetail
			result.NotebookUpdate = execRes.notebookUpdate
			result.ActionStatus = execRes.actionStatus
			result.ResolvedStep = execRes.resolvedStep
			return result, nil
		}
		if !continued {
			break
		}
	}

	result.Outcome = runner.OutcomeValidation
	result.ErrorKind = "validation"
	result.ErrorDetail = "exceeded maximum read-only tool rounds without submitting an action"
	return result, nil
}
