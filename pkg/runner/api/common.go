// Package api implements pure-Go (net/http only, zero CGO) direct LLM API
// runners for AGE Phase 1.5: openai-compat (native + json_fallback), native gemini, and native anthropic.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/runner"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

const (
	maxInnerToolRounds = 8
	maxResponseBytes   = 8 << 20
)

func init() {
	runner.RegisterBackend("openai-compat", NewOpenAICompat)
	runner.RegisterBackend("gemini", NewGemini)
	runner.RegisterBackend("anthropic", NewAnthropic)
}

type actionExecResult struct {
	isReadOnly     bool
	toolReply      runner.MCPToolReply
	outcome        runner.TurnOutcomeKind
	errorKind      string
	errorDetail    string
	notebookUpdate *string
	actionStatus   string
	resolvedStep   uint64
}

// executeToolCall executes one chosen tool call against AGE's public MCP endpoint.
// Uses parentCtx (NOT the model turn_timeout context) so waiting for peer seats
// inside Host.Act (action_timeout) NEVER counts against turn_timeout.
func executeToolCall(parentCtx context.Context, tc *runner.TurnContext, toolName string, rawArgs map[string]any) actionExecResult {
	if toolName == "read_channel" {
		reply, err := tc.MCP.CallTool(parentCtx, "read_channel", normalizeJSONArgs(rawArgs))
		if err != nil {
			reply = runner.MCPToolReply{IsError: true, Error: err.Error(), Raw: err.Error()}
		}
		return actionExecResult{isReadOnly: true, toolReply: reply}
	}

	args := make(map[string]any, len(rawArgs)+2)
	var notebook *string
	for k, v := range rawArgs {
		if k == "notebook_update" {
			if s, ok := v.(string); ok {
				cp := s
				notebook = &cp
			}
			continue
		}
		args[k] = normalizeJSONValue(v)
	}

	// Always inject authoritative launch-unique request_id and basis_step.
	args["request_id"] = tc.RequestID
	args["basis_step"] = tc.BasisStep

	reply, err := tc.MCP.CallTool(parentCtx, toolName, args)
	if err != nil {
		if parentCtx.Err() != nil {
			return actionExecResult{outcome: runner.OutcomeCanceled, notebookUpdate: notebook}
		}
		if tc.CheckSeatStatus != nil {
			if st, serr := tc.CheckSeatStatus(); serr == nil && (st == host.SeatPending || st == host.SeatCommitted) {
				return actionExecResult{outcome: runner.OutcomeActed, actionStatus: string(st), notebookUpdate: notebook}
			}
		}
		return actionExecResult{
			outcome:        runner.OutcomeTransport,
			errorKind:      "mcp_error",
			errorDetail:    err.Error(),
			notebookUpdate: notebook,
		}
	}

	if reply.State.Status == abi.GateEnded || reply.Code == "run_ended" {
		return actionExecResult{outcome: runner.OutcomeEnded, notebookUpdate: notebook}
	}
	if reply.Status == store.StatusPending || reply.Status == store.StatusCommitted || reply.Status == store.StatusFizzled {
		return actionExecResult{
			outcome:        runner.OutcomeActed,
			actionStatus:   reply.Status,
			resolvedStep:   reply.Step,
			notebookUpdate: notebook,
		}
	}
	if reply.Code == "action_already_pending" {
		return actionExecResult{
			outcome:        runner.OutcomeActed,
			actionStatus:   store.StatusPending,
			notebookUpdate: notebook,
		}
	}
	errKind := reply.Code
	if errKind == "" {
		errKind = reply.Error
	}
	if errKind == "" {
		errKind = "validation"
	}
	detail := reply.Message
	if detail == "" {
		detail = reply.Raw
	}
	return actionExecResult{
		outcome:        runner.OutcomeValidation,
		errorKind:      errKind,
		errorDetail:    detail,
		notebookUpdate: notebook,
	}
}

func normalizeJSONArgs(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeJSONValue(v)
	}
	return out
}

// normalizeJSONValue turns exact integral float64 values into int64 so AGE's
// strict integer ABI never sees float representations.
func normalizeJSONValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil && float64(int64(f)) == f {
			return int64(f)
		}
		return x
	case float64:
		if float64(int64(x)) == x {
			return int64(x)
		}
		return x
	case map[string]any:
		return normalizeJSONArgs(x)
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = normalizeJSONValue(x[i])
		}
		return out
	default:
		return v
	}
}

