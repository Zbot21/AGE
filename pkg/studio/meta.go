package studio

import (
	"net/http"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/archive"
)

const (
	maxActors  = 1000
	readsMost  = 200 // of an action
	maxSpans   = 200
	maxBuckets = 5000

	// Asking the gate how a run ended takes the whole last state. In a larger world
	// than this it is left for a request of its own, so that the page is there at once.
	smallWorld = 5000
)

type (
	metaAnswer struct {
		RunID       string             `json:"run_id"`
		ParentRunID *string            `json:"parent_run_id"`
		ForkStep    *uint64            `json:"fork_step"`
		ForkNote    *string            `json:"fork_note"`
		CreatedAt   string             `json:"created_at"`
		WorldSeed   uint64             `json:"world_seed,string"` // JavaScript would round a number
		Cartridge   cartridgeRef       `json:"cartridge"`         // as of the last step
		Cartridges  []cartridgeRef     `json:"cartridge_versions"`
		Outcome     outcome            `json:"outcome"`
		FirstStep   uint64             `json:"first_step"`
		LastStep    uint64             `json:"last_step"`
		FirstTime   uint64             `json:"first_time"`
		LastTime    uint64             `json:"last_time"`
		Actors      []actor            `json:"actors"`
		ActorsTotal int                `json:"actors_total"`
		Telemetry   *archive.Telemetry `json:"runner_telemetry"` // null if no runner noted any
		Follow      bool               `json:"follow"`
		DMControls  bool               `json:"dm_controls"`
		Compare     bool               `json:"compare"`
		Viewport    *plugin            `json:"viewport"`
	}
	cartridgeRef struct {
		FromStep uint64 `json:"from_step"`
		Name     string `json:"name"`
		Version  string `json:"version"`
		Hash     string `json:"cartridge_hash"`
	}
	outcome struct {
		Source  string `json:"source"` // "game_end" or "gate"
		Status  string `json:"status"` // of the gate; empty if it is not known
		Outcome string `json:"outcome"`
		Reason  string `json:"reason"`
		// Deferred says that the gate has not been asked, which takes a while in a
		// large world: outcome=1 does that.
		Deferred bool `json:"deferred,omitempty"`
	}
	actor struct {
		ActorID     string               `json:"actor_id"`
		Role        string               `json:"role"` // as of the last step
		EntityID    string               `json:"entity_id"`
		Active      bool                 `json:"active"`
		InitialRole string               `json:"initial_role"`
		FromStep    uint64               `json:"from_step"`
		Changes     []archive.RoleChange `json:"role_transitions"`
		Models      []archive.ModelSpan  `json:"model_spans"`
		Seats       []archive.Seat       `json:"runner_seats"`
		Telemetry   *archive.Telemetry   `json:"runner_telemetry"`
	}
)

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// latest keeps the end of a list that may be long.
func latest[T any](s []T) []T { return nonNil(s[max(0, len(s)-maxSpans):]) }

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Server) meta(req *http.Request) (any, error) {
	q := newQuery(req)
	r, ask := s.run(q), q.flag("outcome")
	if q.err != nil {
		return nil, q.err
	}
	m, err := r.Meta()
	if err != nil {
		return nil, err
	}
	out := metaAnswer{RunID: m.RunID, ParentRunID: optional(m.ParentRunID), ForkStep: m.ForkStep, ForkNote: optional(m.ForkNote), CreatedAt: m.CreatedAt,
		WorldSeed: m.WorldSeed, FirstStep: m.First.Step, LastStep: m.Last.Step, FirstTime: m.First.Time, LastTime: m.Last.Time,
		ActorsTotal: len(m.Actors), Actors: []actor{}, Follow: s.opts.Follow, DMControls: s.opts.DMToken != "", Compare: s.runs[1] != nil}
	for _, v := range m.Versions {
		out.Cartridge = cartridgeRef{v.FromStep, v.Name, v.Version, v.CartridgeHash}
		out.Cartridges = append(out.Cartridges, out.Cartridge)
	}
	out.Cartridges = latest(out.Cartridges)
	out.Viewport = s.plugin(out.Cartridge.Name)
	for i, a := range m.Actors {
		if a.Telemetry != nil {
			out.Telemetry = add(out.Telemetry, a.Telemetry)
		}
		if i < maxActors {
			out.Actors = append(out.Actors, actor{a.ActorID, a.Role, a.EntityID, a.Active, a.InitialRole, a.FromStep,
				latest(a.Changes), latest(a.Models), latest(a.Seats), a.Telemetry})
		}
	}
	if out.Outcome, err = r.outcome(ask); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *run) outcome(ask bool) (outcome, error) {
	if !ask {
		ended, err := r.HasGameEnd()
		if err != nil {
			return outcome{}, err
		}
		small, err := r.SmallerThan(smallWorld)
		if err != nil {
			return outcome{}, err
		}
		if !ended && !small {
			return outcome{Source: "gate", Deferred: true}, nil
		}
	}
	o, err := r.Outcome()
	return outcome{o.Source, string(o.Status), o.Outcome, o.Reason, false}, err
}

