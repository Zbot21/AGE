package runner

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

// TurnOutcomeKind classifies the result of one runner turn invocation.
type TurnOutcomeKind string

const (
	OutcomeActed      TurnOutcomeKind = "acted"      // action submitted (pending, committed, or fizzled)
	OutcomeRefusal    TurnOutcomeKind = "refusal"    // model safety refusal: record and skip retries
	OutcomeValidation TurnOutcomeKind = "validation" // prose-only, malformed output, or rejected action: retryable
	OutcomeTransport  TurnOutcomeKind = "transport"  // network/HTTP/subprocess failure: retryable
	OutcomeTimeout    TurnOutcomeKind = "timeout"    // turn_timeout exceeded
	OutcomeEnded      TurnOutcomeKind = "ended"      // run ended while acting
	OutcomeCanceled   TurnOutcomeKind = "canceled"   // seat retired or run stopping
)

// CallMetrics records per-call usage and latency for one API or harness call.
type CallMetrics struct {
	RespondingModel  string
	PromptTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	CompletionTokens int64
	// UsageKnown reports whether token counts were genuinely reported by the
	// provider/harness. When false, estimated_cost_microusd is stored as NULL
	// even if the model has an entry in pricing (never disguised as 0).
	UsageKnown bool
	LatencyMs  int64
	ErrorKind  string
}

// TurnResult is returned by Runner.RunTurn.
type TurnResult struct {
	Outcome        TurnOutcomeKind
	ErrorKind      string
	ErrorDetail    string
	RetryAfter     time.Duration // honored on rate-limit / transient retries (e.g. HTTP Retry-After)
	NotebookUpdate *string
	ActionStatus   string
	ResolvedStep   uint64
	Calls          []CallMetrics
}

// TurnContext contains everything a Runner needs to execute a single turn for one seat.
type TurnContext struct {
	ActorID          string
	Role             string
	BasisStep        uint64
	LaunchNonce      string
	Attempt          int
	RequestID        string
	MCPURL           string
	BearerToken      string
	Model            string
	CanonicalModel   string
	Params           map[string]any
	TurnTimeout      time.Duration
	ActionTimeout    time.Duration
	Rules            string
	State            abi.StateSnapshot
	StateJSON        string
	StateTruncated   bool
	Chronicle        []store.ActorEvent
	Affordances      []abi.Affordance
	Notebook         string
	NotebookMaxBytes int
	RequireRationale bool
	PromptVersion    string
	PrevError        string
	WorkDir          string
	KeepWorkDirs     bool
	MCP             *MCPClient
	CheckSeatStatus func() (host.SeatStatus, error)
	// AcquireSlot acquires one concurrency permit from the backend's max_concurrent
	// semaphore. Wait time is excluded from TurnTimeout, and callers release the
	// permit BEFORE blocking on peer seats in Host.Act so max_concurrent=1 never
	// deadlocks simultaneous turns.
	AcquireSlot func(ctx context.Context) (func(), error)
	// ArmSingleActionTurn / DisarmSingleActionTurn enable the host's one-action
	// turn gate for harness invocations so a subprocess can take at most one
	// move while still being given grace time to flush usage and notes.
	ArmSingleActionTurn    func()
	DisarmSingleActionTurn func()
	Log                    io.Writer
}

// Runner executes turns for a configured backend (direct API or CLI harness).
type Runner interface {
	Kind() string
	CanonicalModelID(model string) string
	MemoryMode() string
	RunTurn(ctx context.Context, tc *TurnContext) (TurnResult, error)
	Close() error
}

// FactoryOptions carries run-wide options passed to RunnerFactory.
type FactoryOptions struct {
	KeepWorkDirs bool
	Log          io.Writer
}

// RunnerFactory instantiates a Runner for a backend configuration.
type RunnerFactory func(name string, cfg BackendConfig, opts FactoryOptions) (Runner, error)

var (
	registryMu sync.RWMutex
	registry   = map[string]RunnerFactory{}
)

// RegisterBackend registers a RunnerFactory for a backend kind
// (e.g. "openai-compat", "gemini", "anthropic", "harness:agy", "harness:cmd", "harness:claude").
func RegisterBackend(kind string, factory RunnerFactory) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[kind] = factory
}

// HasBackend reports whether a factory is currently registered for kind.
func HasBackend(kind string) bool {
	registryMu.RLock()
	defer registryMu.RUnlock()
	_, ok := registry[kind]
	return ok
}

// NewRunner creates a Runner for the given backend configuration.
func NewRunner(name string, cfg BackendConfig, opts FactoryOptions) (Runner, error) {
	registryMu.RLock()
	factory, ok := registry[cfg.Kind]
	registryMu.RUnlock()
	if !ok {
		if cfg.Kind == "anthropic" || cfg.Kind == "harness:claude" {
			return nil, fmt.Errorf("backend %q (%s): not implemented yet (Milestone 5.5c)", name, cfg.Kind)
		}
		return nil, fmt.Errorf("backend %q: unknown backend kind %q", name, cfg.Kind)
	}
	return factory(name, cfg, opts)
}

// CanonicalModelID formats the canonical model_id logged on the host.
func CanonicalModelID(prefix, model string) string {
	if prefix == "" {
		return model
	}
	if model == "" {
		return prefix
	}
	if strings.HasSuffix(prefix, "/") || strings.HasSuffix(prefix, ":") {
		return prefix + model
	}
	return prefix + "/" + model
}
