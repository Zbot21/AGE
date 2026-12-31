// Package harness implements isolated, stateless per-turn CLI & agent harness
// runners for AGE Phase 1.5 (sandbox framework, harness:agy, harness:cmd).
package harness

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
	"sync"
	"syscall"
	"time"

	"github.com/Zbot21/AGE/pkg/runner"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

const (
	DefaultKillGrace       = 5 * time.Second
	defaultPollInterval    = 20 * time.Millisecond
	defaultPostSubmitGrace = 150 * time.Millisecond
	maxCaptureBytes        = 4 << 20
)

func init() {
	runner.RegisterBackend("harness:agy", NewAgy)
	runner.RegisterBackend("harness:cmd", NewCmd)
}

// Sandbox encapsulates the Four Mandatory Harness Isolation Rules (Phase 1.5 Section 4.2):
//  1. Isolated per-seat 0700 WorkDir (wiped on exit unless KeepWorkDirs).
//  2. Strict env scrubbing with explicit allowlist (baseline + preset + pass_env + seat AGE_*).
//  3. True host-tool lockout (allow_host_tools: false by default) + isolated per-seat MCP config.
//  4. Unix process-group supervision (Setpgid: true; SIGTERM -> grace -> SIGKILL to -pgid).
type Sandbox struct {
	KillGrace       time.Duration
	PollInterval    time.Duration
	PostSubmitGrace time.Duration
	PresetAllowEnv  []string
}

// Invocation describes a single prepared harness subprocess invocation.
type Invocation struct {
	Command    string
	Args       []string
	PassEnv    []string
	ExtraFiles map[string][]byte // relative path inside WorkDir -> contents (written 0600)
}

// SeatPrep holds paths written into an isolated 0700 seat workdir for one turn.
type SeatPrep struct {
	WorkDir       string
	PromptFile    string
	MCPConfigFile string
	PromptText    string
	Cleanup       func()
}

// PrepareWorkDir creates an isolated 0700 per-seat working directory and writes
// the turn prompt and isolated Streamable HTTP MCP config into it.
func PrepareWorkDir(tc *runner.TurnContext, extraFiles map[string][]byte) (*SeatPrep, error) {
	safeActor := sanitizeName(tc.ActorID)
	dir, err := os.MkdirTemp("", "age-seat-"+safeActor+"-*")
	if err != nil {
		return nil, fmt.Errorf("harness: create workdir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("harness: chmod 0700 workdir: %w", err)
	}

	cleanup := func() {
		if !tc.KeepWorkDirs {
			_ = os.RemoveAll(dir)
		}
	}

	promptText := runner.BuildHarnessPrompt(tc)
	promptFile := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(promptFile, []byte(promptText), 0o600); err != nil {
		cleanup()
		return nil, fmt.Errorf("harness: write prompt file: %w", err)
	}

	mcpConfig := map[string]any{
		"mcpServers": map[string]any{
			"age": map[string]any{
				"type": "http",
				"url":  tc.MCPURL,
				"headers": map[string]string{
					"Authorization": "Bearer " + tc.BearerToken,
				},
			},
		},
	}
	mcpBytes, err := json.MarshalIndent(mcpConfig, "", "  ")
	if err != nil {
		cleanup()
		return nil, err
	}
	mcpFile := filepath.Join(dir, "mcp_config.json")
	if err := os.WriteFile(mcpFile, mcpBytes, 0o600); err != nil {
		cleanup()
		return nil, fmt.Errorf("harness: write mcp_config.json: %w", err)
	}

	for rel, content := range extraFiles {
		dst := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			cleanup()
			return nil, err
		}
		if err := os.WriteFile(dst, content, 0o600); err != nil {
			cleanup()
			return nil, fmt.Errorf("harness: write %s: %w", rel, err)
		}
	}

	return &SeatPrep{
		WorkDir:       dir,
		PromptFile:    promptFile,
		MCPConfigFile: mcpFile,
		PromptText:    promptText,
		Cleanup:       cleanup,
	}, nil
}

