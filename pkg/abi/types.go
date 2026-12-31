package abi

type RelationDelta struct {
	FromID  string           `json:"from_id"`
	RelType string           `json:"rel_type"`
	ToID    string           `json:"to_id"`
	Meta    map[string]Value `json:"meta,omitempty"`
}

type ScheduledEvent struct {
	EventID        string           `json:"event_id"`
	DueTime        uint64           `json:"due_time"`
	ScheduledSeq   uint64           `json:"scheduled_seq"` // Engine-assigned tie-breaker
	HookName       string           `json:"hook_name"`
	TargetEntityID string           `json:"target_entity_id,omitempty"`
	CausedBy       []string         `json:"caused_by,omitempty"` // chronicle event IDs, multi-parent
	Payload        map[string]Value `json:"payload,omitempty"`
}

type ActorRecord struct {
	ActorID  string `json:"actor_id"`
	Role     string `json:"role"`
	EntityID string `json:"entity_id,omitempty"`
	Active   bool   `json:"active"`
}

type Entity struct {
	ID        string           `json:"id"`
	Kind      string           `json:"kind"`
	OwnerRole string           `json:"owner_role"`
	Tags      []string         `json:"tags"` // always canonically sorted
	Props     map[string]Value `json:"props"`
}

type Relation struct {
	FromID  string           `json:"from_id"`
	RelType string           `json:"rel_type"`
	ToID    string           `json:"to_id"`
	Meta    map[string]Value `json:"meta,omitempty"`
}

type Mutation struct {
	// Supported Op values:
	//   Entity:   "create", "delete", "set_prop", "del_prop", "add",
	//             "add_tag", "del_tag", "set_owner"
	//   Relation: "link", "unlink", "set_rel_meta"
	//   Actor:    "spawn_actor", "retire_actor"
	//   Schedule: "schedule_event", "cancel_event"
	Op        string          `json:"op"`
	EntityID  string          `json:"entity_id,omitempty"`
	Kind      string          `json:"kind,omitempty"`       // for "create"
	OwnerRole string          `json:"owner_role,omitempty"` // for "create", "set_owner"
	Tag       string          `json:"tag,omitempty"`        // for "add_tag", "del_tag"
	Path      string          `json:"path,omitempty"`       // dot-separated prop path
	Value     Value           `json:"value,omitempty"`      // strict typed Value
	AddDelta  int64           `json:"add_delta,omitempty"`  // for "add"
	Relation  *RelationDelta  `json:"relation,omitempty"`   // for "link", "unlink", "set_rel_meta"
	Actor     *ActorRecord    `json:"actor,omitempty"`      // for "spawn_actor", "retire_actor"
	Scheduled *ScheduledEvent `json:"scheduled,omitempty"`  // for "schedule_event", "cancel_event"
	LockKey   string          `json:"lock_key,omitempty"`   // optional logical contention key (M5)
}

type Event struct {
	EventID    string           `json:"event_id"` // deterministic ID (ctx.next_event_id or engine-assigned)
	Type       string           `json:"type"`
	Visibility []string         `json:"visibility"`          // e.g. ["public"], ["role:dm"], ["actor:p1"]
	Salience   int64            `json:"salience,omitempty"`  // 0..100 narrative weight (0=debug, 25=routine, 50=notable, 75=turning point, 100=climax)
	CausedBy   []string         `json:"caused_by,omitempty"` // multi-parent causal DAG
	Payload    map[string]Value `json:"payload"`             // lens-safe summary only; never raw mutations
}

type ControlInput struct {
	ControlID string           `json:"control_id"`
	Kind      string           `json:"kind"` // "force_advance_step", "advance", "connect", "disconnect"
	ActorID   string           `json:"actor_id,omitempty"`
	Payload   map[string]Value `json:"payload,omitempty"`
}

type ActionRequest struct {
	RequestID string           `json:"request_id"` // REQUIRED idempotency key per actor
	BasisStep uint64           `json:"basis_step"` // step observed when deciding
	ActorID   string           `json:"actor_id"`   // ALWAYS set by transport from auth token
	Role      string           `json:"role"`       // ALWAYS set by transport from auth token
	Verb      string           `json:"verb"`
	Args      map[string]Value `json:"args"`
	Rationale string           `json:"rationale,omitempty"` // Private confessional; NEVER hashed or passed to rules
	ModelID   string           `json:"model_id,omitempty"`  // Server/runner-tagged provenance (e.g. "bot:greedy"); NEVER hashed or passed to rules
	// Note: No client-supplied Priority field. Ordering/priority comes strictly from ArbitrateIntents.
}

