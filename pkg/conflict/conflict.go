// Package conflict finds and settles conflicts between the candidate batches of
// a simultaneous step. All batches were computed from the same snapshot, so two
// of them may want things that cannot both happen.
//
// The work is proportional to the number of mutations in the batches, never to
// the size of the world, and every result is in a fixed order.
//
// What conflicts, between two different batches:
//
//   - write_write: both make a change to the same prop path, tag, owner, relation,
//     actor record or scheduled event, or both create or both delete the same
//     entity. Two prop paths are the same here if one lies inside the other, as
//     "stats" and "stats.hp" do. "add" never conflicts with another "add" to the
//     same path, but it does with a set_prop or del_prop, which would undo it.
//   - delete_modify: one deletes an entity or unlinks a relation, and the other
//     changes it, "add" included, or changes a relation that ends at the entity.
//   - lock_contention: both hold a mutation with the same lock_key.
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

// writeOf returns what a mutation writes. A scheduled event without an ID gets a
// fresh one, so nobody else can mean it.
func writeOf(m *abi.Mutation) (t target, ok bool) {
	switch m.Op {
	case "create", "delete":
		return target{class: onEntity, a: m.EntityID}, true
	case "set_prop", "del_prop", "add":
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

// deeds are the ways in which a batch touches a target.
type deeds uint8

const (
	changes deeds = 1 << iota
	deletes
	adds   // "add" to exactly this path
	within // any write to a path inside this one
	kinds  = 4
)

func deedOf(m *abi.Mutation) deeds {
	switch m.Op {
	case "delete", "unlink":
		return deletes
	case "add":
		return adds
	}
	return changes
}

// against says what of another batch each deed is in conflict with.
func against(kind string, d deeds) deeds {
	if kind == DeleteModify {
		return [...]deeds{changes: deletes, deletes: changes, within: 0}[d]
	}
	return [...]deeds{changes: changes | adds | within, deletes: deletes, adds: changes | within, within: changes | adds}[d]
}

// clash reports whether two batches that do x and y to one target are in conflict.
func clash(kind string, x, y deeds) bool {
	for d := deeds(1); d < 1<<kinds; d <<= 1 {
		if x&d != 0 && y&against(kind, d) != 0 {
			return true
		}
	}
	return false
}

// claim is what one batch does to a target.
type claim struct {
	batch int // index
	deeds deeds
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

func (t *table) add(on target, batch int, d deeds) {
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
	t.nodes[t.last[on]].deeds |= d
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

// found is a conflict with the claims of the batches in it.
type found struct {
	key, kind string
	on        target
	claims    []claim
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
			locks.add(target{class: onLock, a: m.LockKey}, i, changes)
		}
		if t, ok := writeOf(m); ok {
			d := deedOf(m)
			writes.add(t, i, d)
			if d == deletes {
				removed[t] = true
			}
			if t.class == onPath {
				for up := t.b; ; {
					dot := strings.LastIndexByte(up, '.')
					if dot < 0 {
						break
					}
					up = up[:dot]
					writes.add(target{class: onPath, a: t.a, b: up}, i, within)
				}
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
					touched.add(t, i, modifies(m))
				}
			}
			if r := m.Relation; r != nil {
				if t := relationTarget(r); removed[t] {
					touched.add(t, i, modifies(m))
				}
				for _, end := range []string{r.FromID, r.ToID} { // deleting an entity takes its relations with it
					if t := (target{class: onEntity, a: end}); removed[t] {
						touched.add(t, i, changes)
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

// modifies is deedOf for delete_modify, where every change is alike.
func modifies(m *abi.Mutation) deeds {
	if d := deedOf(m); d == deletes {
		return d
	}
	return changes
}

// collect keeps, for every target, the claims that clash with another one.
func (s *Set) collect(t *table, kind string) {
	t.each(func(on target, claims []claim) {
		var once, more deeds // what at least one batch does, and what several do
		for _, c := range claims {
			once, more = once|c.deeds, more|once&c.deeds
		}
		f := found{on: on, kind: kind}
		for _, c := range claims {
			others := more | once&^c.deeds
			if clash(kind, c.deeds, others) {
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
	won := make([]deeds, len(s.found)) // everything the accepted batches of a conflict do
	for b, parts := range of {
		accepted[b] = !slices.ContainsFunc(parts, func(p part) bool { return clash(s.found[p.found].kind, p.deeds, won[p.found]) })
		if accepted[b] {
			for _, p := range parts {
				won[p.found] |= p.deeds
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
