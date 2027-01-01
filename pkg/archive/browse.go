package archive

import (
	"database/sql"
	"encoding/json"
	"math"
	"strings"

	"github.com/Zbot21/AGE/pkg/store"
)

// State is StateAt without the gate, so it runs no rules unless the audit log was
// kept without changes.
func (r *Reader) State(step uint64) (*store.State, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state(step)
}

// ActionsAt returns the actions that were admitted for a step or settled by it, in the
// order they arrived and as they stood after it, and whether there are more than
// limit. With an actor it returns those of that actor only.
func (r *Reader) ActionsAt(step uint64, actorID string, limit int) ([]ActionRecord, bool, error) {
	rows, err := r.settledOrAdmitted(step)
	if err != nil {
		return nil, false, err
	}
	var out []ActionRecord
	for _, row := range rows {
		if !isAction(&row) || actorID != "" && row.ActorID != actorID {
			continue
		}
		if len(out) == limit {
			return out, true, nil
		}
		a := ActionRecord{InputRow: row.AsOf(step)}
		from, err := r.previousAction(&row)
		if err != nil {
			return nil, false, err
		}
		if a.Reads, err = r.readsBetween(row.ActorID, from, row.Step); err != nil {
			return nil, false, err
		}
		out = append(out, a)
	}
	return out, false, nil
}

func (r *Reader) settledOrAdmitted(step uint64) ([]store.InputRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	last, err := r.b.LastStep()
	if err != nil {
		return nil, err
	}
	if step > last.Step {
		return nil, notYet(step, last.Step)
	}
	if err := r.follow(); err != nil {
		return nil, err
	}
	if err := r.openIndex(); err != nil {
		return nil, err
	}
	var out []store.InputRow
	for _, w := range r.log.waited {
		if w.step < step && w.resolved == step {
			rows, err := r.b.InputsAfter(w.arrival-1, 1)
			if err != nil {
				return nil, err
			}
			out = append(out, rows...)
		}
	}
	admitted, err := r.inputsOf(step)
	return append(out, admitted...), err
}

// EventQuery selects a page of the chronicle.
type EventQuery struct {
	EventFilter
	// Scopes, unless nil, are those of an actor, as engine.VisibleScopes lists them. Only
	// events that one of them opens are returned, without what the engine keeps from
	// an actor: whom else they are visible to, their place in the whole chronicle and
	// causes that the actor cannot see.
	Scopes     []string
	Descending bool // the latest first
	Limit      int
	Offset     int
}

// EventPage returns a page of events, and whether there are more after it.
func (r *Reader) EventPage(q EventQuery) (out []EventRecord, more bool, err error) {
	if q.Scopes != nil && len(q.Scopes) == 0 { // whom nothing is open to
		return nil, false, nil
	}
	// The places of the events in the range: they rise with the steps.
	var first, last sql.NullInt64
	err = r.db.QueryRow(`SELECT (SELECT seq FROM chronicle_events WHERE step >= ?1 ORDER BY step, rowid LIMIT 1),
		(SELECT seq FROM chronicle_events WHERE step <= ?2 ORDER BY step DESC, rowid DESC LIMIT 1)`,
		int64(clamp(q.FromStep)), int64(clamp(q.ToStep))).Scan(&first, &last)
	if err != nil || !first.Valid || !last.Valid || first.Int64 > last.Int64 {
		return nil, false, err
	}
	dir := ""
	if q.Descending {
		dir = " DESC"
	}
	where, args := ` e.seq BETWEEN ? AND ? AND +e.salience >= ?`, []any{first.Int64, last.Int64, q.MinSalience}
	if len(q.Types) > 0 {
		in, types := placeholders(q.Types)
		where, args = where+` AND +e.type IN `+in, append(args, types...)
	}
	scan := func(rows *sql.Rows) error {
		v, err := scanEvent(rows)
		out = append(out, v)
		return err
	}
	if q.Scopes == nil {
		err = each(r.db, scan, `SELECT `+eventCols+` FROM chronicle_events e WHERE`+where+` ORDER BY e.seq`+dir+` LIMIT ? OFFSET ?`,
			append(args, q.Limit+1, q.Offset)...)
	} else {
		// SQLite merges the scopes, each of which is in order, so a page takes no more
		// work than the rows up to its end.
		arm := `SELECT c.seq AS seq FROM chronicle_scopes c CROSS JOIN chronicle_events e ON e.seq = c.seq
			WHERE c.scope = ? AND c.seq BETWEEN ? AND ? AND` + where
		var arms []string
		var all []any
		for _, scope := range q.Scopes {
			arms, all = append(arms, arm), append(append(all, scope, first.Int64, last.Int64), args...)
		}
		err = each(r.db, scan, `SELECT `+eventCols+` FROM chronicle_events e WHERE e.seq IN (SELECT seq FROM (`+
			strings.Join(arms, ` UNION `)+` ORDER BY seq`+dir+` LIMIT ? OFFSET ?)) ORDER BY e.seq`+dir, append(all, q.Limit+1, q.Offset)...)
	}
	if err != nil {
		return nil, false, err
	}
	if len(out) > q.Limit {
		out, more = out[:q.Limit], true
	}
	if q.Scopes != nil {
		err = r.asSeen(out, q.Scopes)
	}
	return out, more, err
}

