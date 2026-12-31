package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

const (
	DefaultPromptVersion    = "age-runner-v1"
	DefaultMaxStateBytes    = 32768
	DefaultNotebookMaxBytes = 4096
	DefaultTurnTimeout      = 120 * time.Second
	DefaultRetries          = 2
	DefaultCheckpointEvery  = 100
)

// Duration parses Go duration strings (e.g. "90s", "2m") in YAML.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a string, got %v", value.Kind)
	}
	parsed, err := time.ParseDuration(value.Value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value.Value, err)
	}
	*d = Duration(parsed)
	return nil
}

func (d Duration) Duration() time.Duration { return time.Duration(d) }

// ABIMap decodes a YAML mapping strictly into map[string]abi.Value, rejecting floats.
type ABIMap map[string]abi.Value

func (m *ABIMap) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		*m = map[string]abi.Value{}
		return nil
	}
	v, err := yamlNodeToABIValue(node, 0)
	if err != nil {
		return err
	}
	if v.Kind != abi.ValMap {
		return fmt.Errorf("config must be a mapping/object, got %s", v.Kind)
	}
	if err := v.Validate(); err != nil {
		return err
	}
	*m = v.Map
	return nil
}

func yamlNodeToABIValue(node *yaml.Node, depth int) (abi.Value, error) {
	if depth > abi.MaxDepth {
		return abi.Value{}, fmt.Errorf("abi: value nested deeper than %d", abi.MaxDepth)
	}
	if node == nil {
		return abi.Null(), nil
	}
	switch node.Kind {
	case yaml.AliasNode:
		return yamlNodeToABIValue(node.Alias, depth+1)
	case yaml.DocumentNode:
		if len(node.Content) == 0 {
			return abi.Null(), nil
		}
		return yamlNodeToABIValue(node.Content[0], depth)
	case yaml.ScalarNode:
		tag := node.ShortTag()
		switch tag {
		case "!!null":
			return abi.Null(), nil
		case "!!bool":
			var b bool
			if err := node.Decode(&b); err != nil {
				return abi.Value{}, err
			}
			return abi.Bool(b), nil
		case "!!int":
			i, err := strconv.ParseInt(node.Value, 0, 64)
			if err != nil {
				return abi.Value{}, fmt.Errorf("abi: integer %q does not fit in int64", node.Value)
			}
			return abi.Int(i), nil
		case "!!float":
			return abi.Value{}, fmt.Errorf("%w: %s", abi.ErrFloat, node.Value)
		case "!!str":
			return abi.Str(node.Value), nil
		default:
			return abi.Value{}, fmt.Errorf("abi: unsupported YAML scalar tag %q (%q)", tag, node.Value)
		}
	case yaml.SequenceNode:
		list := make([]abi.Value, len(node.Content))
		for i, c := range node.Content {
			v, err := yamlNodeToABIValue(c, depth+1)
			if err != nil {
				return abi.Value{}, err
			}
			list[i] = v
		}
		return abi.List(list...), nil
	case yaml.MappingNode:
		out := make(map[string]abi.Value, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			kNode, vNode := node.Content[i], node.Content[i+1]
			if kNode.Kind != yaml.ScalarNode || kNode.ShortTag() != "!!str" {
				return abi.Value{}, fmt.Errorf("abi: config keys must be strings, got %q", kNode.Value)
			}
			if _, dup := out[kNode.Value]; dup {
				return abi.Value{}, fmt.Errorf("abi: duplicate config key %q", kNode.Value)
			}
			v, err := yamlNodeToABIValue(vNode, depth+1)
			if err != nil {
				return abi.Value{}, err
			}
			out[kNode.Value] = v
		}
		return abi.Map(out), nil
	default:
		return abi.Value{}, fmt.Errorf("abi: unsupported YAML node kind %v", node.Kind)
	}
}

