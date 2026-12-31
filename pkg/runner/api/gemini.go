package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/pkg/runner"
)

const defaultGeminiBaseURL = "https://generativelanguage.googleapis.com"

// GeminiRunner speaks the native Gemini REST API (generateContent) using net/http only.
type GeminiRunner struct {
	name   string
	cfg    runner.BackendConfig
	client *http.Client
}

// NewGemini constructs a native Gemini REST API runner.
func NewGemini(name string, cfg runner.BackendConfig, _ runner.FactoryOptions) (runner.Runner, error) {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultGeminiBaseURL
	}
	if cfg.APIKeyEnv != "" && os.Getenv(cfg.APIKeyEnv) == "" {
		return nil, fmt.Errorf("backend %q (gemini): environment variable %s is not set", name, cfg.APIKeyEnv)
	}
	return &GeminiRunner{
		name:   name,
		cfg:    cfg,
		client: &http.Client{},
	}, nil
}

func (r *GeminiRunner) Kind() string       { return "gemini" }
func (r *GeminiRunner) MemoryMode() string { return "notebook" }
func (r *GeminiRunner) Close() error       { return nil }

func (r *GeminiRunner) CanonicalModelID(model string) string {
	return runner.CanonicalModelID(r.cfg.ModelIDPrefix, model)
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiFunctionCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiResponse struct {
	ModelVersion   string `json:"modelVersion"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback,omitempty"`
	Candidates []struct {
		FinishReason string        `json:"finishReason"`
		Content      geminiContent `json:"content"`
	} `json:"candidates"`
	UsageMetadata *struct {
		PromptTokenCount        int64 `json:"promptTokenCount"`
		CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
		CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	} `json:"usageMetadata,omitempty"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error,omitempty"`
}

// sanitizeGeminiSchema converts standard JSON Schema to Gemini's OpenAPI-subset Schema
// by removing unsupported keywords like additionalProperties and minLength.
func sanitizeGeminiSchema(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		switch k {
		case "additionalProperties", "minLength", "maxLength", "$schema":
			continue
		case "type":
			if s, ok := v.(string); ok {
				out["type"] = strings.ToUpper(s)
			}
		case "properties":
			if props, ok := v.(map[string]any); ok {
				cleaned := make(map[string]any, len(props))
				for pk, pv := range props {
					if pm, ok := pv.(map[string]any); ok {
						cleaned[pk] = sanitizeGeminiSchema(pm)
					}
				}
				out["properties"] = cleaned
			}
		case "items":
			if im, ok := v.(map[string]any); ok {
				out["items"] = sanitizeGeminiSchema(im)
			}
		default:
			out[k] = v
		}
	}
	return out
}

func compileGeminiTools(tools []*sdk.Tool) []map[string]any {
	decls := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		decl := map[string]any{
			"name":        t.Name,
			"description": t.Description,
		}
		rawSchema := map[string]any{}
		if raw, err := json.Marshal(t.InputSchema); err == nil {
			_ = json.Unmarshal(raw, &rawSchema)
		}
		if len(rawSchema) > 0 {
			decl["parameters"] = sanitizeGeminiSchema(rawSchema)
		}
		decls = append(decls, decl)
	}
	if len(decls) == 0 {
		return nil
	}
	return []map[string]any{{"functionDeclarations": decls}}
}

func isGeminiRefusalReason(reason string) bool {
	switch strings.ToUpper(reason) {
	case "SAFETY", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST", "REFUSAL", "IMAGE_SAFETY":
		return true
	default:
		return false
	}
}