func decodeJSONObject(raw string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return map[string]any{}, nil
	}
	return obj, nil
}

// parseJSONFallback extracts a JSON tool invocation object from model prose/fences.
// Supports {"tool": "<name>", "args": {...}, "rationale": "...", "notebook_update": "..."}
// as well as flat {"tool": "<name>", "<param>": ...}.
func parseJSONFallback(text string) (toolName string, args map[string]any, err error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", nil, errors.New("empty model response")
	}
	// Strip markdown code fences if present.
	if idx := strings.Index(trimmed, "```"); idx >= 0 {
		rest := trimmed[idx+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:]
		}
		if end := strings.Index(rest, "```"); end >= 0 {
			trimmed = strings.TrimSpace(rest[:end])
		}
	}
	// Locate first '{' and decode one JSON object.
	start := strings.IndexByte(trimmed, '{')
	if start < 0 {
		return "", nil, errors.New("no JSON object found in model output")
	}
	dec := json.NewDecoder(strings.NewReader(trimmed[start:]))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return "", nil, fmt.Errorf("invalid JSON in model output: %w", err)
	}
	name, _ := obj["tool"].(string)
	if name == "" {
		name, _ = obj["verb"].(string)
	}
	if name == "" {
		name, _ = obj["name"].(string)
	}
	if name == "" {
		return "", nil, errors.New("JSON response missing \"tool\" field")
	}
	outArgs := map[string]any{}
	if nested, ok := obj["args"].(map[string]any); ok {
		for k, v := range nested {
			outArgs[k] = v
		}
	} else if nested, ok := obj["arguments"].(map[string]any); ok {
		for k, v := range nested {
			outArgs[k] = v
		}
	} else {
		for k, v := range obj {
			if k == "tool" || k == "verb" || k == "name" {
				continue
			}
			outArgs[k] = v
		}
	}
	if r, ok := obj["rationale"].(string); ok && outArgs["rationale"] == nil {
		outArgs["rationale"] = r
	}
	if nb, ok := obj["notebook_update"].(string); ok && outArgs["notebook_update"] == nil {
		outArgs["notebook_update"] = nb
	}
	return name, outArgs, nil
}

// doJSONPost executes one HTTP POST bounded strictly by the remaining turn_timeout budget.
// If acquireSlot is non-nil, it acquires a backend concurrency permit BEFORE the
// turn_timeout timer starts and releases it immediately once the HTTP call returns
// (never holding the permit across MCP peer waits).
func doJSONPost(
	parentCtx context.Context,
	client *http.Client,
	url string,
	headers map[string]string,
	body any,
	remaining *time.Duration,
	acquireSlot func(context.Context) (func(), error),
) (status int, respBody []byte, retryAfter time.Duration, latencyMs int64, timedOut bool, err error) {
	if acquireSlot != nil {
		release, aerr := acquireSlot(parentCtx)
		if aerr != nil {
			return 0, nil, 0, 0, false, aerr
		}
		defer release()
	}
	if *remaining <= 0 {
		return 0, nil, 0, 0, true, context.DeadlineExceeded
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, nil, 0, 0, false, err
	}
	callCtx, cancel := context.WithTimeout(parentCtx, *remaining)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, 0, 0, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	t0 := time.Now()
	resp, err := client.Do(req)
	elapsed := time.Since(t0)
	*remaining -= elapsed
	latencyMs = elapsed.Milliseconds()

	if err != nil {
		if parentCtx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || callCtx.Err() == context.DeadlineExceeded) {
			return 0, nil, 0, latencyMs, true, err
		}
		return 0, nil, 0, latencyMs, false, err
	}
	defer resp.Body.Close()

	retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))

	data, rerr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if rerr != nil {
		if parentCtx.Err() == nil && (errors.Is(rerr, context.DeadlineExceeded) || callCtx.Err() == context.DeadlineExceeded) {
			return resp.StatusCode, nil, retryAfter, latencyMs, true, rerr
		}
		return resp.StatusCode, nil, retryAfter, latencyMs, false, rerr
	}
	return resp.StatusCode, data, retryAfter, latencyMs, false, nil
}

func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func httpErrorKind(status int) string {
	return fmt.Sprintf("http_%d", status)
}