// ParseConfigJSON parses a JSON object strictly as map[string]abi.Value (rejecting floats).
func ParseConfigJSON(data []byte) (map[string]abi.Value, error) {
	var v abi.Value
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, fmt.Errorf("invalid config JSON: %w", err)
	}
	if v.Kind != abi.ValMap {
		return nil, fmt.Errorf("config JSON must be an object, got %s", v.Kind)
	}
	if err := v.Validate(); err != nil {
		return nil, err
	}
	return v.Map, nil
}

// WorldConfig is the declarative v0.3.6 world.yaml schema.
type WorldConfig struct {
	Version          int                      `yaml:"version"`
	Cartridge        string                   `yaml:"cartridge"`
	Save             string                   `yaml:"save"`
	Seed             *uint64                  `yaml:"seed"`
	Config           ABIMap                   `yaml:"config"`
	AuditMode        string                   `yaml:"audit_mode"`
	RecordViews      bool                     `yaml:"record_views"`
	RequireRationale bool                     `yaml:"require_rationale"`
	CheckpointEvery  *uint64                  `yaml:"checkpoint_every"`
	ActionTimeout    Duration                 `yaml:"action_timeout"`
	HTTPAddr         string                   `yaml:"http_addr"`
	MCPHTTPAddr      string                   `yaml:"mcp_http_addr"`
	Stop             StopConfig               `yaml:"stop"`
	Prompt           PromptConfig             `yaml:"prompt"`
	Pricing          map[string]PricingConfig `yaml:"pricing"`
	Backends         map[string]BackendConfig `yaml:"backends"`
	Seats            map[string]SeatConfig    `yaml:"seats"`
	NewActors        map[string]SeatConfig    `yaml:"new_actors"`
	OnFailure        OnFailureConfig          `yaml:"on_failure"`

	// BaseDir is the directory of the YAML file (used to resolve relative paths).
	BaseDir string `yaml:"-"`
	// HasConfig records whether the YAML explicitly contained a `config:` key.
	HasConfig bool `yaml:"-"`
}

type StopConfig struct {
	MaxSteps   uint64  `yaml:"max_steps"`
	MaxTime    uint64  `yaml:"max_time"`
	MaxCostUSD float64 `yaml:"max_cost_usd"`
}

type PromptConfig struct {
	Version          string `yaml:"version"`
	MaxStateBytes    int    `yaml:"max_state_bytes"`
	NotebookMaxBytes int    `yaml:"notebook_max_bytes"`
}

// PricingConfig specifies USD per 1M tokens.
type PricingConfig struct {
	Input       float64 `yaml:"input"`
	CachedInput float64 `yaml:"cached_input"`
	CacheWrite  float64 `yaml:"cache_write"`
	Output      float64 `yaml:"output"`
}

type BackendConfig struct {
	Kind           string   `yaml:"kind"`
	BaseURL        string   `yaml:"base_url"`
	APIKeyEnv      string   `yaml:"api_key_env"`
	MaxConcurrent  int      `yaml:"max_concurrent"`
	ToolMode       string   `yaml:"tool_mode"`
	ModelIDPrefix  string   `yaml:"model_id_prefix"`
	AllowHostTools *bool    `yaml:"allow_host_tools"`
	PassEnv        []string `yaml:"pass_env"`
	Command        string   `yaml:"command"`
	ArgsTemplate   []string `yaml:"args_template"`
}

func (b BackendConfig) HostToolsAllowed() bool {
	return b.AllowHostTools != nil && *b.AllowHostTools
}

type SeatConfig struct {
	Role        string         `yaml:"role"`
	Backend     string         `yaml:"backend"`
	Model       string         `yaml:"model"`
	TurnTimeout Duration       `yaml:"turn_timeout"`
	Params      map[string]any `yaml:"params"`
	ActWhen     string         `yaml:"act_when"`
}

type OnFailureConfig struct {
	Retries *int   `yaml:"retries"`
	Then    string `yaml:"then"`
	IfStuck string `yaml:"if_stuck"`
}

func (o OnFailureConfig) MaxRetries() int {
	if o.Retries == nil {
		return DefaultRetries
	}
	return *o.Retries
}