type CandidateBatch struct {
	BatchID   string           `json:"batch_id"` // RequestID for verbs, or "hook:<name>" for hooks
	Source    string           `json:"source"`   // "verb", "hook", or "scheduled"
	ActorID   string           `json:"actor_id,omitempty"`
	Verb      string           `json:"verb,omitempty"`
	Priority  int              `json:"priority"` // Assigned strictly by ArbitrateIntents order
	Mutations []Mutation       `json:"mutations"`
	Events    []Event          `json:"events"`
	Meta      map[string]Value `json:"meta,omitempty"`
}

type Conflict struct {
	ConflictKey string   `json:"conflict_key"` // e.g., "entity:region_1/ore" or "lock:claim_14"
	Kind        string   `json:"kind"`         // "write_write", "delete_modify", "lock_contention"
	BatchIDs    []string `json:"batch_ids"`
}

type GateStatus string

const (
	GateWait  GateStatus = "wait"  // Wait for awaited actors to submit
	GateRun   GateStatus = "run"   // Ready to execute step now
	GateJump  GateStatus = "jump"  // Advance time directly to next due_time in Scheduled Event Queue
	GateEnded GateStatus = "ended" // Simulation/match finished cleanly
)

// Execution modes of GateDecision.ExecMode. They govern how the chosen requests
// execute, not whether several actors were awaited together.
const (
	ExecSequential   = "sequential"
	ExecSimultaneous = "simultaneous"
)

type AwaitedActor struct {
	ActorID      string   `json:"actor_id"`
	AllowedVerbs []string `json:"allowed_verbs"` // Enforced strictly by engine
}

type GateDecision struct {
	Status        GateStatus     `json:"status"`
	StepKind      string         `json:"step_kind"`                 // e.g. "turn", "replacement", "dm", "scheduled"
	ExecMode      string         `json:"exec_mode,omitempty"`       // "sequential" or "simultaneous"; "" means CartridgeManifest.ExecMode
	TimeDelta     uint64         `json:"time_delta"`                // Game time added if Status == GateRun (0 for replacement/DM)
	AwaitedActors []AwaitedActor `json:"awaited_actors"`            // Actors currently permitted/required to submit
	RunRequestIDs []string       `json:"run_request_ids,omitempty"` // Explicit subset of pending RequestIDs to execute in this step; others stay pending
	EndReason     string         `json:"end_reason,omitempty"`
}

type DirtySet struct {
	EntityIDs    []string // Canonically sorted entity IDs created, modified, or deleted
	RelationKeys []string // Canonically sorted affected relation keys
	ActorIDs     []string // Canonically sorted affected actor IDs
}

type StateSnapshot struct {
	Step            uint64           `json:"step"`
	Time            uint64           `json:"time"`
	StepKind        string           `json:"step_kind"`
	Status          GateStatus       `json:"status"`
	Entities        []Entity         `json:"entities"`
	Relations       []Relation       `json:"relations"`
	Actors          []ActorRecord    `json:"actors,omitempty"`
	ScheduledEvents []ScheduledEvent `json:"scheduled_events,omitempty"`
	Affordances     []Affordance     `json:"affordances,omitempty"`
}

type StalenessPolicy string

const (
	StalenessMatchPrompt StalenessPolicy = "match_prompt" // BasisStep >= actor's current prompt_step (preserved across TimeDelta==0 steps unless allowed_verbs change)
	StalenessRevalidate  StalenessPolicy = "revalidate"   // Accept regardless of BasisStep; re-check CanUse
)

type ParamSpec struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"` // "int", "string", "bool", "enum", "dynamic_enum"
	Description  string   `json:"description"`
	Required     bool     `json:"required"`
	Min          *int64   `json:"min,omitempty"`
	Max          *int64   `json:"max,omitempty"`
	Enum         []string `json:"enum,omitempty"`
	ResolverName string   `json:"resolver_name,omitempty"`
}

type VerbSpec struct {
	Name            string          `json:"name"`
	Roles           []string        `json:"roles"`
	Description     string          `json:"description"`
	StalenessPolicy StalenessPolicy `json:"staleness_policy"` // default: "match_prompt"
	Params          []ParamSpec     `json:"params"`
}

type Affordance struct {
	Verb         string              `json:"verb"`
	DynamicEnums map[string][]string `json:"dynamic_enums,omitempty"`
}
