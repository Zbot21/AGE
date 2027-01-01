package archive

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

const pageRows = 1000

// ---- the timeline ----

// TimelineBucket sums up neighbouring steps.
type TimelineBucket struct {
	FromStep, ToStep uint64
	FromTime, ToTime uint64
	StepKind         string // the most frequent one
	Steps, Events    uint64
	MaxSalience      int64
}

// TimelineBuckets divides a range of steps into at most numBuckets buckets of the
// same number of steps; the last may have fewer.
func (r *Reader) TimelineBuckets(fromStep, toStep uint64, numBuckets int) ([]TimelineBucket, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if numBuckets < 1 {
		return nil, errors.New("archive: at least one bucket is needed")
	}
	last, err := r.b.LastStep()
	if err != nil {
		return nil, err
	}
	toStep = min(toStep, last.Step)
	if fromStep > toStep {
		return nil, nil
	}
	if err := r.openIndex(); err != nil {
		return nil, err
	}
	steps := toStep - fromStep + 1
	width := (steps + uint64(numBuckets) - 1) / uint64(numBuckets)
	var out []TimelineBucket
	at, most := int64(-1), uint64(0)
	err = each(r.ix.db, func(rows *sql.Rows) error {
		var i int64
		var b TimelineBucket
		if err := rows.Scan(&i, &b.StepKind, &b.Steps, &b.FromStep, &b.ToStep, &b.FromTime, &b.ToTime, &b.Events, &b.MaxSalience); err != nil {
			return err
		}
		if i != at {
			at, most = i, b.Steps
			out = append(out, b)
			return nil
		}
		o := &out[len(out)-1]
		if b.Steps > most {
			most, o.StepKind = b.Steps, b.StepKind
		}
		o.Steps, o.Events, o.MaxSalience = o.Steps+b.Steps, o.Events+b.Events, max(o.MaxSalience, b.MaxSalience)
		o.FromStep, o.FromTime = min(o.FromStep, b.FromStep), min(o.FromTime, b.FromTime)
		o.ToStep, o.ToTime = max(o.ToStep, b.ToStep), max(o.ToTime, b.ToTime)
		return nil
	}, `SELECT (step - ?1) / ?2 AS bucket, step_kind, COUNT(*), MIN(step), MAX(step), MIN(time), MAX(time), SUM(event_count), MAX(max_salience)
		FROM steps WHERE step BETWEEN ?1 AND ?3 GROUP BY bucket, step_kind ORDER BY bucket, step_kind`, int64(fromStep), int64(width), int64(toStep))
	return out, err
}

// ---- events ----

// EventFilter selects chronicle events.
type EventFilter struct {
	FromStep, ToStep uint64
	MinSalience      int64
	Types            []string // empty for all
}

// EventRecord is a chronicle event in full, with the step that emitted it.
type EventRecord struct {
	store.EventRow
	StepKind string
	Seq      uint64 // its place in the chronicle
}

const eventCols = `e.rowid, e.step, e.time, e.event_id, e.type, e.visibility, e.salience, e.caused_by_json, e.payload,
	(SELECT s.step_kind FROM steps s WHERE s.step = e.step)`

func scanEvent(rows *sql.Rows) (v EventRecord, err error) {
	var vis string
	var causes, kind sql.NullString
	var payload []byte
	if err = rows.Scan(&v.Seq, &v.Step, &v.Time, &v.Event.EventID, &v.Event.Type, &vis, &v.Event.Salience, &causes, &payload, &kind); err != nil {
		return v, err
	}
	v.StepKind = kind.String
	err = json.Unmarshal([]byte(vis), &v.Event.Visibility)
	if err == nil && causes.Valid {
		err = json.Unmarshal([]byte(causes.String), &v.Event.CausedBy)
	}
	if err == nil {
		v.Event.Payload, err = abi.DecodeMap(payload)
	}
	return v, err
}

// IterEvents calls fn for the selected events in the order they were emitted, until
// it fails. fn may use the Reader.
func (r *Reader) IterEvents(filter EventFilter, fn func(EventRecord) error) error {
	bound := func(q string, step uint64, none int64) (int64, error) {
		var id int64
		err := r.db.QueryRow(q, int64(clamp(step))).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return none, nil
		}
		return id, err
	}
	first, err := bound(`SELECT rowid FROM chronicle_events WHERE step >= ? ORDER BY step, rowid LIMIT 1`, filter.FromStep, -1)
	if err != nil || first < 0 {
		return err
	}
	last, err := bound(`SELECT rowid FROM chronicle_events WHERE step <= ? ORDER BY step DESC, rowid DESC LIMIT 1`, filter.ToStep, -1)
	if err != nil {
		return err
	}
	types, typeArgs := "", []any(nil)
	if len(filter.Types) > 0 {
		types, typeArgs = placeholders(filter.Types)
		types = " AND +e.type IN " + types
	}
	for after := first - 1; after < last; {
		// The page is read in full first: fn may take its time, and may query.
		var page []EventRecord
		err := each(r.db, func(rows *sql.Rows) error {
			v, err := scanEvent(rows)
			after, page = int64(v.Seq), append(page, v)
			return err
		}, `SELECT `+eventCols+` FROM chronicle_events e WHERE e.rowid > ? AND e.rowid <= ? AND +e.salience >= ?`+types+` ORDER BY e.rowid LIMIT ?`,
			append(append([]any{after, last, filter.MinSalience}, typeArgs...), pageRows)...)
		if err != nil {
			return err
		}
		for _, v := range page {
			if err := fn(v); err != nil {
				return err
			}
		}
		if len(page) < pageRows {
			break
		}
	}
	return nil
}