// LoadConfig reads and strictly validates a world.yaml file, resolving relative
// paths against the YAML file's directory.
func LoadConfig(path string) (*WorldConfig, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, err
	}
	return ParseConfig(data, filepath.Dir(absPath))
}

// ParseConfig strictly parses world.yaml bytes with KnownFields(true) and
// resolves relative paths against baseDir.
func ParseConfig(data []byte, baseDir string) (*WorldConfig, error) {
	// Detect whether top-level `config` key is explicitly present in YAML.
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("yaml parse error: %w", err)
	}
	hasConfig := false
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 && root.Content[0].Kind == yaml.MappingNode {
		m := root.Content[0]
		for i := 0; i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == "config" {
				hasConfig = true
				break
			}
		}
	}

	var cfg WorldConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("world YAML file is empty")
		}
		return nil, fmt.Errorf("invalid world YAML: %w", err)
	}
	// Reject trailing YAML documents.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("world YAML must contain exactly one document")
	}

	cfg.BaseDir = baseDir
	cfg.HasConfig = hasConfig
	applyDefaults(&cfg)
	resolveRelativePaths(&cfg, baseDir)
	if err := validateSchema(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func applyDefaults(cfg *WorldConfig) {
	if cfg.AuditMode == "" {
		cfg.AuditMode = string(store.AuditZstd)
	}
	if cfg.CheckpointEvery == nil {
		v := uint64(DefaultCheckpointEvery)
		cfg.CheckpointEvery = &v
	}
	if cfg.ActionTimeout == 0 {
		cfg.ActionTimeout = Duration(host.DefaultActionTimeout)
	}
	if cfg.Prompt.Version == "" {
		cfg.Prompt.Version = DefaultPromptVersion
	}
	if cfg.Prompt.MaxStateBytes == 0 {
		cfg.Prompt.MaxStateBytes = DefaultMaxStateBytes
	}
	if cfg.Prompt.NotebookMaxBytes == 0 {
		cfg.Prompt.NotebookMaxBytes = DefaultNotebookMaxBytes
	}
	if cfg.OnFailure.Then == "" {
		cfg.OnFailure.Then = "default_action"
	}
	if cfg.OnFailure.IfStuck == "" {
		cfg.OnFailure.IfStuck = "pause"
	}
	for name, b := range cfg.Backends {
		if b.Kind == "openai-compat" && b.ToolMode == "" {
			b.ToolMode = "native"
		}
		// Anthropic's own endpoint always needs a key; a proxy at base_url may not.
		if b.Kind == "anthropic" && b.BaseURL == "" && b.APIKeyEnv == "" {
			b.APIKeyEnv = "ANTHROPIC_API_KEY"
		}
		cfg.Backends[name] = b
	}
	for id, s := range cfg.Seats {
		if s.ActWhen == "" {
			if s.Backend == "external" {
				s.ActWhen = "manual"
			} else {
				s.ActWhen = "awaited"
			}
		}
		if s.TurnTimeout == 0 && s.Backend != "external" {
			s.TurnTimeout = Duration(DefaultTurnTimeout)
		}
		cfg.Seats[id] = s
	}
	for role, s := range cfg.NewActors {
		if s.ActWhen == "" {
			if s.Backend == "external" {
				s.ActWhen = "manual"
			} else {
				s.ActWhen = "awaited"
			}
		}
		if s.TurnTimeout == 0 && s.Backend != "external" {
			s.TurnTimeout = Duration(DefaultTurnTimeout)
		}
		cfg.NewActors[role] = s
	}
}

func resolveRelativePaths(cfg *WorldConfig, baseDir string) {
	if baseDir == "" {
		return
	}
	if cfg.Cartridge != "" && !filepath.IsAbs(cfg.Cartridge) {
		cfg.Cartridge = filepath.Join(baseDir, cfg.Cartridge)
	}
	if cfg.Save != "" && !filepath.IsAbs(cfg.Save) {
		cfg.Save = filepath.Join(baseDir, cfg.Save)
	}
}

func validateSchema(cfg *WorldConfig) error {
	if cfg.Version != 1 {
		return fmt.Errorf("world YAML version must be 1, got %d", cfg.Version)
	}
	if !store.AuditMode(cfg.AuditMode).Valid() {
		return fmt.Errorf("audit_mode must be zstd, full, or off, got %q", cfg.AuditMode)
	}
	if cfg.ActionTimeout.Duration() <= 0 {
		return fmt.Errorf("action_timeout must be positive, got %s", cfg.ActionTimeout.Duration())
	}
	if cfg.Stop.MaxCostUSD < 0 {
		return fmt.Errorf("stop.max_cost_usd must be non-negative")
	}
	if cfg.Prompt.MaxStateBytes <= 0 {
		return fmt.Errorf("prompt.max_state_bytes must be positive")
	}
	if cfg.Prompt.NotebookMaxBytes <= 0 {
		return fmt.Errorf("prompt.notebook_max_bytes must be positive")
	}
	if cfg.OnFailure.Retries != nil && *cfg.OnFailure.Retries < 0 {
		return fmt.Errorf("on_failure.retries must be non-negative")
	}
	switch cfg.OnFailure.Then {
	case "default_action", "pause", "abort":
	default:
		return fmt.Errorf("on_failure.then must be default_action, pause, or abort, got %q", cfg.OnFailure.Then)
	}
	switch cfg.OnFailure.IfStuck {
	case "pause", "abort":
	default:
		return fmt.Errorf("on_failure.if_stuck must be pause or abort, got %q", cfg.OnFailure.IfStuck)
	}

	for name, b := range cfg.Backends {
		if b.Kind == "" {
			return fmt.Errorf("backend %q: kind is required", name)
		}
		if b.MaxConcurrent < 0 {
			return fmt.Errorf("backend %q: max_concurrent must be non-negative", name)
		}
		if !HasBackend(b.Kind) {
			return fmt.Errorf("backend %q: unknown kind %q", name, b.Kind)
		}
		if b.Kind == "openai-compat" {
			if b.BaseURL == "" {
				return fmt.Errorf("backend %q (openai-compat): base_url is required", name)
			}
			if b.ToolMode != "native" && b.ToolMode != "json_fallback" {
				return fmt.Errorf("backend %q: tool_mode must be native or json_fallback, got %q", name, b.ToolMode)
			}
		}
		if b.Kind == "harness:cmd" && b.Command == "" {
			return fmt.Errorf("backend %q (harness:cmd): command is required", name)
		}
	}

	checkSeat := func(label string, s SeatConfig, requireRole bool) error {
		if requireRole && s.Role == "" {
			return fmt.Errorf("%s: role is required", label)
		}
		if s.Backend == "" {
			return fmt.Errorf("%s: backend is required", label)
		}
		if s.Backend == "external" {
			if s.TurnTimeout.Duration() < 0 {
				return fmt.Errorf("%s: turn_timeout must be non-negative", label)
			}
		} else if s.TurnTimeout.Duration() <= 0 {
			return fmt.Errorf("%s: turn_timeout must be positive", label)
		}
		switch s.ActWhen {
		case "awaited", "on_event", "manual":
		default:
			return fmt.Errorf("%s: act_when must be awaited, on_event, or manual, got %q", label, s.ActWhen)
		}
		if s.Backend == "external" || strings.HasPrefix(s.Backend, "bot:") {
			if strings.HasPrefix(s.Backend, "bot:") && strings.TrimPrefix(s.Backend, "bot:") == "" {
				return fmt.Errorf("%s: bot backend needs a bot name (bot:<name>)", label)
			}
			return nil
		}
		b, ok := cfg.Backends[s.Backend]
		if !ok {
			return fmt.Errorf("%s: unknown backend %q", label, s.Backend)
		}
		if (b.Kind == "openai-compat" || b.Kind == "gemini" || b.Kind == "anthropic" || b.Kind == "harness:claude") && s.Model == "" {
			return fmt.Errorf("%s: model is required for backend %q (%s)", label, s.Backend, b.Kind)
		}
		return nil
	}

	for id, s := range cfg.Seats {
		if err := checkSeat("seat "+id, s, true); err != nil {
			return err
		}
	}
	for role, s := range cfg.NewActors {
		if err := checkSeat("new_actors."+role, s, false); err != nil {
			return err
		}
	}
	return nil
}

// ApplyOverridePlayerRunners replaces all non-external player seats (never
// clobbering external or dm seats) with bot:<name>, validating the bot exists.
func ApplyOverridePlayerRunners(cfg *WorldConfig, override string, validBots []string) error {
	if override == "" {
		return nil
	}
	botName, ok := strings.CutPrefix(override, "bot:")
	if !ok || botName == "" {
		return fmt.Errorf("--override-player-runners must be bot:<name>, got %q", override)
	}
	if !slices.Contains(validBots, botName) {
		return fmt.Errorf("--override-player-runners: cartridge has no bot %q (available: %v)", botName, validBots)
	}
	for id, s := range cfg.Seats {
		if s.Backend == "external" || s.Role == host.RoleDM {
			continue
		}
		s.Backend = override
		s.Model = ""
		s.Params = nil
		cfg.Seats[id] = s
	}
	return nil
}

// ValidateOptions tunes `age run --validate`.
type ValidateOptions struct {
	SkipProbe             bool
	OverridePlayerRunners string
	ProbeTimeout          time.Duration
}

// ValidateReport summarizes what `age run --validate` checked.
type ValidateReport struct {
	CartridgeName    string
	CartridgeVersion string
	SeatsChecked     int
	BackendsChecked  int
	EndpointsProbed  int
}

// ValidateBackends checks referenced backends' env vars, CLI binaries, and
// endpoint reachability (unless opts.SkipProbe is true) without burning tokens.
// Called by both `age run --validate` and the startup preflight of `age run <world.yaml>`.
func ValidateBackends(ctx context.Context, cfg *WorldConfig, opts ValidateOptions) (backendsChecked, endpointsProbed int, err error) {
	usedBackends := map[string]bool{}
	for _, s := range cfg.Seats {
		if s.Backend != "external" && !strings.HasPrefix(s.Backend, "bot:") {
			usedBackends[s.Backend] = true
		}
	}
	for _, s := range cfg.NewActors {
		if s.Backend != "external" && !strings.HasPrefix(s.Backend, "bot:") {
			usedBackends[s.Backend] = true
		}
	}

	probeTimeout := opts.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = 5 * time.Second
	}

	for name := range usedBackends {
		b := cfg.Backends[name]
		if b.APIKeyEnv != "" && os.Getenv(b.APIKeyEnv) == "" {
			return 0, 0, fmt.Errorf("backend %q: environment variable %s is not set", name, b.APIKeyEnv)
		}
		switch b.Kind {
		case "harness:agy", "harness:claude":
			bin := b.Command
			if bin == "" {
				bin = strings.TrimPrefix(b.Kind, "harness:")
			}
			if _, err := exec.LookPath(bin); err != nil {
				return 0, 0, fmt.Errorf("backend %q (%s): CLI binary %q not found on PATH: %w", name, b.Kind, bin, err)
			}
		case "harness:cmd":
			if _, err := exec.LookPath(b.Command); err != nil {
				return 0, 0, fmt.Errorf("backend %q (%s): command %q not found on PATH: %w", name, b.Kind, b.Command, err)
			}
		case "openai-compat":
			if !opts.SkipProbe {
				if err := probeEndpoint(ctx, b.BaseURL, probeTimeout); err != nil {
					return 0, 0, fmt.Errorf("backend %q: endpoint %s unreachable: %w", name, b.BaseURL, err)
				}
				endpointsProbed++
			}
		case "gemini", "anthropic":
			if !opts.SkipProbe && b.BaseURL != "" {
				if err := probeEndpoint(ctx, b.BaseURL, probeTimeout); err != nil {
					return 0, 0, fmt.Errorf("backend %q: endpoint %s unreachable: %w", name, b.BaseURL, err)
				}
				endpointsProbed++
			}
		}
	}
	return len(usedBackends), endpointsProbed, nil
}

