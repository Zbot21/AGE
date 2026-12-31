package store

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Zbot21/AGE/pkg/abi"
)

// Overlay stages uncommitted mutations on top of a WorldGraph without copying
// it. Every query answers as if the staged changes were applied. Work is
// proportional to the records touched: staging, savepoint rollback and commit
// never scan the base graph.
//
// In each dirty map a nil record is a tombstone for a deleted base record.
type Overlay struct {
	base *WorldGraph

	dirtyEntities  map[string]*abi.Entity
	dirtyEdges     map[string]*edge // by abi.RelationID
	dirtyActors    map[string]*abi.ActorRecord
	dirtyScheduled map[string]*abi.ScheduledEvent

	// Indexes over the live (non-tombstone) records in the dirty maps.
	kindIndex map[string]*sortedMap[*abi.Entity]
	tagIndex  map[string]*sortedMap[*abi.Entity]
	outEdges  map[string]*sortedMap[*edge]
	inEdges   map[string]*sortedMap[*edge]
	actors    sortedMap[*abi.ActorRecord]
	queue     sortedMap[*abi.ScheduledEvent]
	queueSkip string // every base queue entry ordered before this key is tombstoned

	engine  abi.EngineState
	journal []undo
	owned   map[string]struct{} // entities already cloned by the current Apply
}

type undoKind uint8

const (
	undoEntity undoKind = iota
	undoEdge
	undoActor
	undoScheduled
)

// undo records the overlay slot a write replaced; had is false if it was empty.
type undo struct {
	kind undoKind
	had  bool
	key  string
	ent  *abi.Entity
	ed   *edge
	act  *abi.ActorRecord
	ev   *abi.ScheduledEvent
}

// Savepoint marks a position that Rollback can return to.
type Savepoint struct {
	journal   int
	engine    abi.EngineState
	queueSkip string
}

// NewOverlay returns an empty overlay over base.
func NewOverlay(base *WorldGraph) *Overlay {
	return &Overlay{
		base:           base,
		dirtyEntities:  map[string]*abi.Entity{},
		dirtyEdges:     map[string]*edge{},
		dirtyActors:    map[string]*abi.ActorRecord{},
		dirtyScheduled: map[string]*abi.ScheduledEvent{},
		kindIndex:      map[string]*sortedMap[*abi.Entity]{},
		tagIndex:       map[string]*sortedMap[*abi.Entity]{},
		outEdges:       map[string]*sortedMap[*edge]{},
		inEdges:        map[string]*sortedMap[*edge]{},
		owned:          map[string]struct{}{},
		engine:         base.engine,
	}
}

// ---- engine counters ----

// Engine returns a copy of the staged engine counters.
func (o *Overlay) Engine() abi.EngineState { return o.engine.Clone() }

// SetEngine replaces the staged engine counters.
func (o *Overlay) SetEngine(s abi.EngineState) { o.engine = s.Clone() }

// ScheduledSeq is the last tie-breaker assigned to a scheduled event.
func (o *Overlay) ScheduledSeq() uint64 { return o.engine.ScheduledSeq }

// AllocID returns a fresh deterministic ID "<prefix>_<n>".
func (o *Overlay) AllocID(prefix string) string {
	o.engine.AllocSeq++
	return prefix + "_" + strconv.FormatUint(o.engine.AllocSeq, 10)
}

// NextEventID returns a fresh deterministic chronicle event ID "ev_<n>".
func (o *Overlay) NextEventID() string {
	o.engine.EventSeq++
	return "ev_" + strconv.FormatUint(o.engine.EventSeq, 10)
}

// ---- savepoints and dirty sets ----

func (o *Overlay) Savepoint() Savepoint { return Savepoint{len(o.journal), o.engine, o.queueSkip} }

