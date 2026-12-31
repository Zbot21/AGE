package harness

import (
	"context"
	"encoding/json"
	"path/filepath"

	"github.com/Zbot21/AGE/pkg/runner"
)

// AgyRunner implements harness:agy — stateless per-turn invocation of the `agy` CLI.
//
// Isolation & invocation details (per official Antigravity CLI docs):
//   - Writes isolated per-seat Streamable HTTP MCP config to `.agents/mcp_config.json`
//     inside `seat.WorkDir` (where `agy` discovers workspace MCP servers).
//   - Passes the turn prompt over stdin via `--input-format stream-json --output-format stream-json`
//     so arbitrarily large prompts (>140 KB) never hit OS argv E2BIG limits, and parses
//     real `agy` result envelopes (`usage.input_tokens`, `usage.output_tokens`,
//     `usage.thinking_tokens`, `usage.cache_read_tokens`, `response`).
//   - When `allow_host_tools: false` (default), enables `--sandbox` and passes
//     `--settings <agy_settings.json>` with `permissions.allow: ["mcp(age/*)"]` and
//     `permissions.deny` blocking `command(*)`, `read_file(*)`, `write_file(*)`,
//     `read_url(*)`, `execute_url(*)`, and `download_url(*)`. Note: `agy` does not
//     currently expose a `--tools ""` flag to strip built-in tool schemas; lockout is
//     enforced through `agy`'s `--sandbox` and permission deny rules.
type AgyRunner struct {
	name    string
	cfg     runner.BackendConfig
	sandbox *Sandbox
}

// NewAgy constructs a harness:agy runner.
func NewAgy(name string, cfg runner.BackendConfig, _ runner.FactoryOptions) (runner.Runner, error) {
	return &AgyRunner{
		name: name,
		cfg:  cfg,
		sandbox: &Sandbox{
			KillGrace: DefaultKillGrace,
			WaitDelay: DefaultWaitDelay,
		},
	}, nil
}

func (r *AgyRunner) Kind() string       { return "harness:agy" }
func (r *AgyRunner) MemoryMode() string { return "notebook" }
func (r *AgyRunner) Close() error       { return nil }

func (r *AgyRunner) CanonicalModelID(model string) string {
	prefix := r.cfg.ModelIDPrefix
	if prefix == "" {
		prefix = "harness:agy"
	}
	return runner.CanonicalModelID(prefix, model)
}

func (r *AgyRunner) RunTurn(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
	return r.sandbox.Run(ctx, tc, func(prep *SeatPrep) (Invocation, error) {
		command := r.cfg.Command
		if command == "" {
			command = "agy"
		}

		// Workspace MCP server configuration at <WorkDir>/.agents/mcp_config.json
		// (the documented path where `agy` loads project-scoped MCP servers).
		workspaceMCP := map[string]any{
			"mcpServers": map[string]any{
				"age": map[string]any{
					"disabled":  false,
					"serverUrl": tc.MCPURL,
					"url":       tc.MCPURL,
					"headers": map[string]string{
						"Authorization": "Bearer " + tc.BearerToken,
					},
				},
			},
		}
		workspaceMCPBytes, err := json.MarshalIndent(workspaceMCP, "", "  ")
		if err != nil {
			return Invocation{}, err
		}

		// Session-only settings passed via `--settings <path>` using documented
		// Antigravity CLI permission rules (Deny > Ask > Allow).
		settings := map[string]any{}
		if !r.cfg.HostToolsAllowed() {
			settings["permissions"] = map[string]any{
				"allow": []string{"mcp(age/*)"},
				"deny": []string{
					"command(*)",
					"read_file(*)",
					"write_file(*)",
					"read_url(*)",
					"execute_url(*)",
					"download_url(*)",
				},
			}
		} else {
			settings["permissions"] = map[string]any{
				"allow": []string{"mcp(age/*)"},
			}
		}
		settingsBytes, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return Invocation{}, err
		}
		settingsPath := filepath.Join(prep.WorkDir, "agy_settings.json")

		var args []string
		var stdinPayload []byte
		if len(r.cfg.ArgsTemplate) > 0 {
			args = ExpandArgsTemplate(r.cfg.ArgsTemplate, tc, prep)
		} else {
			// Stream prompt on stdin (zero argv size limit; avoids E2BIG on >140 KB prompts).
			msg, err := json.Marshal(map[string]any{
				"event": "user",
				"message": map[string]any{
					"content": prep.PromptText,
				},
			})
			if err != nil {
				return Invocation{}, err
			}
			stdinPayload = append(msg, '\n')

			args = []string{
				"--input-format", "stream-json",
				"--output-format", "stream-json",
				"--disable-slash-commands",
				"--settings", settingsPath,
			}
			if !r.cfg.HostToolsAllowed() {
				args = append(args, "--sandbox")
			}
			if tc.Model != "" {
				args = append(args, "--model", tc.Model)
			}
			if effort, ok := tc.Params["effort"].(string); ok && effort != "" {
				args = append(args, "--effort", effort)
			}
		}

		return Invocation{
			Command: command,
			Args:    args,
			Stdin:   stdinPayload,
			PassEnv: r.cfg.PassEnv,
			ExtraFiles: map[string][]byte{
				filepath.Join(".agents", "mcp_config.json"): workspaceMCPBytes,
				"agy_settings.json":                         settingsBytes,
			},
		}, nil
	})
}
