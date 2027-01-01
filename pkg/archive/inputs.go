package archive

import (
	"database/sql"
	"slices"
	"sort"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// verbUpgrade is how the engine logs a change of cartridge.
const verbUpgrade = "cartridge_upgrade"

// inputLog is what has to be known of the input log as a whole. It grows with the
// number of actors and of inputs that waited, not with the length of the run.
type inputLog struct {
	through     uint64 // arrival_seq
	waited      []wait // inputs that at least one step passed over, and those pending now
	connections []connection
	actors      map[string]*seenActor
}

type wait struct{ arrival, step, resolved uint64 } // resolved is 0 while pending

type connection struct {
	step  uint64
	actor string
	on    bool
}

type seenActor struct {
	roles  []RoleChange
	models []ModelSpan
}

// update reads the rows that arrived since the last time.
func (l *inputLog) update(db *sql.DB) error {
	if l.actors == nil {
		l.actors = map[string]*seenActor{}
	}
	open := false
	for i := range l.waited {
		open = open || l.waited[i].resolved == 0
	}
	if open {
		for i := range l.waited {
			w := &l.waited[i]
			if w.resolved != 0 {
				continue
			}
			var at sql.NullInt64
			if err := db.QueryRow(`SELECT resolved_step FROM input_log WHERE arrival_seq = ?`, w.arrival).Scan(&at); err != nil {
				return err
			}
			w.resolved = uint64(at.Int64)
		}
		l.waited = slices.DeleteFunc(l.waited, func(w wait) bool { return w.resolved == w.step })
	}
	return each(db, func(rows *sql.Rows) error {
		var w wait
		var resolved sql.NullInt64
		var status, kind, verb, actor, role, model string
		if err := rows.Scan(&w.arrival, &w.step, &resolved, &status, &kind, &verb, &actor, &role, &model); err != nil {
			return err
		}
		l.through = w.arrival
		w.resolved = uint64(resolved.Int64)
		if !resolved.Valid || w.resolved > w.step {
			l.waited = append(l.waited, w)
		}
		seen := l.actors[actor]
		if seen == nil {
			seen = &seenActor{}
			l.actors[actor] = seen
		}
		switch kind {
		case store.KindConnection:
			if status != store.StatusRejected {
				l.connections = append(l.connections, connection{w.step, actor, verb == "connect"})
			}
		case store.KindControl:
			if w.step == 0 && verb == "spawn_actor" {
				seen.role(0, role)
			}
		default:
			if status != store.StatusRejected { // a rejected one may claim any role
				seen.role(w.step, role)
			}
			if model == engine.ModelDefault {
				break
			}
			if n := len(seen.models); n > 0 && seen.models[n-1].ModelID == model {
				seen.models[n-1].ToStep = w.step
			} else {
				seen.models = append(seen.models, ModelSpan{w.step, w.step, model})
			}
		}
		return nil
	}, `SELECT arrival_seq, step, resolved_step, status, kind, verb, actor_id, role, COALESCE(model_id, '') FROM input_log
		WHERE arrival_seq > ? ORDER BY arrival_seq`, int64(l.through))
}

func (s *seenActor) role(step uint64, role string) {
	if n := len(s.roles); n == 0 || s.roles[n-1].Role != role {
		s.roles = append(s.roles, RoleChange{step, role, true})
	}
}

// connectedAt returns the actors connected as step committed, sorted.
func (l *inputLog) connectedAt(step uint64) []string {
	var on []string
	for _, c := range l.connections {
		if c.step > step {
			break
		}
		on = connect(on, c.actor, c.on)
	}
	return on
}

func connect(list []string, actor string, on bool) []string {
	i, was := slices.BinarySearch(list, actor)
	switch {
	case on && !was:
		return slices.Insert(slices.Clone(list), i, actor)
	case !on && was:
		return slices.Delete(slices.Clone(list), i, i+1)
	}
	return list
}

// pendingAt returns the inputs of all kinds that were pending as step committed,
// with what became of them later.
func (r *Reader) pendingAt(step uint64) ([]store.InputRow, error) {
	var out []store.InputRow
	for _, w := range r.log.waited {
		if w.step > step || w.resolved != 0 && w.resolved <= step {
			continue
		}
		rows, err := r.b.InputsAfter(w.arrival-1, 1)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// firstArrival returns the arrival_seq of the first input admitted for step or a
// later one, or the next free one. Steps never fall as arrivals go up.
func (r *Reader) firstArrival(step uint64) (uint64, error) {
	last, err := r.b.LastArrival()
	if err != nil {
		return 0, err
	}
	n := sort.Search(int(last), func(i int) bool {
		if err != nil {
			return true
		}
		var s uint64
		if qerr := r.db.QueryRow(`SELECT step FROM input_log WHERE arrival_seq >= ? ORDER BY arrival_seq LIMIT 1`, int64(i+1)).Scan(&s); qerr != nil {
			err = qerr
		}
		return s >= step
	})
	return uint64(n) + 1, err
}

// inputsOf returns the inputs admitted for one step.
func (r *Reader) inputsOf(step uint64) ([]store.InputRow, error) {
	first, err := r.firstArrival(step)
	if err != nil {
		return nil, err
	}
	var out []store.InputRow
	// Most steps have few.
	for after, page := first-1, 16; ; after, page = out[len(out)-1].ArrivalSeq, min(page*4, 1000) {
		rows, err := r.b.InputsAfter(after, page)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.Step != step {
				return out, nil
			}
			out = append(out, row)
		}
		if len(rows) == 0 {
			return out, nil
		}
	}
}

func request(r *store.InputRow) abi.ActionRequest { // without the observer metadata, as rules see it
	return abi.ActionRequest{RequestID: r.RequestID, BasisStep: r.BasisStep, ActorID: r.ActorID, Role: r.Role, Verb: r.Verb, Args: r.Args}
}

func isAction(r *store.InputRow) bool {
	return r.Kind == store.KindAction || r.Kind == store.KindBotAction
}

func isUpgrade(r *store.InputRow) bool {
	return r.Kind == store.KindControl && r.Verb == verbUpgrade && r.Status == store.StatusCommitted
}