// Validate checks a WorldConfig end-to-end without starting a run or burning any tokens:
// cartridge load, bot names, required env vars, CLI binaries, and endpoint reachability.
func Validate(ctx context.Context, cfg *WorldConfig, opts ValidateOptions) (*ValidateReport, error) {
	if err := validateSchema(cfg); err != nil {
		return nil, err
	}
	if cfg.Cartridge == "" {
		return nil, errors.New("cartridge path is required")
	}
	cart, err := starlark.LoadDir(cfg.Cartridge, cfg.Config)
	if err != nil {
		return nil, fmt.Errorf("cartridge load failed: %w", err)
	}
	manifest := cart.Runtime.Manifest()
	if opts.OverridePlayerRunners != "" {
		if err := ApplyOverridePlayerRunners(cfg, opts.OverridePlayerRunners, manifest.Bots); err != nil {
			return nil, err
		}
	}

	checkBot := func(label string, s SeatConfig) error {
		if botName, ok := strings.CutPrefix(s.Backend, "bot:"); ok {
			if !slices.Contains(manifest.Bots, botName) {
				return fmt.Errorf("%s: cartridge %q has no bot %q (available: %v)", label, manifest.Name, botName, manifest.Bots)
			}
		}
		return nil
	}
	for id, s := range cfg.Seats {
		if err := checkBot("seat "+id, s); err != nil {
			return nil, err
		}
	}
	for role, s := range cfg.NewActors {
		if err := checkBot("new_actors."+role, s); err != nil {
			return nil, err
		}
	}

	backendsChecked, probed, err := ValidateBackends(ctx, cfg, opts)
	if err != nil {
		return nil, err
	}

	return &ValidateReport{
		CartridgeName:    manifest.Name,
		CartridgeVersion: manifest.Version,
		SeatsChecked:     len(cfg.Seats),
		BackendsChecked:  backendsChecked,
		EndpointsProbed:  probed,
	}, nil
}

