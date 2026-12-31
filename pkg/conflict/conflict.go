// Package conflict finds and settles conflicts between the candidate batches of
// a simultaneous step. All batches were computed from the same snapshot, so two
// of them may want things that cannot both happen.
//
// The work is proportional to the number of mutations in the batches, never to
// the size of the world, and every result is in a fixed order.
//
// What conflicts, between two different batches:
//
//   - write_write: both make a change other than "add" to the same prop path, tag,
//     owner, relation, actor record or scheduled event, or both create or both
//     delete the same entity. "add" never conflicts with another "add".
//   - delete_modify: one deletes an entity or unlinks a relation, and the other
//     changes it, "add" included, or changes a relation that ends at the entity.
//   - lock_contention: both hold a mutation with the same lock_key.
//
// Two different paths are two targets, even when one lies inside the other, and
// a path that one batch adds to and another one sets is no conflict: the changes
// then apply in the order of priority.
package conflict

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/Zbot21/AGE/pkg/abi"
)

// Kinds of conflicts.
const (
	WriteWrite     = "write_write"
	DeleteModify   = "delete_modify"
	LockContention = "lock_contention"
)

// Policies that need no script, and the prefix of those that name one.
const (
	FirstWins    = "builtin:first_wins"
	RejectAll    = "builtin:reject_all"
	ScriptPrefix = "script:"
)

// CheckPolicy reports whether a policy name is well formed. Empty means FirstWins.
func CheckPolicy(policy string) error {
	if fn, ok := strings.CutPrefix(policy, ScriptPrefix); policy == "" || policy == FirstWins || policy == RejectAll || (ok && fn != "") {
		return nil
	}
	return fmt.Errorf("conflict policy %q is not %s, %s or %s<function>", policy, FirstWins, RejectAll, ScriptPrefix)
}

type class uint8

const (
	onEntity    class = iota // a: entity ID
	onPath                   // a: entity ID, b: path
	onTag                    // a: entity ID, b: tag
	onOwner                  // a: entity ID
	onRelation               // a: from_id, b: rel_type, c: to_id
	onActor                  // a: actor ID
	onScheduled              // a: event ID
	onLock                   // a: lock_key
)

// target is something that batches may contend for.
type target struct {
	class   class
	a, b, c string
}

func (t target) String() string {
	switch t.class {
	case onEntity:
		return "entity:" + t.a
	case onPath:
		return "entity:" + t.a + "/" + t.b
	case onTag:
		return "entity:" + t.a + "#tag:" + t.b
	case onOwner:
		return "entity:" + t.a + "#owner"
	case onRelation:
		return "relation:" + t.a + "/" + t.b + "/" + t.c
	case onActor:
		return "actor:" + t.a
	case onScheduled:
		return "scheduled:" + t.a
	}
	return "lock:" + t.a
}

func relationTarget(r *abi.RelationDelta) target {
	return target{onRelation, r.FromID, r.RelType, r.ToID}
}

// writeOf returns what a mutation other than "add" writes. A scheduled event
// without an ID gets a fresh one, so nobody else can mean it.
func writeOf(m *abi.Mutation) (t target, ok bool) {
	switch m.Op {
	case "create", "delete":
		return target{class: onEntity, a: m.EntityID}, true
	case "set_prop", "del_prop":
		return target{class: onPath, a: m.EntityID, b: m.Path}, true
	case "add_tag", "del_tag":
		return target{class: onTag, a: m.EntityID, b: m.Tag}, true
	case "set_owner":
		return target{class: onOwner, a: m.EntityID}, true
	case "link", "unlink", "set_rel_meta":
		if m.Relation != nil {
			return relationTarget(m.Relation), true
		}
	case "spawn_actor", "retire_actor":
		if m.Actor != nil {
			return target{class: onActor, a: m.Actor.ActorID}, true
		}
	case "schedule_event", "cancel_event":
		if m.Scheduled != nil && m.Scheduled.EventID != "" {
			return target{class: onScheduled, a: m.Scheduled.EventID}, true
		}
	}
	return target{}, false
}

