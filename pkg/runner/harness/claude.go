package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Zbot21/AGE/pkg/runner"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

const (
	// Claude Code needs one more model call after its move to write its notes and
	// usage. A seat that exits sooner ends the wait.
	claudePostSubmitGrace = 20 * time.Second
	claudeMCPTimeoutSlack = time.Minute
	maxClaudeLineBytes    = 16 << 20
)

// claudeSettings holds for every seat. Notes the user's Claude Code keeps between
// sessions stay out of the game, and Claude Code may not go on with another model
// after a safety flag, which would then play under this seat's model_id.
const claudeSettings = `{"autoMemoryEnabled":false,"switchModelsOnFlag":false}`

// ClaudeRunner implements harness:claude: one `claude -p` process per turn, with
// nothing kept between turns but the seat's notebook.
//
//   - Reads the prompt from stdin, so its size is not limited by argv.
//   - Reaches the game through an MCP config of its own, and no other MCP server.
//   - Loads no settings files: hooks, or an advisor model, could play the seat too.
//     A sign-in kept in settings (apiKeyHelper, env) therefore needs pass_env.
//   - With allow_host_tools: false (the default) it has no tools but the game's.
//   - An args_template replaces all of these arguments. It must ask for stream-json
//     output, or usage, notes and refusals are not seen.
//   - Stays signed in through CLAUDE_CONFIG_DIR or HOME.
//
// Claude Code tells the model the email address of the signed-in account; there is
// no switch for that.
type ClaudeRunner struct {
	name    string
	cfg     runner.BackendConfig
	sandbox *Sandbox
}

// NewClaude constructs a harness:claude runner.
func NewClaude(name string, cfg runner.BackendConfig, _ runner.FactoryOptions) (runner.Runner, error) {
	return &ClaudeRunner{
		name: name,
		cfg:  cfg,
		sandbox: &Sandbox{
			KillGrace:       DefaultKillGrace,
			WaitDelay:       DefaultWaitDelay,
			PostSubmitGrace: claudePostSubmitGrace,
			PresetAllowEnv:  []string{"CLAUDE_CONFIG_DIR"},
		},
	}, nil
}

func (r *ClaudeRunner) Kind() string       { return "harness:claude" }
func (r *ClaudeRunner) MemoryMode() string { return "notebook" }
func (r *ClaudeRunner) Close() error       { return nil }

func (r *ClaudeRunner) CanonicalModelID(model string) string {
	prefix := r.cfg.ModelIDPrefix
	if prefix == "" {
		prefix = "harness:claude"
	}
	return runner.CanonicalModelID(prefix, model)
}

func (r *ClaudeRunner) RunTurn(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
	stream := &claudeStream{}
	res, err := r.sandbox.Run(ctx, tc, func(prep *SeatPrep) (Invocation, error) {
		return r.invocation(tc, prep, stream)
	})
	if others := stream.otherModels(); len(others) > 0 && tc.Log != nil {
		fmt.Fprintf(tc.Log, "seat %s: Claude Code also used %s this turn; the cost estimate prices it like the seat's model\n", tc.ActorID, strings.Join(others, ", "))
	}
	if res.Outcome == runner.OutcomeActed && len(res.Calls) > 0 && !stream.finished() && tc.Log != nil {
		fmt.Fprintf(tc.Log, "seat %s: Claude Code was stopped before it finished; its notes may be lost and its usage is incomplete\n", tc.ActorID)
	}
	return res, err
}

func (r *ClaudeRunner) invocation(tc *runner.TurnContext, prep *SeatPrep, stream *claudeStream) (Invocation, error) {
	// A tool call may wait for other seats for up to action_timeout, longer than
	// Claude Code would otherwise let an MCP request take.
	actionTimeout := tc.ActionTimeout
	if actionTimeout <= 0 {
		actionTimeout = host.DefaultActionTimeout
	}
	mcpConfig, err := json.MarshalIndent(map[string]any{
		"mcpServers": map[string]any{
			"age": map[string]any{
				"type":    "http",
				"url":     tc.MCPURL,
				"headers": map[string]string{"Authorization": "Bearer " + tc.BearerToken},
				"timeout": (actionTimeout + claudeMCPTimeoutSlack).Milliseconds(),
			},
		},
	}, "", "  ")
	if err != nil {
		return Invocation{}, err
	}

	inv := Invocation{
		Command:    r.cfg.Command,
		PassEnv:    r.cfg.PassEnv,
		Stdin:      []byte(prep.PromptText),
		ExtraFiles: map[string][]byte{"mcp_config.json": mcpConfig}, // in place of the generic one
		output:     stream,
	}
	if inv.Command == "" {
		inv.Command = "claude"
	}
	if len(r.cfg.ArgsTemplate) > 0 {
		inv.Args = ExpandArgsTemplate(r.cfg.ArgsTemplate, tc, prep)
		if strings.Contains(strings.Join(r.cfg.ArgsTemplate, " "), "{{PROMPT") {
			inv.Stdin = nil
		}
		return inv, nil
	}

	inv.Args = []string{
		"-p",
		"--output-format", "stream-json", "--verbose",
		"--include-partial-messages", // or a killed process leaves no output tokens behind
		"--strict-mcp-config", "--mcp-config", prep.MCPConfigFile,
		"--allowedTools", "mcp__age__*",
		"--disallowedTools", "mcp__age__wait_for_turn",
		"--setting-sources", "",
		"--settings", claudeSettings,
		"--disable-slash-commands",
		"--no-session-persistence",
		"--model", tc.Model,
	}
	if effort, ok := tc.Params["effort"].(string); ok && effort != "" {
		inv.Args = append(inv.Args, "--effort", effort)
	}
	if !r.cfg.HostToolsAllowed() {
		inv.Args = append(inv.Args, "--tools", "")
	}
	return inv, nil
}