// Rollback undoes every change, including counter use, made since sp.
func (o *Overlay) Rollback(sp Savepoint) {
	for i := len(o.journal) - 1; i >= sp.journal; i-- {
		u := &o.journal[i]
		switch u.kind {
		case undoEntity:
			o.placeEntity(u.key, u.ent, u.had)
		case undoEdge:
			o.placeEdge(u.key, u.ed, u.had)
		case undoActor:
			o.placeActor(u.key, u.act, u.had)
		case undoScheduled:
			o.placeScheduled(u.key, u.ev, u.had)
		}
	}
	clear(o.journal[sp.journal:])
	o.journal = o.journal[:sp.journal]
	o.engine, o.queueSkip = sp.engine, sp.queueSkip
}

// DirtySince returns the sorted set of IDs touched after sp.
func (o *Overlay) DirtySince(sp Savepoint) abi.DirtySet {
	var d abi.DirtySet
	for i := sp.journal; i < len(o.journal); i++ {
		switch u := &o.journal[i]; u.kind {
		case undoEntity:
			d.EntityIDs = append(d.EntityIDs, u.key)
		case undoEdge:
			d.RelationKeys = append(d.RelationKeys, u.key)
		case undoActor:
			d.ActorIDs = append(d.ActorIDs, u.key)
		}
	}
	for _, s := range []*[]string{&d.EntityIDs, &d.RelationKeys, &d.ActorIDs} {
		slices.Sort(*s)
		*s = slices.Compact(*s)
	}
	return d
}

// Dirty returns the sorted set of all IDs touched in this overlay.
func (o *Overlay) Dirty() abi.DirtySet {
	return abi.DirtySet{
		EntityIDs:    sortedIDs(o.dirtyEntities),
		RelationKeys: sortedIDs(o.dirtyEdges),
		ActorIDs:     sortedIDs(o.dirtyActors),
	}
}

// DirtyActors is Dirty().ActorIDs alone.
func (o *Overlay) DirtyActors() []string { return sortedIDs(o.dirtyActors) }

func sortedIDs[V any](m map[string]V) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// ---- slot writes: put* journals the old slot, place* installs a new one ----

func (o *Overlay) putEntity(id string, e *abi.Entity) {
	old, had := o.dirtyEntities[id]
	o.journal = append(o.journal, undo{kind: undoEntity, key: id, ent: old, had: had})
	o.placeEntity(id, e, true)
}

func (o *Overlay) placeEntity(id string, e *abi.Entity, present bool) {
	if old := o.dirtyEntities[id]; old != nil {
		if e == nil || e.Kind != old.Kind {
			indexDelete(o.kindIndex, nil, old.Kind, id)
		}
		for _, t := range old.Tags {
			if e == nil || !hasTag(e.Tags, t) {
				indexDelete(o.tagIndex, nil, t, id)
			}
		}
	}
	if !present {
		delete(o.dirtyEntities, id)
		return
	}
	o.dirtyEntities[id] = e
	if e != nil {
		indexSet(o.kindIndex, nil, e.Kind, id, e)
		for _, t := range e.Tags {
			indexSet(o.tagIndex, nil, t, id, e)
		}
	}
}

func (o *Overlay) putEdge(id string, ed *edge) {
	old, had := o.dirtyEdges[id]
	o.journal = append(o.journal, undo{kind: undoEdge, key: id, ed: old, had: had})
	o.placeEdge(id, ed, true)
}

func (o *Overlay) placeEdge(id string, ed *edge, present bool) {
	if old := o.dirtyEdges[id]; old != nil && ed == nil {
		indexDelete(o.outEdges, nil, old.rel.FromID, outKey(old.rel))
		indexDelete(o.inEdges, nil, old.rel.ToID, inKey(old.rel))
	}
	if !present {
		delete(o.dirtyEdges, id)
		return
	}
	o.dirtyEdges[id] = ed
	if ed != nil {
		indexSet(o.outEdges, nil, ed.rel.FromID, outKey(ed.rel), ed)
		indexSet(o.inEdges, nil, ed.rel.ToID, inKey(ed.rel), ed)
	}
}

func (o *Overlay) putActor(id string, a *abi.ActorRecord) {
	old, had := o.dirtyActors[id]
	o.journal = append(o.journal, undo{kind: undoActor, key: id, act: old, had: had})
	o.placeActor(id, a, true)
}