// claim is what one batch does to a target.
type claim struct {
	batch            int // index
	deletes, changes bool
}

// table collects the claims on targets. Batches are visited in order, so the
// latest claim on a target is the current batch's, if it has one.
type table struct {
	last  map[target]int32 // index of the latest claim in nodes
	nodes []node
}

type node struct {
	claim
	prev int32 // the previous claim on the same target, or -1
}

func (t *table) add(on target, batch int, deletes bool) {
	if t.last == nil {
		t.last = map[target]int32{}
	}
	prev, ok := t.last[on]
	if !ok {
		prev = -1
	}
	if !ok || t.nodes[prev].batch != batch {
		t.last[on] = int32(len(t.nodes))
		t.nodes = append(t.nodes, node{claim{batch: batch}, prev})
	}
	c := &t.nodes[t.last[on]]
	c.deletes, c.changes = c.deletes || deletes, c.changes || !deletes
}

// each calls f for every target that several batches claim, in no fixed order.
func (t *table) each(f func(on target, claims []claim)) {
	for on, i := range t.last {
		if t.nodes[i].prev < 0 {
			continue
		}
		var cs []claim
		for ; i >= 0; i = t.nodes[i].prev {
			cs = append(cs, t.nodes[i].claim)
		}
		slices.Reverse(cs)
		f(on, cs)
	}
}

// found is a conflict with the claims of the batches in it. A delete_modify is
// between batches that delete and batches that change the target. The others are
// between batches that do the same.
type found struct {
	key, kind string
	on        target
	claims    []claim
}

func (f *found) clash(x, y claim) bool {
	if f.kind == DeleteModify {
		return (x.deletes && y.changes) || (x.changes && y.deletes)
	}
	return (x.deletes && y.deletes) || (x.changes && y.changes)
}

// Set is a list of batches with the conflicts between them.
type Set struct {
	batches []abi.CandidateBatch
	found   []found
}

// Detect finds the conflicts between batches. These are in order of priority,
// first the highest, and have distinct IDs.
func Detect(batches []abi.CandidateBatch) *Set {
	s := &Set{batches: batches}
	n := 0
	for i := range batches {
		n += len(batches[i].Mutations)
	}
	writes, locks := table{last: make(map[target]int32, n)}, table{}
	removed := map[target]bool{}
	each := func(f func(batch int, m *abi.Mutation)) {
		for i := range batches {
			for j := range batches[i].Mutations {
				f(i, &batches[i].Mutations[j])
			}
		}
	}
	each(func(i int, m *abi.Mutation) {
		if m.LockKey != "" {
			locks.add(target{class: onLock, a: m.LockKey}, i, false)
		}
		if t, ok := writeOf(m); ok {
			deletes := m.Op == "delete" || m.Op == "unlink"
			writes.add(t, i, deletes)
			if deletes {
				removed[t] = true
			}
		}
	})
	s.collect(&writes, WriteWrite)
	s.collect(&locks, LockContention)
	if len(removed) > 0 {
		var touched table // claims on what somebody removes
		each(func(i int, m *abi.Mutation) {
			if m.EntityID != "" {
				if t := (target{class: onEntity, a: m.EntityID}); removed[t] {
					touched.add(t, i, m.Op == "delete")
				}
			}
			if r := m.Relation; r != nil {
				if t := relationTarget(r); removed[t] {
					touched.add(t, i, m.Op == "unlink")
				}
				for _, end := range []string{r.FromID, r.ToID} { // deleting an entity takes its relations with it
					if t := (target{class: onEntity, a: end}); removed[t] {
						touched.add(t, i, false)
					}
				}
			}
		})
		s.collect(&touched, DeleteModify)
	}
	slices.SortFunc(s.found, func(x, y found) int {
		return cmp.Or(cmp.Compare(x.key, y.key), cmp.Compare(x.kind, y.kind), cmp.Compare(x.on.class, y.on.class),
			cmp.Compare(x.on.a, y.on.a), cmp.Compare(x.on.b, y.on.b), cmp.Compare(x.on.c, y.on.c)) // different targets may read the same
	})
	return s
}