// add sums up telemetry. The cost is unknown as soon as that of one part is.
func add(sum, t *archive.Telemetry) *archive.Telemetry {
	if sum == nil {
		out := *t
		return &out
	}
	out := archive.Telemetry{Calls: sum.Calls + t.Calls, Retries: sum.Retries + t.Retries, PromptTokens: sum.PromptTokens + t.PromptTokens,
		CachedTokens: sum.CachedTokens + t.CachedTokens, CacheWriteTokens: sum.CacheWriteTokens + t.CacheWriteTokens,
		CompletionTokens: sum.CompletionTokens + t.CompletionTokens, LatencyMS: sum.LatencyMS + t.LatencyMS}
	if sum.CostMicroUSD != nil && t.CostMicroUSD != nil {
		cost := *sum.CostMicroUSD + *t.CostMicroUSD
		out.CostMicroUSD = &cost
	}
	return &out
}

type bucket struct {
	FromStep    uint64 `json:"from_step"`
	ToStep      uint64 `json:"to_step"`
	FromTime    uint64 `json:"from_time"`
	ToTime      uint64 `json:"to_time"`
	StepKind    string `json:"step_kind"` // the most frequent one
	Steps       uint64 `json:"steps"`
	Events      uint64 `json:"events"`
	MaxSalience int64  `json:"max_salience"`
}

func (s *Server) buckets(req *http.Request) (any, error) {
	q := newQuery(req)
	r, from, to, n := s.run(q), q.step("from", 0), q.step("to", never), q.int("buckets", 500, 1, maxBuckets)
	if q.err != nil {
		return nil, q.err
	}
	found, err := r.TimelineBuckets(from, to, n)
	if err != nil {
		return nil, err
	}
	out := make([]bucket, len(found))
	for i, b := range found {
		out[i] = bucket(b)
	}
	return map[string]any{"buckets": out}, nil
}

// gateAnswer says where the run stands: what the gate decides and whom it waits for.
type gateAnswer struct {
	Status    abi.GateStatus `json:"status"`
	StepKind  string         `json:"step_kind"`
	EndReason string         `json:"end_reason,omitempty"`
	Awaited   []seat         `json:"awaited"`
	Total     int            `json:"awaited_total"`
}

type seat struct {
	ActorID   string   `json:"actor_id"`
	Verbs     []string `json:"allowed_verbs"`
	Submitted bool     `json:"submitted"` // an action is waiting to be run
}

// gate tells whom the run waits for, or only whether an actor is one of them.
func (r *run) gate(step uint64, actorID string) (*gateAnswer, error) {
	g, awaited, err := r.GateNow(step)
	if err != nil {
		return nil, err
	}
	out := &gateAnswer{Status: g.Status, StepKind: g.StepKind, EndReason: g.EndReason, Awaited: []seat{}}
	for _, a := range awaited {
		if len(a.AllowedVerbs) == 0 || actorID != "" && a.ActorID != actorID { // the first may only watch, or send controls
			continue
		}
		if out.Total++; out.Total <= maxActors {
			out.Awaited = append(out.Awaited, seat{a.ActorID, a.AllowedVerbs, a.Submitted})
		}
	}
	return out, nil
}
