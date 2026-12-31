// Package store holds the live world: the in-memory WorldGraph with its
// copy-on-write Overlay, the Merkle WorldHasher, and the save-file backends.
package store

import (
	"encoding/binary"
	"maps"
	"sync/atomic"

	"github.com/Zbot21/AGE/pkg/abi"
)

// WorldGraph is the committed world state. Records reachable from it are
// immutable: changes arrive as replacement records through Overlay.Commit, so
// a pointer handed out by a query stays valid (and frozen) forever.
//
// A WorldGraph is not safe for concurrent use; the engine serializes access.
type WorldGraph struct {
	entities  map[string]*abi.Entity
	kindIndex map[string]*sortedMap[*abi.Entity]
	tagIndex  map[string]*sortedMap[*abi.Entity]
	// Edges are sorted by relType, then by the far entity. Each per-node map is
	// keyed relType+"\x00"+farID, so one relType is a contiguous range.
	outEdges  map[string]*sortedMap[*edge]
	inEdges   map[string]*sortedMap[*edge]
	actors    sortedMap[*abi.ActorRecord]
	scheduled map[string]*abi.ScheduledEvent
	queue     sortedMap[*abi.ScheduledEvent] // keyed by (due_time, scheduled_seq)
	engine    abi.EngineState
	owner     atomic.Pointer[owner] // of the sortedMaps this graph may write to
}

// clone returns a graph with the same content that shares all records and, until
// one of the two writes to them, the maps below the top level. It may run while
// others read or clone g.
func (g *WorldGraph) clone() *WorldGraph {
	c := &WorldGraph{
		entities: maps.Clone(g.entities), kindIndex: maps.Clone(g.kindIndex), tagIndex: maps.Clone(g.tagIndex),
		outEdges: maps.Clone(g.outEdges), inEdges: maps.Clone(g.inEdges), actors: g.actors,
		scheduled: maps.Clone(g.scheduled), queue: g.queue, engine: g.engine.Clone(),
	}
	c.owner.Store(new(owner))
	g.owner.Store(new(owner))
	return c
}

type edge struct {
	id  string // abi.RelationID
	rel *abi.Relation
}

// NewWorldGraph returns an empty world.
func NewWorldGraph() *WorldGraph {
	return &WorldGraph{
		entities:  map[string]*abi.Entity{},
		kindIndex: map[string]*sortedMap[*abi.Entity]{},
		tagIndex:  map[string]*sortedMap[*abi.Entity]{},
		outEdges:  map[string]*sortedMap[*edge]{},
		inEdges:   map[string]*sortedMap[*edge]{},
		scheduled: map[string]*abi.ScheduledEvent{},
		engine:    abi.EngineState{PromptSteps: map[string]uint64{}},
	}
}

// Engine returns a copy of the hashed engine counters.
func (g *WorldGraph) Engine() abi.EngineState { return g.engine.Clone() }

// PromptStep is Engine().PromptSteps[actorID], without the copy.
func (g *WorldGraph) PromptStep(actorID string) (step uint64, ok bool) {
	step, ok = g.engine.PromptSteps[actorID]
	return step, ok
}

// EntityCount reports the number of live entities.
func (g *WorldGraph) EntityCount() int { return len(g.entities) }

func outKey(r *abi.Relation) string { return r.RelType + "\x00" + r.ToID }
func inKey(r *abi.Relation) string  { return r.RelType + "\x00" + r.FromID }

// queueKey orders scheduled events by (due_time ASC, scheduled_seq ASC).
func queueKey(ev *abi.ScheduledEvent) string {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], ev.DueTime)
	binary.BigEndian.PutUint64(b[8:], ev.ScheduledSeq)
	return string(b[:])
}