// asSeen takes from events what an actor is not told.
func (r *Reader) asSeen(evs []EventRecord, scopes []string) error {
	var causes []string
	for i := range evs {
		causes = append(causes, evs[i].Event.CausedBy...)
	}
	seen, err := r.visible(causes, scopes, math.MaxUint64)
	if err != nil {
		return err
	}
	for i := range evs {
		ev := &evs[i]
		ev.Seq, ev.Event.Visibility = 0, nil
		var kept []string
		for _, id := range ev.Event.CausedBy {
			if seen[id] {
				kept = append(kept, id)
			}
		}
		ev.Event.CausedBy = kept
	}
	return nil
}

// seen returns those of some events that scopes open and that had happened by a step,
// as an actor is told of them.
func (r *Reader) seen(evs []EventRecord, scopes []string, step uint64) ([]EventRecord, error) {
	ids := make([]string, len(evs))
	for i := range evs {
		ids[i] = evs[i].Event.EventID
	}
	visible, err := r.visible(ids, scopes, step)
	if err != nil {
		return nil, err
	}
	var out []EventRecord
	for _, ev := range evs {
		if visible[ev.Event.EventID] {
			out = append(out, ev)
		}
	}
	return out, r.asSeen(out, scopes)
}

// visible tells which of some events one of the scopes opens and had happened by a step.
func (r *Reader) visible(eventIDs, scopes []string, step uint64) (map[string]bool, error) {
	out := map[string]bool{}
	if len(eventIDs) == 0 {
		return out, nil
	}
	list, err := json.Marshal(eventIDs)
	if err != nil {
		return nil, err
	}
	in, args := placeholders(scopes)
	return out, each(r.db, func(rows *sql.Rows) error {
		var id string
		err := rows.Scan(&id)
		out[id] = true
		return err
	}, `SELECT e.event_id FROM json_each(?) j CROSS JOIN chronicle_events e ON e.event_id = j.value
		WHERE e.step <= ? AND EXISTS (SELECT 1 FROM chronicle_scopes c WHERE c.seq = e.seq AND c.scope IN `+in+`)`, append([]any{string(list), int64(clamp(step))}, args...)...)
}

// HasGameEnd reports whether the run has a closing game_end event, so that Outcome
// need not ask the gate.
func (r *Reader) HasGameEnd() (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.openIndex(); err != nil {
		return false, err
	}
	id, err := r.ix.gameEnd()
	return id != "", err
}

// SmallerThan reports whether the world has fewer than n entities at the last step.
func (r *Reader) SmallerThan(n int) (small bool, err error) {
	return small, r.db.QueryRow(`SELECT COUNT(*) < ?1 FROM (SELECT 1 FROM entities LIMIT ?1)`, n).Scan(&small)
}