// BuildScrubbedEnv constructs a strictly scrubbed subprocess environment containing ONLY:
//   - baseline system vars (PATH, HOME, USER, TMPDIR, LANG, LC_*, TERM, XDG_*, proxy vars)
//   - preset auth allowlist vars (e.g. CLAUDE_CONFIG_DIR)
//   - user-configured pass_env vars
//   - the seat's own AGE_* variables
//
// Never passes peer tokens, DM token, unrelated API keys, or .sqlite paths.
func BuildScrubbedEnv(parentEnv, presetAllow, passEnv []string, seatVars map[string]string) []string {
	baselineExact := map[string]bool{
		"PATH":          true,
		"HOME":          true,
		"USER":          true,
		"LOGNAME":       true,
		"TMPDIR":        true,
		"LANG":          true,
		"TERM":          true,
		"TZ":            true,
		"SSL_CERT_FILE": true,
		"SSL_CERT_DIR":  true,
		"HTTP_PROXY":    true,
		"HTTPS_PROXY":   true,
		"NO_PROXY":      true,
		"ALL_PROXY":     true,
		"http_proxy":    true,
		"https_proxy":   true,
		"no_proxy":      true,
		"all_proxy":     true,
	}
	allowExact := map[string]bool{}
	for _, k := range presetAllow {
		if k != "" {
			allowExact[k] = true
		}
	}
	for _, k := range passEnv {
		if k != "" {
			allowExact[k] = true
		}
	}

	kept := map[string]string{}
	for _, entry := range parentEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		// Never inherit parent AGE_* variables.
		if strings.HasPrefix(k, "AGE_") {
			continue
		}
		if baselineExact[k] || allowExact[k] || strings.HasPrefix(k, "XDG_") || strings.HasPrefix(k, "LC_") {
			kept[k] = v
		}
	}
	for k, v := range seatVars {
		kept[k] = v
	}

	out := make([]string, 0, len(kept))
	for k, v := range kept {
		out = append(out, k+"="+v)
	}
	return out
}

// ExpandArgsTemplate expands harness placeholder tokens in args_template.
func ExpandArgsTemplate(tmpl []string, tc *runner.TurnContext, prep *SeatPrep) []string {
	replacer := strings.NewReplacer(
		"{{PROMPT_FILE}}", prep.PromptFile,
		"{{PROMPT}}", prep.PromptText,
		"{{MCP_URL}}", tc.MCPURL,
		"{{MCP_CONFIG}}", prep.MCPConfigFile,
		"{{MODEL}}", tc.Model,
		"{{MODEL_ID}}", tc.CanonicalModel,
		"{{ACTOR_ID}}", tc.ActorID,
		"{{ROLE}}", tc.Role,
		"{{STEP}}", strconv.FormatUint(tc.BasisStep, 10),
		"{{WORKDIR}}", prep.WorkDir,
		"{{REQUEST_ID}}", tc.RequestID,
	)
	out := make([]string, len(tmpl))
	for i, s := range tmpl {
		out[i] = replacer.Replace(s)
	}
	return out
}