// putEntity installs e (or removes id when e is nil) and maintains the indexes.
func (g *WorldGraph) putEntity(id string, e *abi.Entity) {
	o := g.owner.Load()
	if old := g.entities[id]; old != nil {
		if e == nil || e.Kind != old.Kind {
			indexDelete(g.kindIndex, o, old.Kind, id)
		}
		for _, t := range old.Tags {
			if e == nil || !hasTag(e.Tags, t) {
				indexDelete(g.tagIndex, o, t, id)
			}
		}
	}
	if e == nil {
		delete(g.entities, id)
		return
	}
	g.entities[id] = e
	indexSet(g.kindIndex, o, e.Kind, id, e)
	for _, t := range e.Tags {
		indexSet(g.tagIndex, o, t, id, e)
	}
}

func (g *WorldGraph) putRelation(ed *edge) {
	o := g.owner.Load()
	indexSet(g.outEdges, o, ed.rel.FromID, outKey(ed.rel), ed)
	indexSet(g.inEdges, o, ed.rel.ToID, inKey(ed.rel), ed)
}

func (g *WorldGraph) deleteRelation(r *abi.Relation) {
	o := g.owner.Load()
	indexDelete(g.outEdges, o, r.FromID, outKey(r))
	indexDelete(g.inEdges, o, r.ToID, inKey(r))
}

func (g *WorldGraph) putActor(a *abi.ActorRecord) {
	g.actors.claim(g.owner.Load())
	g.actors.set(a.ActorID, a)
}

func (g *WorldGraph) putScheduled(id string, ev *abi.ScheduledEvent) {
	g.queue.claim(g.owner.Load())
	if old := g.scheduled[id]; old != nil {
		g.queue.delete(queueKey(old))
		delete(g.scheduled, id)
	}
	if ev != nil {
		g.scheduled[id] = ev
		g.queue.set(queueKey(ev), ev)
	}
}

// load inserts one decoded record; used by save-file and checkpoint loading.
func (g *WorldGraph) load(rec any) {
	switch r := rec.(type) {
	case *abi.Entity:
		g.putEntity(r.ID, r)
	case *abi.Relation:
		g.putRelation(&edge{abi.RelationID(r.FromID, r.RelType, r.ToID), r})
	case *abi.ActorRecord:
		g.putActor(r)
	case *abi.ScheduledEvent:
		g.putScheduled(r.EventID, r)
	case *abi.EngineState:
		g.engine = r.Clone()
	}
}

// Records visits every live record except the engine counters, in canonical
// order. It is O(world) and used only by checkpoints, forks and full rehashes.
func (g *WorldGraph) Records(yield func(rec any)) {
	ids := sortedIDs(g.entities)
	for _, id := range ids {
		yield(g.entities[id])
	}
	for _, id := range ids {
		for c := g.outEdges[id].seek(""); ; c.next() {
			_, ed, ok := c.peek()
			if !ok {
				break
			}
			yield(ed.rel)
		}
	}
	for c := g.actors.seek(""); ; c.next() {
		_, a, ok := c.peek()
		if !ok {
			break
		}
		yield(a)
	}
	for c := g.queue.seek(""); ; c.next() {
		_, ev, ok := c.peek()
		if !ok {
			break
		}
		yield(ev)
	}
}

// EncodeRecord returns a record's hash key and canonical bytes appended to buf.
func EncodeRecord(buf []byte, rec any) (key string, out []byte) {
	switch r := rec.(type) {
	case *abi.Entity:
		return abi.EntityKey(r.ID), abi.AppendEntity(buf, r)
	case *abi.Relation:
		return abi.RelationKey(r.FromID, r.RelType, r.ToID), abi.AppendRelation(buf, r)
	case *abi.ActorRecord:
		return abi.ActorKey(r.ActorID), abi.AppendActor(buf, r)
	case *abi.ScheduledEvent:
		return abi.ScheduledEventKey(r.EventID), abi.AppendScheduledEvent(buf, r)
	case *abi.EngineState:
		return abi.EngineStateKey, abi.AppendEngineState(buf, r)
	}
	panic("store: not a state record")
}
