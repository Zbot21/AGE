package harness

import (
	"context"
	"encoding/json"
	"path/filepath"

	"github.com/Zbot21/AGE/pkg/runner"
)

// AgyRunner implements harness:agy — stateless per-turn invocation of the `agy` CLI
// with isolated per-seat Streamable HTTP MCP configuration, host-tool restrictions
// when allow_host_tools is false, rules.md + notebook injected in the turn prompt,
// and optional args_template overrides.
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

		// Write isolated per-seat session settings JSON configuring ONLY AGE's Streamable HTTP MCP
		// endpoint and locking out host tools when allow_host_tools is false.
		settings := map[string]any{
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
		if !r.cfg.HostToolsAllowed() {
			settings["allowHostTools"] = false
			settings["allowedTools"] = []string{"mcp__age__*"}
		}
		settingsBytes, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return Invocation{}, err
		}
		settingsPath := filepath.Join(prep.WorkDir, "agy_settings.json")

		var args []string
		if len(r.cfg.ArgsTemplate) > 0 {
			args = ExpandArgsTemplate(r.cfg.ArgsTemplate, tc, prep)
		} else {
			args = []string{
				"--print",
				"--output-format", "json",
				"--disable-slash-commands",
				"--settings", settingsPath,
			}
			if !r.cfg.HostToolsAllowed() {
				args = append(args, "--sandbox")
			}
			if tc.Model != "" {
				args = append(args, "--model", tc.Model)
			}
			args = append(args, prep.PromptText)
		}

		return Invocation{
			Command: command,
			Args:    args,
			PassEnv: r.cfg.PassEnv,
			ExtraFiles: map[string][]byte{
				"agy_settings.json": settingsBytes,
			},
		}, nil
	})
}