// claudeStream reads `claude --output-format stream-json` line by line as it arrives.
type claudeStream struct {
	mu      sync.Mutex
	pending []byte
	skip    bool // the rest of an overlong line

	usage     map[string]claudeUsage // by API message, until the final result has the sum
	current   string
	lastModel string // of the latest API message
	moveModel string // of the latest message that called one of the game's actions
	stop      string
	category  string
	errorCode string
	notebook  *string
	result    *claudeEvent
}

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"` // neither read from nor written to the cache
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

type claudeStop struct {
	StopReason  string `json:"stop_reason"`
	StopDetails *struct {
		Category string `json:"category"`
	} `json:"stop_details"`
}

type claudeMessage struct {
	claudeStop
	ID      string `json:"id"`
	Model   string `json:"model"`
	Content []struct {
		Type string `json:"type"`
		Name string `json:"name"`
		Text string `json:"text"`
	} `json:"content"`
	Usage *claudeUsage `json:"usage"`
}

type claudeEvent struct {
	claudeStop
	Type    string          `json:"type"`
	Error   string          `json:"error"`   // type "assistant", when the API call failed
	Event   *claudeAPIEvent `json:"event"`   // type "stream_event"
	Message json.RawMessage `json:"message"` // type "assistant", among others

	// type "result"
	IsError        bool         `json:"is_error"`
	Result         string       `json:"result"`
	TerminalReason string       `json:"terminal_reason"`
	APIErrorStatus int          `json:"api_error_status"`
	Usage          *claudeUsage `json:"usage"`
	ModelUsage     map[string]struct {
		InputTokens              int64 `json:"inputTokens"`
		OutputTokens             int64 `json:"outputTokens"`
		CacheReadInputTokens     int64 `json:"cacheReadInputTokens"`
		CacheCreationInputTokens int64 `json:"cacheCreationInputTokens"`
	} `json:"modelUsage"`
}

type claudeAPIEvent struct {
	Type    string         `json:"type"`
	Message *claudeMessage `json:"message"`
	Delta   *claudeStop    `json:"delta"`
	Usage   *claudeUsage   `json:"usage"`
}

func (c *claudeStream) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		chunk, rest, complete := bytes.Cut(p, []byte("\n"))
		p = rest
		if !c.skip {
			c.pending = append(c.pending, chunk...)
			if len(c.pending) > maxClaudeLineBytes {
				c.pending, c.skip = nil, true
			}
		}
		if complete {
			c.line(c.pending)
			c.pending, c.skip = c.pending[:0], false
		}
	}
	return n, nil
}

func (c *claudeStream) line(raw []byte) {
	var ev claudeEvent
	if len(raw) == 0 || json.Unmarshal(raw, &ev) != nil {
		return
	}
	switch ev.Type {
	case "stream_event":
		if ev.Event != nil {
			c.apiEvent(ev.Event)
		}
	case "assistant":
		var m claudeMessage
		if json.Unmarshal(ev.Message, &m) == nil {
			c.errorCode = ev.Error
			c.assistant(&m)
		}
	case "result":
		c.result = &ev
		// After an API error this may name the stop of a message that Claude Code
		// wrote itself, so it can add a refusal but not take one back.
		if ev.StopReason == "refusal" {
			c.setStop(&ev.claudeStop)
		}
	}
}

func (c *claudeStream) apiEvent(ev *claudeAPIEvent) {
	switch ev.Type {
	case "message_start":
		if ev.Message == nil {
			return
		}
		c.current = ev.Message.ID
		c.lastModel = ev.Message.Model
		c.addUsage(c.current, ev.Message.Usage)
	case "message_delta":
		c.addUsage(c.current, ev.Usage)
		if ev.Delta != nil {
			c.setStop(ev.Delta)
		}
	}
}