// Run executes a single isolated harness turn with host-status-driven single-action
// completion and Unix process-group supervision (-pgid SIGTERM -> grace -> SIGKILL).
func (s *Sandbox) Run(ctx context.Context, tc *runner.TurnContext, buildInv func(prep *SeatPrep) (Invocation, error)) (runner.TurnResult, error) {
	if tc.AcquireSlot != nil {
		release, err := tc.AcquireSlot(ctx)
		if err != nil {
			return runner.TurnResult{Outcome: runner.OutcomeCanceled}, nil
		}
		defer release()
	}
	if tc.CheckSeatStatus != nil {
		if st, err := tc.CheckSeatStatus(); err == nil && (st == host.SeatPending || st == host.SeatCommitted) {
			return runner.TurnResult{Outcome: runner.OutcomeActed, ActionStatus: string(st)}, nil
		}
	}

	prep, err := PrepareWorkDir(tc, nil)
	if err != nil {
		return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorKind: "sandbox_error", ErrorDetail: err.Error()}, err
	}
	defer prep.Cleanup()

	inv, err := buildInv(prep)
	if err != nil {
		return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorKind: "sandbox_error", ErrorDetail: err.Error()}, err
	}
	for rel, content := range inv.ExtraFiles {
		dst := filepath.Join(prep.WorkDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorKind: "sandbox_error", ErrorDetail: err.Error()}, err
		}
		if err := os.WriteFile(dst, content, 0o600); err != nil {
			return runner.TurnResult{Outcome: runner.OutcomeTransport, ErrorKind: "sandbox_error", ErrorDetail: err.Error()}, err
		}
	}

	seatVars := map[string]string{
		"AGE_MCP_URL":      tc.MCPURL,
		"AGE_BEARER_TOKEN": tc.BearerToken,
		"AGE_ACTOR_ID":     tc.ActorID,
		"AGE_ROLE":         tc.Role,
		"AGE_MODEL_ID":     tc.CanonicalModel,
		"AGE_WORKDIR":      prep.WorkDir,
		"AGE_STEP":         strconv.FormatUint(tc.BasisStep, 10),
		"AGE_REQUEST_ID":   tc.RequestID,
		"AGE_PROMPT_FILE":  prep.PromptFile,
		"AGE_MCP_CONFIG":   prep.MCPConfigFile,
	}

	cmd := exec.Command(inv.Command, inv.Args...)
	cmd.Dir = prep.WorkDir
	cmd.Env = BuildScrubbedEnv(os.Environ(), s.PresetAllowEnv, inv.PassEnv, seatVars)
	setProcessGroup(cmd)

	stdoutBuf := &cappedBuffer{max: maxCaptureBytes}
	stderrBuf := &cappedBuffer{max: maxCaptureBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		return runner.TurnResult{
			Outcome:     runner.OutcomeTransport,
			ErrorKind:   "harness_start",
			ErrorDetail: err.Error(),
			Calls:       []runner.CallMetrics{{LatencyMs: time.Since(t0).Milliseconds(), ErrorKind: "harness_start"}},
		}, err
	}
	pid := cmd.Process.Pid

	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()

	killGrace := s.KillGrace
	if killGrace <= 0 {
		killGrace = DefaultKillGrace
	}
	pollInterval := s.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	postSubmitGrace := s.PostSubmitGrace
	if postSubmitGrace <= 0 {
		postSubmitGrace = defaultPostSubmitGrace
	}
	turnTimeout := tc.TurnTimeout
	if turnTimeout <= 0 {
		turnTimeout = runner.DefaultTurnTimeout
	}

	terminateGroup := func() {
		_ = signalProcessGroup(pid, syscall.SIGTERM)
		select {
		case <-exitCh:
			return
		case <-time.After(killGrace):
		}
		_ = signalProcessGroup(pid, syscall.SIGKILL)
		<-exitCh
	}

	checkDone := func() (host.SeatStatus, bool) {
		if tc.CheckSeatStatus == nil {
			return host.SeatMissing, false
		}
		st, err := tc.CheckSeatStatus()
		if err != nil {
			return host.SeatMissing, false
		}
		return st, st == host.SeatPending || st == host.SeatCommitted
	}

	timer := time.NewTimer(turnTimeout)
	defer timer.Stop()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			terminateGroup()
			return runner.TurnResult{Outcome: runner.OutcomeCanceled}, nil

		case <-timer.C:
			// Check once more if seat submitted right as timeout fired.
			if st, done := checkDone(); done {
				terminateGroup()
				return s.buildActedResult(prep, stdoutBuf.String(), st, time.Since(t0)), nil
			}
			terminateGroup()
			ms := time.Since(t0).Milliseconds()
			return runner.TurnResult{
				Outcome:     runner.OutcomeTimeout,
				ErrorKind:   "timeout",
				ErrorDetail: "harness exceeded turn_timeout",
				Calls:       []runner.CallMetrics{{RespondingModel: tc.CanonicalModel, LatencyMs: ms, ErrorKind: "timeout"}},
			}, nil

		case <-ticker.C:
			// Host-authoritative single-action completion:
			// As soon as host reports pending or committed for this step, the turn is complete!
			if st, done := checkDone(); done {
				// Give the subprocess a brief window to finish cleanly and emit stdout/notebook,
				// then forcefully terminate the process group so it can never play a second turn.
				select {
				case <-exitCh:
				case <-time.After(postSubmitGrace):
					terminateGroup()
				}
				return s.buildActedResult(prep, stdoutBuf.String(), st, time.Since(t0)), nil
			}

		case waitErr := <-exitCh:
			ms := time.Since(t0).Milliseconds()
			// Ensure no lingering background descendants survive in the process group.
			_ = signalProcessGroup(pid, syscall.SIGTERM)
			if st, done := checkDone(); done {
				return s.buildActedResult(prep, stdoutBuf.String(), st, time.Since(t0)), nil
			}
			outStr := stdoutBuf.String()
			errStr := stderrBuf.String()
			if detectHarnessRefusal(outStr, errStr) {
				return runner.TurnResult{
					Outcome:     runner.OutcomeRefusal,
					ErrorKind:   "refusal",
					ErrorDetail: "harness reported safety refusal",
					Calls:       []runner.CallMetrics{{RespondingModel: tc.CanonicalModel, LatencyMs: ms, ErrorKind: "refusal"}},
				}, nil
			}
			errKind := "harness_no_action"
			detail := "harness exited without submitting an action"
			if waitErr != nil {
				errKind = "harness_exit"
				detail = fmt.Sprintf("harness exited (%v): %s", waitErr, strings.TrimSpace(errStr))
			}
			return runner.TurnResult{
				Outcome:     runner.OutcomeValidation,
				ErrorKind:   errKind,
				ErrorDetail: detail,
				Calls:       []runner.CallMetrics{{RespondingModel: tc.CanonicalModel, LatencyMs: ms, ErrorKind: errKind}},
			}, nil
		}
	}
}