func (o *Overlay) placeActor(id string, a *abi.ActorRecord, present bool) {
	if !present {
		delete(o.dirtyActors, id)
		o.actors.delete(id)
		return
	}
	o.dirtyActors[id] = a
	o.actors.set(id, a)
}

func (o *Overlay) putScheduled(id string, ev *abi.ScheduledEvent) {
	old, had := o.dirtyScheduled[id]
	o.journal = append(o.journal, undo{kind: undoScheduled, key: id, ev: old, had: had})
	o.placeScheduled(id, ev, true)
}

func (o *Overlay) placeScheduled(id string, ev *abi.ScheduledEvent, present bool) {
	if old := o.dirtyScheduled[id]; old != nil {
		o.queue.delete(queueKey(old))
	}
	if !present {
		delete(o.dirtyScheduled, id)
		return
	}
	o.dirtyScheduled[id] = ev
	if ev != nil {
		o.queue.set(queueKey(ev), ev)
	}
}

// ---- queries ----

func (o *Overlay) GetEntity(id string) (*abi.Entity, bool) {
	e, dirty := o.dirtyEntities[id]
	if !dirty {
		e = o.base.entities[id]
	}
	return e, e != nil
}

func (o *Overlay) entityQuery(base, over *sortedMap[*abi.Entity]) []*abi.Entity {
	out := make([]*abi.Entity, 0, base.len()+over.len())
	var shadowed func(string, *abi.Entity) bool
	if len(o.dirtyEntities) > 0 {
		shadowed = func(id string, _ *abi.Entity) bool { _, d := o.dirtyEntities[id]; return d }
	}
	merge(base.seek(""), over.seek(""), shadowed, func(_ string, e *abi.Entity) bool {
		out = append(out, e)
		return true
	})
	return out
}

// EntitiesByKind returns the entities of one kind sorted by ID.
func (o *Overlay) EntitiesByKind(kind string) []*abi.Entity {
	return o.entityQuery(o.base.kindIndex[kind], o.kindIndex[kind])
}

// EntitiesByTag returns the entities carrying a tag sorted by ID.
func (o *Overlay) EntitiesByTag(tag string) []*abi.Entity {
	return o.entityQuery(o.base.tagIndex[tag], o.tagIndex[tag])
}

func (o *Overlay) edgeQuery(base, over *sortedMap[*edge], relType string) []*edge {
	prefix := ""
	if relType != "" {
		prefix = relType + "\x00"
	}
	var shadowed func(string, *edge) bool
	if len(o.dirtyEdges) > 0 {
		shadowed = func(_ string, ed *edge) bool { _, d := o.dirtyEdges[ed.id]; return d }
	}
	var out []*edge
	merge(base.seek(prefix), over.seek(prefix), shadowed, func(k string, ed *edge) bool {
		if !strings.HasPrefix(k, prefix) {
			return false
		}
		out = append(out, ed)
		return true
	})
	return out
}

func relations(eds []*edge) []abi.Relation {
	out := make([]abi.Relation, len(eds))
	for i, ed := range eds {
		out[i] = *ed.rel
	}
	return out
}

// OutEdges returns edges leaving fromID sorted by (RelType, ToID). An empty
// relType selects every type.
func (o *Overlay) OutEdges(fromID, relType string) []abi.Relation {
	return relations(o.edgeQuery(o.base.outEdges[fromID], o.outEdges[fromID], relType))
}

// InEdges returns edges entering toID sorted by (RelType, FromID). An empty
// relType selects every type.
func (o *Overlay) InEdges(toID, relType string) []abi.Relation {
	return relations(o.edgeQuery(o.base.inEdges[toID], o.inEdges[toID], relType))
}

func (o *Overlay) getEdge(id, from, relType, to string) *edge {
	if ed, dirty := o.dirtyEdges[id]; dirty {
		return ed
	}
	ed, _ := o.base.outEdges[from].get(relType + "\x00" + to)
	return ed
}

// GetActor returns one actor record.
func (o *Overlay) GetActor(id string) (*abi.ActorRecord, bool) {
	a, dirty := o.dirtyActors[id]
	if !dirty {
		a, _ = o.base.actors.get(id)
	}
	return a, a != nil
}