// ErrNoEvent is wrapped where an event is asked for that is not in the chronicle.
var ErrNoEvent = errors.New("archive: there is no such event")

// Event returns one event.
func (r *Reader) Event(eventID string) (EventRecord, error) { return r.event(eventID) }

func (r *Reader) event(eventID string) (EventRecord, error) {
	found, err := r.events([]string{eventID})
	if err == nil && len(found) == 0 {
		err = fmt.Errorf("%w: %q", ErrNoEvent, eventID)
	}
	return found[eventID], err
}

// events looks up events by ID. Those that do not exist are left out.
func (r *Reader) events(ids []string) (map[string]EventRecord, error) {
	out := make(map[string]EventRecord, len(ids))
	for chunk := range slices.Chunk(ids, 500) {
		in, args := placeholders(chunk)
		err := each(r.db, func(rows *sql.Rows) error {
			v, err := scanEvent(rows)
			out[v.Event.EventID] = v
			return err
		}, `SELECT `+eventCols+` FROM chronicle_events e WHERE e.event_id IN `+in, args...)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---- actions ----

// ActionRecord is an action from the input log with what its actor had looked up.
type ActionRecord struct {
	store.InputRow
	// Reads are the resources that the actor read since its previous action and until
	// this one arrived, also those it read after BasisStep. The log only has the step
	// of a read, so one that fell between two actions in the same step is
	// counted to the first of them.
	Reads []store.ReadRow
}

// Pending reports whether the action has no result yet.
func (a *ActionRecord) Pending() bool { return a.Status == store.StatusPending }

// IterActions calls fn for the actions that were admitted for a range of steps, in
// the order they arrived, until it fails. A step has the actions that arrived just
// before it, also those that were refused or that it left waiting. fn may use the
// Reader.
func (r *Reader) IterActions(fromStep, toStep uint64, fn func(ActionRecord) error) error {
	r.mu.Lock()
	err := r.openIndex()
	var first uint64
	if err == nil {
		first, err = r.firstArrival(fromStep)
	}
	reads := false
	if err == nil {
		err = r.ix.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM reads)`).Scan(&reads)
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	since := map[string]uint64{} // by actor, the step of its previous action
	for after := first - 1; ; {
		page, err := r.b.InputsAfter(after, pageRows)
		if err != nil {
			return err
		}
		for _, row := range page {
			after = row.ArrivalSeq
			if row.Step > toStep {
				return nil
			}
			if !isAction(&row) {
				continue
			}
			a := ActionRecord{InputRow: row}
			if reads {
				from, known := since[row.ActorID]
				if !known {
					if from, err = r.previousAction(&row); err != nil {
						return err
					}
				}
				since[row.ActorID] = row.Step
				if a.Reads, err = r.readsBetween(row.ActorID, from, row.Step); err != nil {
					return err
				}
			}
			if err := fn(a); err != nil {
				return err
			}
		}
		if len(page) < pageRows {
			return nil
		}
	}
}

// previousAction returns the step that the actor's action before this one was
// admitted for, or 0.
func (r *Reader) previousAction(row *store.InputRow) (uint64, error) {
	var step uint64
	err := r.db.QueryRow(`SELECT COALESCE(MAX(step), 0) FROM input_log WHERE actor_id = ? AND request_id <> ''
		AND kind IN ('action', 'bot_action') AND arrival_seq < ?`, row.ActorID, int64(row.ArrivalSeq)).Scan(&step)
	return step, err
}

// readsBetween returns what an actor read from step from until just before step to
// was committed.
func (r *Reader) readsBetween(actorID string, from, to uint64) ([]store.ReadRow, error) {
	var ids []int64
	r.mu.Lock()
	err := each(r.ix.db, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, `SELECT id FROM reads WHERE actor_id = ? AND step >= ? AND step < ? ORDER BY id`, actorID, int64(from), int64(to))
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := make([]store.ReadRow, 0, len(ids))
	for _, id := range ids {
		v := store.ReadRow{ActorID: actorID}
		if err := r.db.QueryRow(`SELECT step, resource_uri, query_json, result_hash FROM actor_resource_reads WHERE id = ?`, id).
			Scan(&v.Step, &v.URI, &v.Query, &v.ResultHash); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// ---- causes ----

// ActionRef names an action. A request_id alone is unique for one actor only.
type ActionRef struct {
	ActorID   string `json:"actor_id"`
	RequestID string `json:"request_id"`
}

// Bounds on what is kept in memory of the causes of events, and on one search.
const (
	sourceSteps   = 256
	triggersKept  = 50_000
	triggerSearch = 2000
)

// TriggeredBy returns the actions that an event goes back to, sorted: the one that
// emitted it, or else those that the events it was caused by go back to. It is empty
// for what the world did on its own.
func (r *Reader) TriggeredBy(ev *EventRecord) ([]ActionRef, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if known, ok := r.triggers[ev.Event.EventID]; ok {
		return slices.Clone(known), nil
	}
	found, seen := map[ActionRef]bool{}, map[string]bool{ev.Event.EventID: true}
	front := []EventRecord{*ev}
	for len(front) > 0 && len(seen) <= triggerSearch {
		var next []string
		for i := range front {
			e := &front[i]
			refs, err := r.sourcesOf(e.Step)
			if err != nil {
				return nil, err
			}
			if ref, ok := refs[e.Event.EventID]; ok {
				found[ref] = true
				continue
			}
			for _, id := range e.Event.CausedBy {
				if !seen[id] {
					seen[id] = true
					next = append(next, id)
				}
			}
		}
		causes, err := r.events(next)
		if err != nil {
			return nil, err
		}
		front = front[:0]
		for _, id := range next { // in a fixed order, should the search be cut short
			if e, ok := causes[id]; ok {
				front = append(front, e)
			}
		}
	}
	out := slices.SortedFunc(maps.Keys(found), func(a, b ActionRef) int {
		return cmp.Or(cmp.Compare(a.ActorID, b.ActorID), cmp.Compare(a.RequestID, b.RequestID))
	})
	if len(r.triggers) >= triggersKept {
		clear(r.triggers)
	}
	r.triggers[ev.Event.EventID] = out
	return slices.Clone(out), nil
}

// sourcesOf returns the actions that emitted events in a step, by event.
func (r *Reader) sourcesOf(step uint64) (map[string]ActionRef, error) {
	if known, ok := r.sources[step]; ok {
		return known, nil
	}
	refs := map[string]ActionRef{}
	err := each(r.db, func(rows *sql.Rows) error {
		var ref ActionRef
		var text string
		if err := rows.Scan(&ref.ActorID, &ref.RequestID, &text); err != nil {
			return err
		}
		var evs []store.EventRef
		if err := json.Unmarshal([]byte(text), &evs); err != nil {
			return err
		}
		for _, ev := range evs {
			refs[ev.EventID] = ref
		}
		return nil
	}, `SELECT actor_id, batch_id, events FROM engine_audit_log WHERE step = ? AND actor_id <> '' AND events IS NOT NULL`, int64(step))
	if err != nil {
		return nil, err
	}
	if len(r.sources) >= sourceSteps {
		clear(r.sources)
	}
	r.sources[step] = refs
	return refs, nil
}

// CausalNode is an event in a CausalGraph.
type CausalNode struct {
	EventRecord      // only Event.EventID if Missing
	Depth       int  // below 0 for causes, above for effects, by the shortest way
	Missing     bool // named as a cause, but not in the chronicle
}

// CausalEdge says that one event was a cause of another.
type CausalEdge struct{ Cause, Effect string }

// CausalGraph is a part of the graph of causes, around one event.
type CausalGraph struct {
	Root      string
	Nodes     []CausalNode // by depth, then in the order they were emitted
	Edges     []CausalEdge // sorted
	Truncated bool         // there were more than fit in
}

const causalNodes = 2000

// CausalSubgraph follows the causes and the effects of an event for a number of
// generations each.
func (r *Reader) CausalSubgraph(eventID string, upstreamDepth, downstreamDepth int) (CausalGraph, error) {
	return r.CausalSubgraphSeen(eventID, upstreamDepth, downstreamDepth, nil, 0)
}

// CausalSubgraphSeen is CausalSubgraph for an actor with these scopes, if there are
// any, as of a step: it goes from one event to the next only where both can be seen.
func (r *Reader) CausalSubgraphSeen(eventID string, upstreamDepth, downstreamDepth int, scopes []string, step uint64) (CausalGraph, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g := CausalGraph{Root: eventID}
	root, err := r.event(eventID)
	if err != nil {
		return g, err
	}
	if err := r.openIndex(); err != nil {
		return g, err
	}
	shown := []EventRecord{root}
	if scopes != nil {
		if shown, err = r.seen(shown, scopes, step); err != nil {
			return g, err
		}
		if len(shown) == 0 {
			return g, fmt.Errorf("%w: %q", ErrNoEvent, eventID)
		}
		root = shown[0]
	}
	// An actor is not told of events that it cannot see, also not that there are too
	// many of them, so these are left out before anything is counted.
	most := causalNodes
	if scopes != nil {
		most *= 50
	}
	nodes := map[string]CausalNode{eventID: {EventRecord: root}}
	edges := map[CausalEdge]bool{}
	// visit adds the events at the far ends of new edges, and returns those not seen yet.
	visit := func(ids []string, depth int) ([]EventRecord, error) {
		var open map[string]bool
		if scopes != nil {
			var err error
			if open, err = r.visible(ids, scopes, step); err != nil {
				return nil, err
			}
		}
		var fresh []string
		for _, id := range ids {
			if scopes != nil && !open[id] {
				continue
			}
			if _, ok := nodes[id]; ok {
				continue
			}
			if len(nodes) >= causalNodes {
				g.Truncated = true
				break
			}
			nodes[id] = CausalNode{EventRecord: EventRecord{EventRow: store.EventRow{Event: abi.Event{EventID: id}}}, Depth: depth, Missing: true}
			fresh = append(fresh, id)
		}
		found, err := r.events(fresh)
		var out []EventRecord
		for _, id := range fresh {
			if ev, ok := found[id]; ok {
				out = append(out, ev)
			}
		}
		if err == nil && scopes != nil {
			out, err = r.seen(out, scopes, step)
		}
		for _, ev := range out {
			nodes[ev.Event.EventID] = CausalNode{EventRecord: ev, Depth: depth}
		}
		return out, err
	}
	front := []EventRecord{root}
	for depth := 1; depth <= upstreamDepth && len(front) > 0; depth++ {
		var ids []string
		for _, ev := range front {
			for _, id := range ev.Event.CausedBy {
				edges[CausalEdge{id, ev.Event.EventID}] = true
				ids = append(ids, id)
			}
		}
		if front, err = visit(ids, -depth); err != nil {
			return g, err
		}
	}
	front = []EventRecord{root}
	for depth := 1; depth <= downstreamDepth && len(front) > 0; depth++ {
		var ids []string
		for _, ev := range front {
			effects, more, err := r.ix.effects(ev.Event.EventID, most)
			if err != nil {
				return g, err
			}
			g.Truncated = g.Truncated || more
			for _, id := range effects {
				edges[CausalEdge{ev.Event.EventID, id}] = true
			}
			ids = append(ids, effects...)
			if len(ids) > most {
				g.Truncated = true
				break
			}
		}
		if front, err = visit(ids, depth); err != nil {
			return g, err
		}
	}
	for e := range edges {
		_, cause := nodes[e.Cause]
		if _, effect := nodes[e.Effect]; cause && effect {
			g.Edges = append(g.Edges, e)
		}
	}
	slices.SortFunc(g.Edges, func(a, b CausalEdge) int {
		return cmp.Or(cmp.Compare(a.Cause, b.Cause), cmp.Compare(a.Effect, b.Effect))
	})
	g.Nodes = slices.SortedFunc(maps.Values(nodes), func(a, b CausalNode) int {
		return cmp.Or(cmp.Compare(a.Depth, b.Depth), cmp.Compare(a.Step, b.Step),
			cmp.Compare(len(a.Event.EventID), len(b.Event.EventID)), cmp.Compare(a.Event.EventID, b.Event.EventID))
	})
	return g, nil
}

// Effects returns the events that name this one as a cause, the most salient first,
// up to limit, and whether there are more.
func (r *Reader) Effects(eventID string, limit int) ([]EventRecord, bool, error) {
	limit = max(limit, 0)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.openIndex(); err != nil {
		return nil, false, err
	}
	ids, more, err := r.ix.effects(eventID, limit)
	if err != nil {
		return nil, false, err
	}
	found, err := r.events(ids)
	out := make([]EventRecord, 0, len(ids))
	for _, id := range ids {
		if ev, ok := found[id]; ok {
			out = append(out, ev)
		}
	}
	return out, more, err
}

func (ix *index) effects(eventID string, limit int) (ids []string, more bool, err error) {
	err = each(ix.db, func(rows *sql.Rows) error {
		var id string
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, `SELECT child_event_id FROM edges WHERE parent_event_id = ?
		ORDER BY child_salience DESC, child_step, length(child_event_id), child_event_id LIMIT ?`, eventID, limit+1)
	if len(ids) > limit {
		ids, more = ids[:limit], true
	}
	return ids, more, err
}
