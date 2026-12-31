package studio

import (
	"errors"
	"net/http"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/archive"
	"github.com/Zbot21/AGE/pkg/engine"
)

const (
	eventsDefault = 200
	eventsMost    = 1000
	causesDeep    = 10
)

// Events of @age/messages.star.
var messageTypes = []string{"message_posted", "message_delivered"}

type event struct {
	EventID    string               `json:"event_id"`
	Step       uint64               `json:"step"`
	Time       uint64               `json:"time"`
	StepKind   string               `json:"step_kind"`
	Type       string               `json:"type"`
	Salience   int64                `json:"salience"`
	CausedBy   []string             `json:"caused_by"` // in an actor's lens those it can see
	Payload    map[string]abi.Value `json:"payload"`
	Visibility []string             `json:"visibility,omitempty"` // raw world only
	// Who really wrote a message, in the raw world: null if no actor did.
	TrueSender *string `json:"true_sender,omitempty"`
	Forged     bool    `json:"forged,omitempty"`
}

func newEvent(ev *archive.EventRecord) event {
	e := &ev.Event
	out := event{EventID: e.EventID, Step: ev.Step, Time: ev.Time, StepKind: ev.StepKind, Type: e.Type, Salience: e.Salience,
		CausedBy: nonNil(e.CausedBy), Payload: e.Payload, Visibility: e.Visibility}
	if out.Payload == nil {
		out.Payload = map[string]abi.Value{}
	}
	return out
}

// lens is whose eyes to look through: an actor's with the role it had at a step, or
// nobody's.
type lens struct {
	actor, role string
	scopes      []string // nil for the raw world
}

func (r *run) lensOf(actorID string, step uint64) (lens, error) {
	if actorID == "" {
		return lens{}, nil
	}
	role, err := r.ActorRoleAt(step, actorID)
	return lens{actorID, role, engine.VisibleScopes(actorID, role)}, err
}

// page returns events as a lens shows them.
func (r *run) page(l lens, q archive.EventQuery) ([]event, bool, error) {
	q.Scopes = l.scopes
	found, more, err := r.EventPage(q)
	if err != nil {
		return nil, false, err
	}
	out := make([]event, len(found))
	for i := range found {
		out[i] = newEvent(&found[i])
		if claimed, ok := found[i].Event.Payload["claimed_sender_id"]; ok && l.scopes == nil && (out[i].Type == messageTypes[0] || out[i].Type == messageTypes[1]) {
			by, err := r.TriggeredBy(&found[i])
			if err != nil {
				return nil, false, err
			}
			if len(by) == 1 {
				out[i].TrueSender, out[i].Forged = &by[0].ActorID, by[0].ActorID != claimed.String
			}
		}
	}
	return out, more, nil
}

// at reads the step that a request is about.
func (r *run) at(q *query, name string) (uint64, error) {
	last, err := r.LastStep()
	if err != nil {
		return 0, err
	}
	step := q.step(name, last.Step)
	if q.err == nil && step > last.Step {
		return 0, &failure{http.StatusNotFound, "no_such_step", "the run has not come to this step"}
	}
	return step, q.err
}

func (s *Server) events(req *http.Request) (any, error) {
	q := newQuery(req)
	r, actorID := s.run(q), q.lens()
	page := archive.EventQuery{EventFilter: archive.EventFilter{FromStep: q.step("from", 0), ToStep: q.step("to", never),
		MinSalience: int64(q.int("min_salience", 0, 0, 1000)), Types: q.list("types")},
		Descending: q.oneOf("order", "asc", "desc") == "desc", Limit: q.int("limit", eventsDefault, 1, eventsMost), Offset: q.int("offset", 0, 0, never)}
	if len(page.Types) > 20 {
		q.wrong("types may name 20 at most")
	}
	last, err := r.LastStep()
	if err != nil {
		return nil, err
	}
	at := min(q.step("at_step", page.ToStep), last.Step)
	if q.err != nil {
		return nil, q.err
	}
	l, err := r.lensOf(actorID, at)
	if err != nil {
		return nil, err
	}
	if actorID != "" { // nobody knows the future
		page.ToStep = min(page.ToStep, at)
	}
	evs, more, err := r.page(l, page)
	if err != nil {
		return nil, err
	}
	out := struct {
		AtStep uint64  `json:"at_step"`
		Role   string  `json:"role,omitempty"` // of the actor whose lens it is, at at_step
		Events []event `json:"events"`
		Next   *int    `json:"next_offset"` // null at the end
	}{at, l.role, evs, nil}
	if more {
		next := page.Offset + page.Limit
		out.Next = &next
	}
	return out, nil
}

func (s *Server) causal(req *http.Request) (any, error) {
	type node struct {
		event
		Depth   int  `json:"depth"`
		Missing bool `json:"missing,omitempty"` // named as a cause, but not in the chronicle
	}
	type edge struct {
		Cause  string `json:"cause"`
		Effect string `json:"effect"`
	}
	q := newQuery(req)
	r, id, up, down := s.run(q), q.Get("event_id"), q.int("up", 3, 0, causesDeep), q.int("down", 3, 0, causesDeep)
	if id == "" {
		q.wrong("event_id is required")
	}
	actorID := q.lens()
	at, err := r.at(q, "at_step")
	if err != nil {
		return nil, err
	}
	l, err := r.lensOf(actorID, at)
	if err != nil {
		return nil, err
	}
	g, err := r.CausalSubgraphSeen(id, up, down, l.scopes, at)
	if err != nil {
		return nil, err
	}
	nodes, edges := make([]node, len(g.Nodes)), make([]edge, len(g.Edges))
	for i := range g.Nodes {
		n := &g.Nodes[i]
		nodes[i] = node{newEvent(&n.EventRecord), n.Depth, n.Missing}
	}
	for i, e := range g.Edges {
		edges[i] = edge(e)
	}
	return map[string]any{"root": id, "nodes": nodes, "edges": edges, "truncated": g.Truncated}, nil
}

func isAbsent(err error) bool { return errors.Is(err, archive.ErrNoActor) }