// Actors returns every actor record sorted by ActorID.
func (o *Overlay) Actors() []abi.ActorRecord {
	out := make([]abi.ActorRecord, 0, o.base.actors.n+o.actors.n)
	merge(o.base.actors.seek(""), o.actors.seek(""),
		func(id string, _ *abi.ActorRecord) bool { _, d := o.dirtyActors[id]; return d },
		func(_ string, a *abi.ActorRecord) bool { out = append(out, *a); return true })
	return out
}

func (o *Overlay) eachScheduled(yield func(ev *abi.ScheduledEvent) bool) {
	var shadowed func(string, *abi.ScheduledEvent) bool
	if len(o.dirtyScheduled) > 0 {
		shadowed = func(_ string, ev *abi.ScheduledEvent) bool { _, d := o.dirtyScheduled[ev.EventID]; return d }
	}
	merge(o.base.queue.seek(o.queueSkip), o.queue.seek(""), shadowed, func(_ string, ev *abi.ScheduledEvent) bool { return yield(ev) })
}

// ScheduledEvents returns the queue sorted by (due_time, scheduled_seq).
func (o *Overlay) ScheduledEvents() []abi.ScheduledEvent {
	var out []abi.ScheduledEvent
	o.eachScheduled(func(ev *abi.ScheduledEvent) bool { out = append(out, *ev); return true })
	return out
}

// PeekScheduled returns the next event to fire, if any.
func (o *Overlay) PeekScheduled() (next *abi.ScheduledEvent) {
	o.eachScheduled(func(ev *abi.ScheduledEvent) bool { next = ev; return false })
	return next
}

// NextScheduledTime returns the due time of the next event to fire.
func (o *Overlay) NextScheduledTime() (uint64, bool) {
	if ev := o.PeekScheduled(); ev != nil {
		return ev.DueTime, true
	}
	return 0, false
}

// HasScheduled reports whether an event ID is queued.
func (o *Overlay) HasScheduled(id string) bool {
	ev, dirty := o.dirtyScheduled[id]
	if !dirty {
		ev = o.base.scheduled[id]
	}
	return ev != nil
}

// PopScheduled removes and returns the head of the queue.
func (o *Overlay) PopScheduled() *abi.ScheduledEvent {
	ev := o.PeekScheduled()
	if ev == nil {
		return nil
	}
	o.putScheduled(ev.EventID, nil)
	o.queueSkip = max(o.queueSkip, queueKey(ev)) // ev was the head, so all base entries up to it are gone
	return ev
}

// ---- mutations ----

func validID(what, s string) error {
	if s == "" {
		return fmt.Errorf("%s is empty", what)
	}
	return validText(what, s)
}

func validText(what, s string) error {
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return fmt.Errorf("%s %q contains invalid UTF-8 or NUL", what, s)
	}
	return nil
}

func hasTag(tags []string, t string) bool {
	_, ok := slices.BinarySearch(tags, t)
	return ok
}

// Apply stages a batch atomically: if any mutation is invalid the overlay is
// left exactly as it was and an error is returned. Input values are copied.
func (o *Overlay) Apply(muts []abi.Mutation) error {
	sp := o.Savepoint()
	clear(o.owned)
	for i := range muts {
		if err := o.apply(&muts[i]); err != nil {
			o.Rollback(sp)
			return fmt.Errorf("mutation %d (%s): %w", i, muts[i].Op, err)
		}
	}
	return nil
}

func (o *Overlay) apply(m *abi.Mutation) error {
	depth := 0
	if m.Path != "" {
		depth = strings.Count(m.Path, ".") + 1
	}
	if err := m.Value.ValidateAt(depth); err != nil {
		return err
	}
	switch m.Op {
	case "create":
		return o.create(m)
	case "delete":
		return o.deleteEntity(m.EntityID)
	case "set_prop", "del_prop", "add", "add_tag", "del_tag", "set_owner":
		e, err := o.writable(m.EntityID)
		if err != nil {
			return err
		}
		return o.edit(e, m)
	case "link", "unlink", "set_rel_meta":
		return o.applyRelation(m)
	case "spawn_actor", "retire_actor":
		return o.applyActor(m)
	case "schedule_event", "cancel_event":
		return o.applyScheduled(m)
	}
	return errors.New("unknown op")
}

