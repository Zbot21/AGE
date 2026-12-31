package abi

// WorldReadOnly provides O(1) indexed, deterministically sorted read-only access
// to the in-memory WorldGraph or active CoW overlay.
type WorldReadOnly interface {
	Step() uint64
	Time() uint64
	StepKind() string
	GetEntity(id string) (*Entity, bool)
	EntitiesByKind(kind string) []*Entity       // sorted by ID
	EntitiesByTag(tag string) []*Entity         // sorted by ID (O(tagged))
	OutEdges(fromID, relType string) []Relation // sorted by (RelType, ToID)
	InEdges(toID, relType string) []Relation    // sorted by (RelType, FromID)
	Actors() []ActorRecord                      // sorted by ActorID
	ConnectedActors() []string                  // sorted ActorIDs currently attached to transports (M5)
	NextScheduledTime() (uint64, bool)
}

type ExecInput struct {
	Step           uint64           `json:"step"`
	Time           uint64           `json:"time"`
	StepKind       string           `json:"step_kind"`
	Seed           uint64           `json:"seed"` // Stable seed: SHA256(world_seed, step, phase, stable_key) — verbs use actor_id (NOT request_id)
	ActorID        string           `json:"actor_id,omitempty"`
	Role           string           `json:"role,omitempty"`
	Verb           string           `json:"verb,omitempty"`
	Args           map[string]Value `json:"args,omitempty"`
	ScheduledEvent *ScheduledEvent  `json:"scheduled_event,omitempty"` // Populated when firing scheduled events
	World          WorldReadOnly    `json:"-"`
}

type ExecOutput struct {
	Mutations []Mutation       `json:"mutations"`
	Events    []Event          `json:"events"`
	Meta      map[string]Value `json:"meta,omitempty"`  // ExecOutput.Meta; Starlark verbs have no way to set it
	Error     string           `json:"error,omitempty"` // Lens-safe soft rule rejection
}

type ArbitrateInput struct {
	Step     uint64          `json:"step"`
	Time     uint64          `json:"time"`
	StepKind string          `json:"step_kind"`
	Seed     uint64          `json:"seed"`
	Requests []ActionRequest `json:"requests"`
	World    WorldReadOnly   `json:"-"`
}

type ArbitrateOutput struct {
	OrderedRequests []ActionRequest `json:"ordered_requests"` // Index determines priority
	Cancelled       []string        `json:"cancelled_request_ids,omitempty"`
	Events          []Event         `json:"events,omitempty"`
}

type ConflictInput struct {
	Step      uint64           `json:"step"`
	Time      uint64           `json:"time"`
	StepKind  string           `json:"step_kind"`
	Seed      uint64           `json:"seed"`
	Batches   []CandidateBatch `json:"batches"`
	Conflicts []Conflict       `json:"conflicts"`
	World     WorldReadOnly    `json:"-"`
}

type ConflictOutput struct {
	AcceptedBatchIDs []string   `json:"accepted_batch_ids"`
	DroppedBatchIDs  []string   `json:"dropped_batch_ids"`
	Mutations        []Mutation `json:"mutations"`
	Events           []Event    `json:"events"`
}

type BotInput struct {
	Step    uint64        `json:"step"`
	Time    uint64        `json:"time"`
	Seed    uint64        `json:"seed"`
	ActorID string        `json:"actor_id"`
	Role    string        `json:"role"`
	View    StateSnapshot `json:"view"` // Bot sees ONLY its own projected Lens view
}

type Runtime interface {
	Manifest() CartridgeManifest
	ListVerbs(role string) []VerbSpec
	CheckGate(world WorldReadOnly, pending []ActionRequest, controls []ControlInput) (GateDecision, error) // Strictly pure
	CanUse(actorID, role, verb string, world WorldReadOnly) (bool, error)
	ResolveEnum(actorID, role, resolverName string, view StateSnapshot) ([]string, error)
	CallVerb(name string, in ExecInput) (ExecOutput, error)
	CallHook(name string, in ExecInput) (ExecOutput, error)
	CallBot(botName string, in BotInput) (ActionRequest, error)                      // M3: deterministic local bots
	DefaultAction(actorID, role string, world WorldReadOnly) (*ActionRequest, error) // M3: for force_advance_step
	ArbitrateIntents(in ArbitrateInput) (ArbitrateOutput, error)
	ResolveConflicts(in ConflictInput) (ConflictOutput, error) // M5: simultaneous mode
	ValidateInvariants(world WorldReadOnly, dirty DirtySet) (bool, string, error)
	ProjectView(actorID, role string, world WorldReadOnly) (StateSnapshot, error)
}

// IDAllocator is implemented by the World passed to CallVerb, CallHook and
// ResolveConflicts (and by no other World). It backs ctx.alloc_id and ctx.next_event_id with the
// hashed M:engine counters; IDs taken by a rolled-back batch are released.
type IDAllocator interface {
	AllocID(prefix string) string
	NextEventID() string
}

// HookSpec declares one on_step_end hook. An empty StepKinds matches every step.
type HookSpec struct {
	Name      string   `json:"name"`
	StepKinds []string `json:"step_kinds,omitempty"`
}

// CartridgeManifest is the static declaration of a cartridge.
type CartridgeManifest struct {
	Name           string     `json:"name"`
	Version        string     `json:"version"`
	EntityKinds    []string   `json:"entity_kinds,omitempty"` // legal entity kinds; empty disables the check
	Hooks          []string   `json:"hooks,omitempty"`        // hooks that scheduled events may name
	OnStepEnd      []HookSpec `json:"on_step_end,omitempty"`  // run in this exact order
	InitHook       string     `json:"init_hook,omitempty"`    // builds the world at step 0
	MigrateHook    string     `json:"migrate_hook,omitempty"` // on_migrate, run when a run is upgraded to this cartridge
	Bots           []string   `json:"bots,omitempty"`         // names CallBot accepts
	ReplacePending bool       `json:"replace_pending,omitempty"`
	ExecMode       string     `json:"exec_mode,omitempty"`       // of steps whose GateDecision names none; empty means "sequential"
	ConflictPolicy string     `json:"conflict_policy,omitempty"` // of simultaneous steps: "builtin:first_wins" (also if empty), "builtin:reject_all" or "script:<fn_name>"
}
