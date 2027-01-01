// Package harness implements isolated, stateless per-turn CLI & agent harness
// runners for AGE Phase 1.5 (sandbox framework, harness:agy, harness:cmd, harness:claude).
package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	DefaultWaitDelay       = 500 * time.Millisecond
	defaultPollInterval    = 20 * time.Millisecond
	defaultPostSubmitGrace = 5 * time.Second
	maxCaptureBytes        = 4 << 20
)

func init() {
	runner.RegisterBackend("harness:agy", NewAgy)
	runner.RegisterBackend("harness:cmd", NewCmd)
	runner.RegisterBackend("harness:claude", NewClaude)
}

// Sandbox encapsulates the Four Mandatory Harness Isolation Rules (Phase 1.5 Section 4.2):
//  1. Isolated per-seat 0700 WorkDir (wiped on exit unless KeepWorkDirs).
//  2. Strict env scrubbing with explicit allowlist (baseline + preset + pass_env + seat AGE_*).
//  3. Host-tool lockout + isolated per-seat Streamable HTTP MCP config.
//  4. Unix process-group supervision (Setpgid: true; SIGTERM -> grace -> SIGKILL to -pgid
//     on every exit path, plus cmd.WaitDelay so a child calling setsid(2) to escape the
//     process group can never hang the turn or Ctrl-C; note that a setsid(2)-detached
//     descendant escapes the Unix process group itself).
type Sandbox struct {
	KillGrace       time.Duration
	WaitDelay       time.Duration
	PollInterval    time.Duration
	PostSubmitGrace time.Duration
	PresetAllowEnv  []string
}

// Invocation describes a single prepared harness subprocess invocation.
type Invocation struct {
	Command    string
	Args       []string
	Stdin      []byte // optional stdin payload (avoids argv E2BIG on large prompts)
	PassEnv    []string
	ExtraFiles map[string][]byte // relative path inside WorkDir -> contents (written 0600)

	// output, if set, reads stdout as it arrives, in place of the shared parser
	// over what was captured of it.
	output outputParser
}

