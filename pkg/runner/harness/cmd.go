package harness

import (
	"context"
	"fmt"

	"github.com/Zbot21/AGE/pkg/runner"
)

// CmdRunner implements harness:cmd — the universal escape hatch running a
// user-configured command + args_template inside AGE's anti-cheat harness sandbox.
type CmdRunner struct {
	name    string
	cfg     runner.BackendConfig
	sandbox *Sandbox
}

// NewCmd constructs a harness:cmd runner.
func NewCmd(name string, cfg runner.BackendConfig, _ runner.FactoryOptions) (runner.Runner, error) {
	if cfg.Command == "" {
		return nil, fmt.Errorf("backend %q (harness:cmd): command is required", name)
	}
	return &CmdRunner{
		name:    name,
		cfg:     cfg,
		sandbox: &Sandbox{KillGrace: DefaultKillGrace, WaitDelay: DefaultWaitDelay},
	}, nil
}

func (r *CmdRunner) Kind() string       { return "harness:cmd" }
func (r *CmdRunner) MemoryMode() string { return "notebook" }
func (r *CmdRunner) Close() error       { return nil }

func (r *CmdRunner) CanonicalModelID(model string) string {
	prefix := r.cfg.ModelIDPrefix
	if prefix == "" {
		prefix = "harness:cmd"
	}
	return runner.CanonicalModelID(prefix, model)
}

func (r *CmdRunner) RunTurn(ctx context.Context, tc *runner.TurnContext) (runner.TurnResult, error) {
	return r.sandbox.Run(ctx, tc, func(prep *SeatPrep) (Invocation, error) {
		args := ExpandArgsTemplate(r.cfg.ArgsTemplate, tc, prep)
		return Invocation{
			Command: r.cfg.Command,
			Args:    args,
			PassEnv: r.cfg.PassEnv,
		}, nil
	})
}
