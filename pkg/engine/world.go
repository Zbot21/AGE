package engine

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

// world is the read-only face of an overlay given to cartridge code.
type world struct {
	ov         *store.Overlay
	step, time uint64
	kind       string
	connected  []string
	genesis    bool // step 0 is being made
}

func (w *world) Step() uint64                             { return w.step }
func (w *world) Time() uint64                             { return w.time }
func (w *world) StepKind() string                         { return w.kind }
func (w *world) GetEntity(id string) (*abi.Entity, bool)  { return w.ov.GetEntity(id) }
func (w *world) EntitiesByKind(kind string) []*abi.Entity { return w.ov.EntitiesByKind(kind) }
func (w *world) EntitiesByTag(tag string) []*abi.Entity   { return w.ov.EntitiesByTag(tag) }
func (w *world) OutEdges(fromID, relType string) []abi.Relation {
	return w.ov.OutEdges(fromID, relType)
}
func (w *world) InEdges(toID, relType string) []abi.Relation { return w.ov.InEdges(toID, relType) }
func (w *world) Actors() []abi.ActorRecord                   { return w.ov.Actors() }
func (w *world) ConnectedActors() []string                   { return slices.Clone(w.connected) }
func (w *world) NextScheduledTime() (uint64, bool)           { return w.ov.NextScheduledTime() }

// Genesis reports whether this is the world of step 0 before it is committed.
// Validating that takes work in proportion to the world, not to a step's changes.
func (w *world) Genesis() bool { return w.genesis }

func (w *world) ScheduledEvents() []abi.ScheduledEvent { return w.ov.ScheduledEvents() }

// execWorld is the world given to verbs and hooks. Only it can allocate IDs.
type execWorld struct {
	world
	issued map[string]bool // event IDs handed out and not yet used
}

func (w *execWorld) AllocID(prefix string) string { return w.ov.AllocID(prefix) }

func (w *execWorld) NextEventID() string {
	id := w.ov.NextEventID()
	if w.issued == nil {
		w.issued = map[string]bool{}
	}
	w.issued[id] = true
	return id
}

// subSeed derives SHA256(world_seed, step, phase, stable_key), truncated to its
// first 8 bytes. Fields are fixed-width or length-prefixed, so none can collide.
func subSeed(worldSeed, step uint64, phase, key string) uint64 {
	b := make([]byte, 0, 64)
	b = binary.BigEndian.AppendUint64(b, worldSeed)
	b = binary.BigEndian.AppendUint64(b, step)
	for _, s := range []string{phase, key} {
		b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
		b = append(b, s...)
	}
	sum := sha256.Sum256(b)
	return binary.BigEndian.Uint64(sum[:8])
}