// addUsage takes in a count of one API message. Counts only grow, and an event may
// leave out those that an earlier one gave, so the highest of each is the latest.
func (c *claudeStream) addUsage(id string, u *claudeUsage) {
	if u == nil {
		return
	}
	if c.usage == nil {
		c.usage = map[string]claudeUsage{}
	}
	have := c.usage[id]
	c.usage[id] = claudeUsage{
		InputTokens:              max(have.InputTokens, u.InputTokens),
		CacheCreationInputTokens: max(have.CacheCreationInputTokens, u.CacheCreationInputTokens),
		CacheReadInputTokens:     max(have.CacheReadInputTokens, u.CacheReadInputTokens),
		OutputTokens:             max(have.OutputTokens, u.OutputTokens),
	}
}

func (c *claudeStream) setStop(s *claudeStop) {
	c.stop = s.StopReason
	if s.StopDetails != nil && s.StopDetails.Category != "" {
		c.category = s.StopDetails.Category
	}
}

func (c *claudeStream) assistant(m *claudeMessage) {
	// Without partial messages, these are the only sign of a refusal and the only
	// usage before the result.
	if m.StopReason == "refusal" {
		c.setStop(&m.claudeStop)
	}
	if m.Model == "" || m.Model == "<synthetic>" {
		return // written by Claude Code itself
	}
	c.addUsage(m.ID, m.Usage)
	c.lastModel = m.Model
	for _, b := range m.Content {
		switch b.Type {
		case "tool_use":
			if strings.HasPrefix(b.Name, "mcp__age__") && b.Name != "mcp__age__read_channel" {
				c.moveModel = m.Model
			}
		case "text":
			if nb := extractNotebookFromText(b.Text); nb != nil {
				c.notebook = nb
			}
		}
	}
}

// playedBy is the model to name for the turn.
func (c *claudeStream) playedBy() string {
	if c.moveModel != "" {
		return c.moveModel
	}
	return c.lastModel
}

func (c *claudeStream) finished() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.result != nil
}

func (c *claudeStream) otherModels() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.result == nil || c.playedBy() == "" {
		return nil
	}
	var others []string
	for model := range c.result.ModelUsage {
		// A name may carry a context size, such as "[1m]".
		if name, _, _ := strings.Cut(model, "["); name != c.playedBy() {
			others = append(others, model)
		}
	}
	slices.Sort(others)
	return others
}

func (c *claudeStream) parsed() *parsedHarnessOutput {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.line(c.pending) // a last line may lack its newline; half a line is not JSON

	var sum claudeUsage
	add := func(u claudeUsage) {
		sum.InputTokens += u.InputTokens
		sum.CacheCreationInputTokens += u.CacheCreationInputTokens
		sum.CacheReadInputTokens += u.CacheReadInputTokens
		sum.OutputTokens += u.OutputTokens
	}
	known := true
	switch {
	case c.result != nil && len(c.result.ModelUsage) > 0:
		for _, u := range c.result.ModelUsage {
			add(claudeUsage{u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens, u.OutputTokens})
		}
	case c.result != nil && c.result.Usage != nil:
		add(*c.result.Usage)
	case len(c.usage) > 0:
		for _, u := range c.usage {
			add(u)
		}
	default:
		known = false
	}

	out := &parsedHarnessOutput{
		RespondingModel: c.playedBy(),
		// PromptTokens includes the cached ones, as with other harnesses.
		PromptTokens:     sum.InputTokens + sum.CacheReadInputTokens,
		CachedTokens:     sum.CacheReadInputTokens,
		CacheWriteTokens: sum.CacheCreationInputTokens,
		CompletionTokens: sum.OutputTokens,
		UsageKnown:       known,
		NotebookUpdate:   c.notebook,
	}
	if c.stop == "refusal" {
		out.Refusal = true
		out.ErrorDetail = c.category
		return out
	}
	if c.result != nil && c.result.IsError {
		out.ErrorDetail = "Claude Code: " + c.result.Result
		if c.result.TerminalReason == "api_error" {
			out.Failure, out.ErrorKind = c.apiFailure()
		}
	}
	return out
}

// apiFailure sorts the error Claude Code gave up on, after retries of its own.
func (c *claudeStream) apiFailure() (runner.TurnOutcomeKind, string) {
	kind := c.errorCode
	if kind == "" {
		kind = "harness_api_error"
		if c.result.APIErrorStatus != 0 {
			kind = fmt.Sprintf("http_%d", c.result.APIErrorStatus)
		}
	}
	switch c.result.APIErrorStatus {
	case 400, 401, 402, 403, 404, 413, 422:
		return runner.OutcomeFailed, kind
	}
	if c.errorCode == "authentication_failed" { // signed out: no request was made
		return runner.OutcomeFailed, kind
	}
	return runner.OutcomeTransport, kind
}