func (o *Overlay) create(m *abi.Mutation) error {
	if err := validID("entity_id", m.EntityID); err != nil {
		return err
	}
	if err := validID("kind", m.Kind); err != nil {
		return err
	}
	if err := validText("owner_role", m.OwnerRole); err != nil {
		return err
	}
	if _, exists := o.GetEntity(m.EntityID); exists {
		return fmt.Errorf("entity %q already exists", m.EntityID)
	}
	e := &abi.Entity{ID: m.EntityID, Kind: m.Kind, OwnerRole: m.OwnerRole, Tags: []string{}}
	switch m.Value.Kind {
	case abi.ValMap:
		e.Props = abi.CloneMap(m.Value.Map)
	case abi.ValNull:
		e.Props = map[string]abi.Value{}
	default:
		return fmt.Errorf("create value must be a map of props, got %s", m.Value.Kind)
	}
	if m.Tag != "" {
		if err := validText("tag", m.Tag); err != nil {
			return err
		}
		e.Tags = append(e.Tags, m.Tag)
	}
	o.putEntity(e.ID, e)
	o.owned[e.ID] = struct{}{}
	return nil
}

// deleteEntity removes the entity and every edge attached to it.
func (o *Overlay) deleteEntity(id string) error {
	if _, ok := o.GetEntity(id); !ok {
		return fmt.Errorf("entity %q does not exist", id)
	}
	for _, ed := range o.edgeQuery(o.base.outEdges[id], o.outEdges[id], "") {
		o.putEdge(ed.id, nil)
	}
	for _, ed := range o.edgeQuery(o.base.inEdges[id], o.inEdges[id], "") {
		o.putEdge(ed.id, nil)
	}
	o.putEntity(id, nil)
	delete(o.owned, id)
	return nil
}

// writable returns a private copy of the entity that this batch may edit. The
// copy is made once per batch, so readers holding earlier pointers are safe.
func (o *Overlay) writable(id string) (*abi.Entity, error) {
	e, ok := o.GetEntity(id)
	if !ok {
		return nil, fmt.Errorf("entity %q does not exist", id)
	}
	if _, mine := o.owned[id]; mine {
		return e, nil
	}
	c := *e
	c.Props = maps.Clone(e.Props)
	if c.Props == nil {
		c.Props = map[string]abi.Value{}
	}
	o.putEntity(id, &c)
	o.owned[id] = struct{}{}
	return &c, nil
}

func (o *Overlay) edit(e *abi.Entity, m *abi.Mutation) error {
	switch m.Op {
	case "set_prop":
		return editPath(e.Props, m.Path, func(abi.Value, bool) (abi.Value, bool, error) {
			return m.Value.Clone(), true, nil
		})
	case "del_prop":
		return editPath(e.Props, m.Path, func(abi.Value, bool) (abi.Value, bool, error) {
			return abi.Value{}, false, nil
		})
	case "add":
		return editPath(e.Props, m.Path, func(old abi.Value, ok bool) (abi.Value, bool, error) {
			if ok && old.Kind != abi.ValInt64 {
				return old, true, fmt.Errorf("add to %s value at %q", old.Kind, m.Path)
			}
			a, d := old.Int64, m.AddDelta
			if (d > 0 && a > math.MaxInt64-d) || (d < 0 && a < math.MinInt64-d) {
				return old, true, fmt.Errorf("add overflows int64 at %q", m.Path)
			}
			return abi.Int(a + d), true, nil
		})
	case "add_tag":
		if err := validID("tag", m.Tag); err != nil {
			return err
		}
		if i, ok := slices.BinarySearch(e.Tags, m.Tag); !ok {
			tags := make([]string, 0, len(e.Tags)+1)
			tags = append(append(append(tags, e.Tags[:i]...), m.Tag), e.Tags[i:]...)
			e.Tags = tags
			indexSet(o.tagIndex, nil, m.Tag, e.ID, e)
		}
	case "del_tag":
		if i, ok := slices.BinarySearch(e.Tags, m.Tag); ok {
			e.Tags = append(slices.Clone(e.Tags[:i]), e.Tags[i+1:]...)
			indexDelete(o.tagIndex, nil, m.Tag, e.ID)
		}
	case "set_owner":
		if err := validText("owner_role", m.OwnerRole); err != nil {
			return err
		}
		e.OwnerRole = m.OwnerRole
	}
	return nil
}