// outputParser reads a harness's stdout. The process may still be writing when
// parsed is called.
type outputParser interface {
	io.Writer
	parsed() *parsedHarnessOutput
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
				"disabled":  false,
				"type":      "http",
				"url":       tc.MCPURL,
				"serverUrl": tc.MCPURL,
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
		"{{MCP_CONFIG_PATH}}", prep.MCPConfigFile,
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
// completion, WaitDelay protection against setsid-detached children, and Unix
// process-group supervision (-pgid SIGTERM -> grace -> SIGKILL) on every exit path.
func (s *Sandbox) Run(ctx context.Context, tc *runner.TurnContext, buildInv func(prep *SeatPrep) (Invocation, error)) (runner.TurnResult, error) {
	releaseSlot := func() {}
	if tc.AcquireSlot != nil {
		release, err := tc.AcquireSlot(ctx)
		if err != nil {
			return runner.TurnResult{Outcome: runner.OutcomeCanceled}, nil
		}
		var slotOnce sync.Once
		releaseSlot = func() { slotOnce.Do(release) }
		defer releaseSlot()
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

	// Provide both spec names (AGE_TOKEN, AGE_MCP_CONFIG_PATH) and aliases
	// (AGE_BEARER_TOKEN, AGE_MCP_CONFIG) for compatibility.
	seatVars := map[string]string{
		"AGE_MCP_URL":         tc.MCPURL,
		"AGE_TOKEN":           tc.BearerToken,
		"AGE_BEARER_TOKEN":    tc.BearerToken,
		"AGE_ACTOR_ID":        tc.ActorID,
		"AGE_ROLE":            tc.Role,
		"AGE_MODEL_ID":        tc.CanonicalModel,
		"AGE_WORKDIR":         prep.WorkDir,
		"AGE_STEP":            strconv.FormatUint(tc.BasisStep, 10),
		"AGE_REQUEST_ID":      tc.RequestID,
		"AGE_PROMPT_FILE":     prep.PromptFile,
		"AGE_MCP_CONFIG_PATH": prep.MCPConfigFile,
		"AGE_MCP_CONFIG":      prep.MCPConfigFile,
	}

	waitDelay := s.WaitDelay
	if waitDelay <= 0 {
		waitDelay = DefaultWaitDelay
	}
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

	cmd := exec.Command(inv.Command, inv.Args...)
	cmd.Dir = prep.WorkDir
	cmd.Env = BuildScrubbedEnv(os.Environ(), s.PresetAllowEnv, inv.PassEnv, seatVars)
	cmd.WaitDelay = waitDelay
	if len(inv.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(inv.Stdin)
	}
	setProcessGroup(cmd)

	stdoutBuf := &cappedBuffer{max: maxCaptureBytes}
	stderrBuf := &cappedBuffer{max: maxCaptureBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf
	parseOutput := func() *parsedHarnessOutput { return parseHarnessOutput(stdoutBuf.String()) }
	if inv.output != nil {
		cmd.Stdout = inv.output
		parseOutput = inv.output.parsed
	}

	// Arm single-action turn gate on the host so the subprocess can submit at
	// most one move while being allowed postSubmitGrace to flush usage and notes.
	if tc.ArmSingleActionTurn != nil {
		tc.ArmSingleActionTurn()
		defer func() {
			if tc.DisarmSingleActionTurn != nil {
				tc.DisarmSingleActionTurn()
			}
		}()
	}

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

	// cleanupResidualGroup ensures no helper children survive in -pgid even
	// after the main process has already exited (SIGTERM -> killGrace -> SIGKILL).
	cleanupResidualGroup := func() {
		if err := signalProcessGroup(pid, 0); err != nil {
			return // process group is already empty
		}
		_ = signalProcessGroup(pid, syscall.SIGTERM)
		deadline := time.Now().Add(killGrace)
		for time.Now().Before(deadline) {
			if err := signalProcessGroup(pid, 0); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = signalProcessGroup(pid, syscall.SIGKILL)
	}

	// terminateGroup stops the main process and its entire process group,
	// bounded so a setsid-detached descendant holding stdio can never hang.
	terminateGroup := func() {
		_ = signalProcessGroup(pid, syscall.SIGTERM)
		select {
		case <-exitCh:
			cleanupResidualGroup()
			return
		case <-time.After(killGrace):
		}
		_ = signalProcessGroup(pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		select {
		case <-exitCh:
		case <-time.After(waitDelay + time.Second):
		}
		cleanupResidualGroup()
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

	finishAfterCommitted := func(st host.SeatStatus) (runner.TurnResult, error) {
		releaseSlot()
		select {
		case <-exitCh:
			cleanupResidualGroup()
		case <-time.After(postSubmitGrace):
			terminateGroup()
		}
		return s.buildActedResult(prep, parseOutput(), st, time.Since(t0)), nil
	}

	// waitPendingThenFinish handles simultaneous turns where this seat's move
	// was accepted as pending while waiting for a slower opponent:
	//   1. Frees the backend concurrency slot immediately so a peer on the same
	//      max_concurrent=1 backend can run without stalling.
	//   2. Waits up to max(action_timeout+postSubmitGrace, turn_timeout) for the
	//      step to settle (or the subprocess to exit on its own).
	//   3. Starts the postSubmitGrace countdown only AFTER the step settles so
	//      the subprocess always has time to print its JSON usage and notebook.
	waitPendingThenFinish := func() (runner.TurnResult, error) {
		releaseSlot()
		actionTimeout := tc.ActionTimeout
		if actionTimeout <= 0 {
			actionTimeout = host.DefaultActionTimeout
		}
		peerWaitCap := actionTimeout + postSubmitGrace
		if turnTimeout > peerWaitCap {
			peerWaitCap = turnTimeout
		}
		peerTimer := time.NewTimer(peerWaitCap)
		defer peerTimer.Stop()

		for {
			select {
			case <-exitCh:
				cleanupResidualGroup()
				st := host.SeatPending
				if cur, ok := checkDone(); ok {
					st = cur
				}
				return s.buildActedResult(prep, parseOutput(), st, time.Since(t0)), nil
			case <-ticker.C:
				if tc.CheckSeatStatus != nil {
					if cur, err := tc.CheckSeatStatus(); err == nil && cur != host.SeatPending {
						return finishAfterCommitted(cur)
					}
				}
			case <-peerTimer.C:
				return finishAfterCommitted(host.SeatPending)
			case <-ctx.Done():
				st := host.SeatPending
				if tc.CheckSeatStatus != nil {
					if cur, err := tc.CheckSeatStatus(); err == nil {
						st = cur
					}
				}
				return finishAfterCommitted(st)
			}
		}
	}

	handleDoneStatus := func(st host.SeatStatus) (runner.TurnResult, error) {
		if st == host.SeatPending {
			return waitPendingThenFinish()
		}
		return finishAfterCommitted(st)
	}

	for {
		select {
		case <-ctx.Done():
			// If the seat already submitted its move (e.g. its move just ended the match
			// or hit stop.max_steps), allow postSubmitGrace for the subprocess to finish
			// printing its JSON usage envelope and notebook before stopping it.
			if st, done := checkDone(); done {
				return handleDoneStatus(st)
			}
			terminateGroup()
			return runner.TurnResult{Outcome: runner.OutcomeCanceled}, nil

		case <-timer.C:
			// Check once more if seat submitted right as timeout fired.
			if st, done := checkDone(); done {
				return handleDoneStatus(st)
			}
			terminateGroup()
			metrics := s.buildFailedMetrics(parseOutput(), tc.CanonicalModel, time.Since(t0), "timeout")
			return runner.TurnResult{
				Outcome:     runner.OutcomeTimeout,
				ErrorKind:   "timeout",
				ErrorDetail: "harness exceeded turn_timeout",
				Calls:       []runner.CallMetrics{metrics},
			}, nil

		case <-ticker.C:
			// Host-authoritative single-action completion:
			// - If pending: free slot and wait for the step to settle before starting postSubmitGrace.
			// - If committed: start postSubmitGrace so the subprocess can print usage & notebook.
			if st, done := checkDone(); done {
				return handleDoneStatus(st)
			}

		case waitErr := <-exitCh:
			// Always clean up any helper processes left behind in -pgid (SIGTERM -> SIGKILL).
			cleanupResidualGroup()
			if st, done := checkDone(); done {
				return s.buildActedResult(prep, parseOutput(), st, time.Since(t0)), nil
			}
			out := parseOutput()
			errStr := stderrBuf.String()
			refused := out != nil && out.Refusal
			if inv.output == nil {
				refused = detectHarnessRefusal(stdoutBuf.String(), errStr)
			}
			if refused {
				metrics := s.buildFailedMetrics(out, tc.CanonicalModel, time.Since(t0), "refusal")
				return runner.TurnResult{
					Outcome:     runner.OutcomeRefusal,
					ErrorKind:   "refusal",
					ErrorDetail: strings.TrimSpace("harness reported safety refusal " + refusalDetail(out)),
					Calls:       []runner.CallMetrics{metrics},
				}, nil
			}
			if out != nil && out.Failure != "" {
				return runner.TurnResult{
					Outcome:     out.Failure,
					ErrorKind:   out.ErrorKind,
					ErrorDetail: out.ErrorDetail,
					Calls:       []runner.CallMetrics{s.buildFailedMetrics(out, tc.CanonicalModel, time.Since(t0), out.ErrorKind)},
				}, nil
			}
			errKind := "harness_no_action"
			detail := "harness exited without submitting an action"
			if waitErr != nil {
				errKind = "harness_exit"
				detail = fmt.Sprintf("harness exited (%v): %s", waitErr, strings.TrimSpace(errStr))
			}
			if out != nil && out.ErrorDetail != "" {
				detail += ": " + out.ErrorDetail
			}
			metrics := s.buildFailedMetrics(out, tc.CanonicalModel, time.Since(t0), errKind)
			return runner.TurnResult{
				Outcome:     runner.OutcomeValidation,
				ErrorKind:   errKind,
				ErrorDetail: detail,
				Calls:       []runner.CallMetrics{metrics},
			}, nil
		}
	}
}

func (s *Sandbox) buildFailedMetrics(parsed *parsedHarnessOutput, fallbackModel string, elapsed time.Duration, errKind string) runner.CallMetrics {
	metrics := runner.CallMetrics{
		RespondingModel: fallbackModel,
		LatencyMs:       elapsed.Milliseconds(),
		ErrorKind:       errKind,
	}
	if parsed != nil {
		if parsed.RespondingModel != "" {
			metrics.RespondingModel = parsed.RespondingModel
		}
		if parsed.UsageKnown {
			metrics.PromptTokens = parsed.PromptTokens
			metrics.CachedTokens = parsed.CachedTokens
			metrics.CacheWriteTokens = parsed.CacheWriteTokens
			metrics.CompletionTokens = parsed.CompletionTokens
			metrics.UsageKnown = true
		}
	}
	return metrics
}

func (s *Sandbox) buildActedResult(prep *SeatPrep, parsed *parsedHarnessOutput, status host.SeatStatus, elapsed time.Duration) runner.TurnResult {
	metrics := runner.CallMetrics{LatencyMs: elapsed.Milliseconds()}
	var nb *string

	if parsed != nil {
		if parsed.RespondingModel != "" {
			metrics.RespondingModel = parsed.RespondingModel
		}
		if parsed.UsageKnown {
			metrics.PromptTokens = parsed.PromptTokens
			metrics.CachedTokens = parsed.CachedTokens
			metrics.CacheWriteTokens = parsed.CacheWriteTokens
			metrics.CompletionTokens = parsed.CompletionTokens
			metrics.UsageKnown = true
		}
		if parsed.NotebookUpdate != nil {
			nb = parsed.NotebookUpdate
		}
	}

	// Also allow harness scripts/agents to write WorkDir/notebook_update.txt.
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

type parsedHarnessOutput struct {
	RespondingModel  string
	PromptTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	CompletionTokens int64
	UsageKnown       bool
	NotebookUpdate   *string
	Refusal          bool

	// Set by a harness's own parser when the harness says why it ended early:
	// OutcomeFailed or OutcomeTransport, with the reason. ErrorDetail may also stand alone.
	Failure     runner.TurnOutcomeKind
	ErrorKind   string
	ErrorDetail string
}

func refusalDetail(p *parsedHarnessOutput) string {
	if p == nil || p.ErrorDetail == "" {
		return ""
	}
	return "(" + p.ErrorDetail + ")"
}

type rawHarnessEnvelope struct {
	// Stream-json wrapper (agy --output-format stream-json)
	Event  string              `json:"event"`
	Init   *rawHarnessInit     `json:"init"`
	Result *rawHarnessEnvelope `json:"result"`

	// Common fields (agy --output-format json & flat custom CLIs)
	Model            string          `json:"model"`
	Status           string          `json:"status"`
	Response         string          `json:"response"`
	Error            string          `json:"error"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Usage            *rawUsage       `json:"usage"`

	// Flat token fields (custom harness:cmd scripts)
	PromptTokens     *int64  `json:"prompt_tokens"`
	CachedTokens     *int64  `json:"cached_tokens"`
	CacheWriteTokens *int64  `json:"cache_write_tokens"`
	CompletionTokens *int64  `json:"completion_tokens"`
	NotebookUpdate   *string `json:"notebook_update"`
	StopReason       string  `json:"stop_reason"`
	ErrorKind        string  `json:"error_kind"`
	Refusal          bool    `json:"refusal"`
}

type rawHarnessInit struct {
	Model string `json:"model"`
}

type rawUsage struct {
	InputTokens      *int64 `json:"input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
	ThinkingTokens   *int64 `json:"thinking_tokens"`
	CacheReadTokens  *int64 `json:"cache_read_tokens"`
	CacheWriteTokens *int64 `json:"cache_write_tokens"`
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
}

// parseHarnessOutput parses both agy headless JSON / stream-json envelopes
// (usage.input_tokens, usage.output_tokens, usage.thinking_tokens,
// usage.cache_read_tokens, response, structured_output) and flat harness:cmd JSON.
func parseHarnessOutput(stdout string) *parsedHarnessOutput {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return nil
	}

	var envelopes []rawHarnessEnvelope
	var single rawHarnessEnvelope
	if json.Unmarshal([]byte(trimmed), &single) == nil {
		envelopes = append(envelopes, single)
	} else {
		for _, line := range strings.Split(trimmed, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var env rawHarnessEnvelope
			if json.Unmarshal([]byte(line), &env) == nil {
				envelopes = append(envelopes, env)
			}
		}
	}
	if len(envelopes) == 0 {
		return nil
	}

	out := &parsedHarnessOutput{}
	applyEnv := func(env *rawHarnessEnvelope) {
		if env.Init != nil && env.Init.Model != "" {
			out.RespondingModel = env.Init.Model
		}
		if env.Result != nil {
			env = env.Result
		}
		if env.Model != "" {
			out.RespondingModel = env.Model
		}
		if env.Refusal || strings.EqualFold(env.StopReason, "refusal") || strings.EqualFold(env.ErrorKind, "refusal") {
			out.Refusal = true
		}
		// Nested usage object (agy JSON / stream-json format).
		if u := env.Usage; u != nil {
			if u.InputTokens != nil || u.OutputTokens != nil || u.PromptTokens != nil || u.CompletionTokens != nil {
				out.UsageKnown = true
			}
			if u.InputTokens != nil {
				out.PromptTokens = *u.InputTokens
			} else if u.PromptTokens != nil {
				out.PromptTokens = *u.PromptTokens
			}
			if u.CacheReadTokens != nil {
				out.CachedTokens = *u.CacheReadTokens
			}
			if u.CacheWriteTokens != nil {
				out.CacheWriteTokens = *u.CacheWriteTokens
			}
			// Per agy headless docs (input_tokens + output_tokens == total_tokens),
			// output_tokens already includes thinking_tokens; do not double-count them.
			var comp int64
			if u.OutputTokens != nil {
				comp = *u.OutputTokens
			} else if u.CompletionTokens != nil {
				comp = *u.CompletionTokens
			} else if u.ThinkingTokens != nil {
				comp = *u.ThinkingTokens
			}
			out.CompletionTokens = comp
		}
		// Flat token fields (custom harness:cmd format).
		if env.PromptTokens != nil || env.CompletionTokens != nil {
			out.UsageKnown = true
			if env.PromptTokens != nil {
				out.PromptTokens = *env.PromptTokens
			}
			if env.CachedTokens != nil {
				out.CachedTokens = *env.CachedTokens
			}
			if env.CacheWriteTokens != nil {
				out.CacheWriteTokens = *env.CacheWriteTokens
			}
			if env.CompletionTokens != nil {
				out.CompletionTokens = *env.CompletionTokens
			}
		}
		// Extract notebook_update from top-level field, structured_output, or JSON inside response.
		if env.NotebookUpdate != nil {
			out.NotebookUpdate = env.NotebookUpdate
		} else if len(env.StructuredOutput) > 0 {
			var m map[string]any
			if json.Unmarshal(env.StructuredOutput, &m) == nil {
				if s, ok := m["notebook_update"].(string); ok {
					out.NotebookUpdate = &s
				}
			}
		} else if env.Response != "" {
			if nb := extractNotebookFromText(env.Response); nb != nil {
				out.NotebookUpdate = nb
			}
		}
	}

	for i := range envelopes {
		applyEnv(&envelopes[i])
	}
	return out
}

func extractNotebookFromText(text string) *string {
	// Prose before the object may hold braces of its own, so try each one.
	for {
		idx := strings.IndexByte(text, '{')
		if idx < 0 {
			return nil
		}
		text = text[idx:]
		var m map[string]any
		if err := json.NewDecoder(strings.NewReader(text)).Decode(&m); err == nil {
			if s, ok := m["notebook_update"].(string); ok {
				return &s
			}
		}
		text = text[1:]
	}
}

func detectHarnessRefusal(stdout, stderr string) bool {
	if p := parseHarnessOutput(stdout); p != nil && p.Refusal {
		return true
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