func (r *GeminiRunner) RunTurn(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
	mcpTools, err := tc.MCP.ListTools(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return runner.TurnResult{Outcome: runner.OutcomeCanceled}, nil
		}
		return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorKind: "mcp_error", ErrorDetail: err.Error()}, err
	}

	actionTools := runner.PrepareActionTools(mcpTools, tc.RequireRationale, tc.NotebookMaxBytes)
	geminiTools := compileGeminiTools(actionTools)

	systemPrompt := runner.BuildSystemPrompt(tc, false, nil)
	contents := []geminiContent{
		{Role: "user", Parts: []geminiPart{{Text: runner.BuildTurnPrompt(tc)}}},
	}

	base := strings.TrimRight(r.cfg.BaseURL, "/")
	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", base, url.PathEscape(tc.Model))

	headers := map[string]string{}
	if r.cfg.APIKeyEnv != "" {
		if key := os.Getenv(r.cfg.APIKeyEnv); key != "" {
			headers["x-goog-api-key"] = key
		}
	}

	remaining := tc.TurnTimeout
	if remaining <= 0 {
		remaining = runner.DefaultTurnTimeout
	}

	var result runner.TurnResult

	for round := 0; round < maxInnerToolRounds; round++ {
		body := map[string]any{
			"systemInstruction": map[string]any{
				"parts": []map[string]any{{"text": systemPrompt}},
			},
			"contents": contents,
		}
		if len(geminiTools) > 0 {
			body["tools"] = geminiTools
		}

		// Generic params passthrough:
		// top-level Gemini fields pass through directly; other params (e.g. temperature,
		// thinkingConfig, topP, maxOutputTokens) populate generationConfig.
		if len(tc.Params) > 0 {
			genCfg := map[string]any{}
			for k, v := range tc.Params {
				switch k {
				case "generationConfig":
					if m, ok := v.(map[string]any); ok {
						for gk, gv := range m {
							genCfg[gk] = gv
						}
					}
				case "safetySettings", "toolConfig", "cachedContent":
					body[k] = v
				case "contents", "systemInstruction", "tools":
					// Do not overwrite core request fields.
				default:
					genCfg[k] = v
				}
			}
			if len(genCfg) > 0 {
				body["generationConfig"] = genCfg
			}
		}

		status, respBytes, retryAfter, latencyMs, timedOut, err := doJSONPost(ctx, r.client, endpoint, headers, body, &remaining, tc.AcquireSlot)
		if timedOut {
			result.Calls = append(result.Calls, runner.CallMetrics{LatencyMs: latencyMs, ErrorKind: "timeout"})
			result.Outcome = runner.OutcomeTimeout
			result.ErrorKind = "timeout"
			result.ErrorDetail = "turn_timeout exceeded waiting for Gemini response"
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

		dec := json.NewDecoder(strings.NewReader(string(respBytes)))
		dec.UseNumber()
		var parsed geminiResponse
		if err := dec.Decode(&parsed); err != nil {
			result.Calls = append(result.Calls, runner.CallMetrics{LatencyMs: latencyMs, ErrorKind: "decode_error"})
			result.Outcome = runner.OutcomeValidation
			result.ErrorKind = "decode_error"
			result.ErrorDetail = fmt.Sprintf("invalid Gemini response JSON: %v", err)
			return result, nil
		}

		respModel := parsed.ModelVersion
		if respModel == "" {
			respModel = tc.Model
		}
		metrics := runner.CallMetrics{
			RespondingModel: respModel,
			LatencyMs:       latencyMs,
		}
		if parsed.UsageMetadata != nil {
			metrics.UsageKnown = true
			metrics.PromptTokens = parsed.UsageMetadata.PromptTokenCount
			metrics.CachedTokens = parsed.UsageMetadata.CachedContentTokenCount
			metrics.CompletionTokens = parsed.UsageMetadata.CandidatesTokenCount + parsed.UsageMetadata.ThoughtsTokenCount
		}

		// Prompt-level safety block -> first-class refusal (no retries).
		if parsed.PromptFeedback != nil && parsed.PromptFeedback.BlockReason != "" {
			metrics.ErrorKind = "refusal"
			result.Calls = append(result.Calls, metrics)
			result.Outcome = runner.OutcomeRefusal
			result.ErrorKind = "refusal"
			result.ErrorDetail = "prompt blocked: " + parsed.PromptFeedback.BlockReason
			return result, nil
		}
		if len(parsed.Candidates) == 0 {
			metrics.ErrorKind = "empty_response"
			result.Calls = append(result.Calls, metrics)
			result.Outcome = runner.OutcomeValidation
			result.ErrorKind = "empty_response"
			result.ErrorDetail = "Gemini returned no candidates"
			return result, nil
		}

		cand := parsed.Candidates[0]
		if isGeminiRefusalReason(cand.FinishReason) {
			metrics.ErrorKind = "refusal"
			result.Calls = append(result.Calls, metrics)
			result.Outcome = runner.OutcomeRefusal
			result.ErrorKind = "refusal"
			result.ErrorDetail = "finishReason=" + cand.FinishReason
			return result, nil
		}

		result.Calls = append(result.Calls, metrics)

		// Extract functionCall parts.
		var calls []*geminiFunctionCall
		for i := range cand.Content.Parts {
			if cand.Content.Parts[i].FunctionCall != nil {
				calls = append(calls, cand.Content.Parts[i].FunctionCall)
			}
		}
		if len(calls) == 0 {
			result.Outcome = runner.OutcomeValidation
			result.ErrorKind = "validation"
			result.ErrorDetail = "Gemini responded with prose without invoking a functionCall"
			return result, nil
		}

		// Preserve model turn in case read_channel requires another round.
		modelTurn := cand.Content
		if modelTurn.Role == "" {
			modelTurn.Role = "model"
		}
		contents = append(contents, modelTurn)

		var responseParts []geminiPart
		for _, fc := range calls {
			execRes := executeToolCall(ctx, tc, fc.Name, fc.Args)
			if execRes.isReadOnly {
				respObj := map[string]any{"raw": execRes.toolReply.Raw}
				if parsedObj, err := decodeJSONObject(execRes.toolReply.Raw); err == nil {
					respObj = parsedObj
				}
				responseParts = append(responseParts, geminiPart{
					FunctionResponse: &geminiFunctionResponse{
						Name:     fc.Name,
						Response: respObj,
					},
				})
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

		if len(responseParts) > 0 {
			contents = append(contents, geminiContent{Role: "user", Parts: responseParts})
			continue
		}
		break
	}

	result.Outcome = runner.OutcomeValidation
	result.ErrorKind = "validation"
	result.ErrorDetail = "exceeded maximum read-only tool rounds without submitting an action"
	return result, nil
}