// probeEndpoint performs a lightweight 0-token reachability check (GET /models or base URL).
// Any HTTP response proves the server is reachable; only network/timeout errors fail.
func probeEndpoint(ctx context.Context, baseURL string, timeout time.Duration) error {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	target := strings.TrimRight(baseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	return nil
}

// EstimateCostMicroUSD calculates estimated cost in micro-USD (1 USD = 1_000_000 microUSD).
// Returns nil (stored as SQL NULL) when the model is not found in pricing—NEVER 0 for unpriced models.
func EstimateCostMicroUSD(pricing map[string]PricingConfig, requestedModel, respondingModel string, promptTokens, cachedTokens, cacheWriteTokens, completionTokens int64) *int64 {
	if len(pricing) == 0 {
		return nil
	}
	p, ok := lookupPricing(pricing, requestedModel, respondingModel)
	if !ok {
		return nil
	}
	uncached := promptTokens - cachedTokens
	if uncached < 0 {
		uncached = 0
	}
	// Pricing is in USD per 1,000,000 tokens == micro-USD per 1 token.
	total := float64(uncached)*p.Input +
		float64(cachedTokens)*p.CachedInput +
		float64(cacheWriteTokens)*p.CacheWrite +
		float64(completionTokens)*p.Output
	v := int64(math.Round(total))
	return &v
}

func lookupPricing(pricing map[string]PricingConfig, requestedModel, respondingModel string) (PricingConfig, bool) {
	candidates := []string{requestedModel, respondingModel}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if p, ok := pricing[c]; ok {
			return p, true
		}
		// Try stripping provider prefix (e.g. "ollama/qwen3:32b" -> "qwen3:32b").
		if _, stripped, ok := strings.Cut(c, "/"); ok {
			if p, ok := pricing[stripped]; ok {
				return p, true
			}
		}
	}
	return PricingConfig{}, false
}