// editPath rewrites the value at a dot-separated path. props is private to the
// caller; nested maps may be shared with older versions, so each is copied.
func editPath(props map[string]abi.Value, path string, f func(old abi.Value, ok bool) (abi.Value, bool, error)) error {
	seg, rest, nested := strings.Cut(path, ".")
	if seg == "" || (nested && rest == "") {
		return fmt.Errorf("bad prop path %q", path)
	}
	if !utf8.ValidString(seg) {
		return errors.New("prop path is not valid UTF-8")
	}
	old, ok := props[seg]
	if nested {
		if ok && old.Kind != abi.ValMap {
			return fmt.Errorf("prop %q is a %s, not a map", seg, old.Kind)
		}
		child := maps.Clone(old.Map)
		if child == nil {
			child = map[string]abi.Value{}
		}
		if err := editPath(child, rest, f); err != nil {
			return err
		}
		if ok || len(child) > 0 { // deleting under a missing parent creates nothing
			props[seg] = abi.Map(child)
		}
		return nil
	}
	v, keep, err := f(old, ok)
	if err != nil {
		return err
	}
	if keep {
		props[seg] = v
	} else {
		delete(props, seg)
	}
	return nil
}

func (o *Overlay) applyRelation(m *abi.Mutation) error {
	d := m.Relation
	if d == nil {
		return errors.New("relation is missing")
	}
	if err := validID("rel_type", d.RelType); err != nil {
		return err
	}
	if err := abi.ValidateMap(d.Meta); err != nil {
		return err
	}
	id := abi.RelationID(d.FromID, d.RelType, d.ToID)
	old := o.getEdge(id, d.FromID, d.RelType, d.ToID)
	if m.Op == "link" {
		for _, end := range []string{d.FromID, d.ToID} {
			if _, ok := o.GetEntity(end); !ok {
				return fmt.Errorf("entity %q does not exist", end)
			}
		}
	} else if old == nil {
		return fmt.Errorf("relation %s -%s-> %s does not exist", d.FromID, d.RelType, d.ToID)
	}
	if m.Op == "unlink" {
		o.putEdge(id, nil)
		return nil
	}
	o.putEdge(id, &edge{id, &abi.Relation{FromID: d.FromID, RelType: d.RelType, ToID: d.ToID, Meta: abi.CloneMap(d.Meta)}})
	return nil
}

func (o *Overlay) applyActor(m *abi.Mutation) error {
	if m.Actor == nil {
		return errors.New("actor is missing")
	}
	a := *m.Actor
	old, exists := o.GetActor(a.ActorID)
	if m.Op == "retire_actor" {
		if !exists {
			return fmt.Errorf("actor %q does not exist", a.ActorID)
		}
		a = *old
		a.Active = false
		o.putActor(a.ActorID, &a)
		return nil
	}
	if err := validID("actor_id", a.ActorID); err != nil {
		return err
	}
	if err := validID("role", a.Role); err != nil {
		return err
	}
	if err := validText("entity_id", a.EntityID); err != nil {
		return err
	}
	if exists && old.Active {
		return fmt.Errorf("actor %q is already active", a.ActorID)
	}
	a.Active = true
	o.putActor(a.ActorID, &a)
	return nil
}