func (s *Sandbox) buildActedResult(prep *SeatPrep, stdout string, status host.SeatStatus, elapsed time.Duration) runner.TurnResult {
	metrics := runner.CallMetrics{LatencyMs: elapsed.Milliseconds()}
	var nb *string

	// Parse optional JSON output (usage / responding_model / notebook_update).
	if parsed := parseHarnessJSON(stdout); parsed != nil {
		if parsed.RespondingModel != "" {
			metrics.RespondingModel = parsed.RespondingModel
		}
		metrics.PromptTokens = parsed.PromptTokens
		metrics.CachedTokens = parsed.CachedTokens
		metrics.CacheWriteTokens = parsed.CacheWriteTokens
		metrics.CompletionTokens = parsed.CompletionTokens
		if parsed.NotebookUpdate != nil {
			nb = parsed.NotebookUpdate
		}
	}

	// Also allow harness scripts to write WorkDir/notebook_update.txt.
	if nb == nil {
		if b, err := os.ReadFile(filepath.Join(prep.WorkDir, "notebook_update.txt")); err == nil {
			text := string(b)
			nb = &text
		}
	}

	return runner.TurnResult{
		Outcome:        runner.OutcomeActed,
		ActionStatus:   string(status),
		NotebookUpdate: nb,
		Calls:          []runner.CallMetrics{metrics},
	}
}

type harnessJSONOutput struct {
	RespondingModel  string  `json:"model"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	NotebookUpdate   *string `json:"notebook_update"`
	StopReason       string  `json:"stop_reason"`
	ErrorKind        string  `json:"error_kind"`
	Refusal          bool    `json:"refusal"`
}

func parseHarnessJSON(stdout string) *harnessJSONOutput {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return nil
	}
	// Try full stdout first, then last JSON line.
	var out harnessJSONOutput
	if json.Unmarshal([]byte(trimmed), &out) == nil {
		return &out
	}
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "{") {
			if json.Unmarshal([]byte(line), &out) == nil {
				return &out
			}
		}
	}
	return nil
}

func detectHarnessRefusal(stdout, stderr string) bool {
	if p := parseHarnessJSON(stdout); p != nil {
		if p.Refusal || strings.EqualFold(p.StopReason, "refusal") || strings.EqualFold(p.ErrorKind, "refusal") {
			return true
		}
	}
	lower := strings.ToLower(stdout + "\n" + stderr)
	return strings.Contains(lower, `"stop_reason":"refusal"`) ||
		strings.Contains(lower, `"stop_reason": "refusal"`) ||
		strings.Contains(lower, `"refusal":true`)
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "seat"
	}
	return b.String()
}

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rem := c.max - c.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			c.buf.Write(p[:rem])
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}