// collect keeps, for every target, the claims that clash with another one.
func (s *Set) collect(t *table, kind string) {
	t.each(func(on target, claims []claim) {
		deletes, changes := 0, 0
		for _, c := range claims {
			if c.deletes {
				deletes++
			}
			if c.changes {
				changes++
			}
		}
		f := found{on: on, kind: kind}
		for _, c := range claims {
			d, m := deletes, changes // of the other batches
			if c.deletes {
				d--
			}
			if c.changes {
				m--
			}
			if kind == DeleteModify {
				d, m = m, d
			}
			if (c.deletes && d > 0) || (c.changes && m > 0) {
				f.claims = append(f.claims, c)
			}
		}
		if len(f.claims) > 0 {
			f.key = on.String()
			s.found = append(s.found, f)
		}
	})
}

// Conflicts lists the conflicts sorted by key and kind. The batches of each are
// in order of priority.
func (s *Set) Conflicts() []abi.Conflict {
	out := make([]abi.Conflict, len(s.found))
	for i, f := range s.found {
		ids := make([]string, len(f.claims))
		for j, c := range f.claims {
			ids[j] = s.batches[c.batch].BatchID
		}
		out[i] = abi.Conflict{ConflictKey: f.key, Kind: f.kind, BatchIDs: ids}
	}
	return out
}

// Any reports whether there is a conflict.
func (s *Set) Any() bool { return len(s.found) > 0 }

// FirstWins says which batches to accept, by index: in order of priority, each
// one that does not conflict with one accepted before it.
func (s *Set) FirstWins() []bool {
	of := make([][]part, len(s.batches))
	for i := range s.found {
		for _, c := range s.found[i].claims {
			of[c.batch] = append(of[c.batch], part{i, c})
		}
	}
	accepted := make([]bool, len(s.batches))
	won := make([]claim, len(s.found)) // everything the accepted batches of a conflict do
	for b, parts := range of {
		accepted[b] = !slices.ContainsFunc(parts, func(p part) bool { return s.found[p.found].clash(p.claim, won[p.found]) })
		if accepted[b] {
			for _, p := range parts {
				w := &won[p.found]
				w.deletes, w.changes = w.deletes || p.deletes, w.changes || p.changes
			}
		}
	}
	return accepted
}

// part is a batch's claim in the found conflict of that index.
type part struct {
	found int
	claim
}

// RejectAll accepts, by index, the batches that are in no conflict.
func (s *Set) RejectAll() []bool {
	accepted := make([]bool, len(s.batches))
	for i := range accepted {
		accepted[i] = true
	}
	for _, f := range s.found {
		for _, c := range f.claims {
			accepted[c.batch] = false
		}
	}
	return accepted
}

// Check turns the batch IDs of a script's answer into the accepted batches by
// index. A batch is accepted or dropped as a whole, so none may be named twice,
// and every batch in a conflict must be named. The others are accepted unless
// they were dropped.
func (s *Set) Check(out *abi.ConflictOutput) ([]bool, error) {
	index := make(map[string]int, len(s.batches))
	for i := range s.batches {
		index[s.batches[i].BatchID] = i
	}
	accepted := s.RejectAll()
	open := make([]bool, len(accepted)) // in a conflict and not decided
	for i, a := range accepted {
		open[i] = !a
	}
	named := make(map[string]bool, len(out.AcceptedBatchIDs)+len(out.DroppedBatchIDs))
	for _, list := range []struct {
		ids    []string
		accept bool
	}{{out.AcceptedBatchIDs, true}, {out.DroppedBatchIDs, false}} {
		for _, id := range list.ids {
			i, ok := index[id]
			if !ok {
				return nil, fmt.Errorf("there is no batch %q", id)
			}
			if named[id] {
				return nil, fmt.Errorf("batch %q is decided twice", id)
			}
			named[id], accepted[i], open[i] = true, list.accept, false
		}
	}
	if i := slices.Index(open, true); i >= 0 {
		return nil, fmt.Errorf("batch %q is in a conflict, but was neither accepted nor dropped", s.batches[i].BatchID)
	}
	return accepted, nil
}