func (o *Overlay) applyScheduled(m *abi.Mutation) error {
	if m.Scheduled == nil {
		return errors.New("scheduled event is missing")
	}
	ev := *m.Scheduled
	if m.Op == "cancel_event" {
		if !o.HasScheduled(ev.EventID) {
			return fmt.Errorf("scheduled event %q does not exist", ev.EventID)
		}
		o.putScheduled(ev.EventID, nil)
		return nil
	}
	o.engine.ScheduledSeq++
	ev.ScheduledSeq = o.engine.ScheduledSeq
	if ev.EventID == "" {
		ev.EventID = "sch_" + strconv.FormatUint(ev.ScheduledSeq, 10)
	}
	for _, f := range [][2]string{{"event_id", ev.EventID}, {"hook_name", ev.HookName}} {
		if err := validID(f[0], f[1]); err != nil {
			return err
		}
	}
	if err := validText("target_entity_id", ev.TargetEntityID); err != nil {
		return err
	}
	for _, id := range ev.CausedBy {
		if err := validID("caused_by", id); err != nil {
			return err
		}
	}
	ev.CausedBy = append([]string{}, ev.CausedBy...)
	if err := abi.ValidateMap(ev.Payload); err != nil {
		return err
	}
	if o.HasScheduled(ev.EventID) {
		return fmt.Errorf("scheduled event %q already exists", ev.EventID)
	}
	ev.Payload = abi.CloneMap(ev.Payload)
	o.putScheduled(ev.EventID, &ev)
	return nil
}

// ---- commit ----

// Change is one record's new committed image. Rec is nil when it was deleted.
type Change struct {
	Tag byte   // abi.TagEntity, TagRelation, TagActor, TagScheduledEvent or TagEngineState
	ID  string // entity, relation, actor or scheduled-event ID
	Rec any
}

// Key returns the canonical hash key of the changed record.
func (c Change) Key() string {
	switch c.Tag {
	case abi.TagEntity:
		return abi.EntityKey(c.ID)
	case abi.TagRelation:
		return "R:" + c.ID
	case abi.TagActor:
		return abi.ActorKey(c.ID)
	case abi.TagScheduledEvent:
		return abi.ScheduledEventKey(c.ID)
	}
	return abi.EngineStateKey
}

// Changes lists every dirty record, plus the engine counters, in canonical order.
func (o *Overlay) Changes() []Change {
	out := make([]Change, 0, len(o.dirtyEntities)+len(o.dirtyEdges)+len(o.dirtyActors)+len(o.dirtyScheduled)+1)
	for _, id := range sortedIDs(o.dirtyEntities) {
		c := Change{Tag: abi.TagEntity, ID: id}
		if e := o.dirtyEntities[id]; e != nil {
			c.Rec = e
		}
		out = append(out, c)
	}
	for _, id := range sortedIDs(o.dirtyEdges) {
		c := Change{Tag: abi.TagRelation, ID: id}
		if ed := o.dirtyEdges[id]; ed != nil {
			c.Rec = ed.rel
		}
		out = append(out, c)
	}
	for _, id := range sortedIDs(o.dirtyActors) {
		out = append(out, Change{abi.TagActor, id, o.dirtyActors[id]})
	}
	for _, id := range sortedIDs(o.dirtyScheduled) {
		c := Change{Tag: abi.TagScheduledEvent, ID: id}
		if ev := o.dirtyScheduled[id]; ev != nil {
			c.Rec = ev
		}
		out = append(out, c)
	}
	eng := o.engine.Clone()
	return append(out, Change{Tag: abi.TagEngineState, Rec: &eng})
}

// Commit folds the staged changes into the base graph in O(dirty). The overlay
// must not be used afterwards.
func (o *Overlay) Commit() {
	g := o.base
	for id, ed := range o.dirtyEdges {
		if ed != nil {
			g.putRelation(ed)
		} else {
			from, relType, to := splitRelationID(id)
			g.deleteRelation(&abi.Relation{FromID: from, RelType: relType, ToID: to})
		}
	}
	for id, e := range o.dirtyEntities {
		g.putEntity(id, e)
	}
	for _, a := range o.dirtyActors {
		g.putActor(a)
	}
	for id, ev := range o.dirtyScheduled {
		g.putScheduled(id, ev)
	}
	g.engine = o.engine.Clone()
}

func splitRelationID(id string) (from, relType, to string) {
	p := strings.SplitN(id, "\x00", 3)
	return p[0], p[1], p[2]
}
