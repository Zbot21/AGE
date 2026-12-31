package abi

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
)

// Canonical value type tags (Section 2.2).
const (
	tagNull   = 0x00
	tagBool   = 0x01
	tagInt64  = 0x02
	tagString = 0x03
	tagList   = 0x04
	tagMap    = 0x05
)

// Canonical record tags (Section 2.2). TagEvent frames chronicle events inside
// events_hash; events are not part of the state tree.
const (
	TagEntity         = 0x10
	TagRelation       = 0x11
	TagActor          = 0x12
	TagScheduledEvent = 0x13
	TagEngineState    = 0x14
	TagEvent          = 0x15
)

// EngineStateKey is the record key of the hashed engine counters.
const EngineStateKey = "M:engine"

// EngineState holds the persistent engine counters that carry across steps.
type EngineState struct {
	ScheduledSeq uint64            `json:"scheduled_seq"`
	AllocSeq     uint64            `json:"alloc_seq"`
	EventSeq     uint64            `json:"event_seq"`
	PromptSteps  map[string]uint64 `json:"prompt_steps"`
}

// Clone copies the state including its prompt map.
func (s EngineState) Clone() EngineState {
	s.PromptSteps = maps.Clone(s.PromptSteps)
	return s
}

// Record keys.
func EntityKey(id string) string         { return "E:" + id }
func ActorKey(id string) string          { return "A:" + id }
func ScheduledEventKey(id string) string { return "S:" + id }

// RelationID is the unprefixed identity of an edge; it is also the form used
// in DirtySet.RelationKeys.
func RelationID(from, relType, to string) string { return from + "\x00" + relType + "\x00" + to }

func RelationKey(from, relType, to string) string { return "R:" + RelationID(from, relType, to) }

func appendU64(b []byte, n uint64) []byte { return binary.BigEndian.AppendUint64(b, n) }
func appendU32(b []byte, n int) []byte    { return binary.BigEndian.AppendUint32(b, uint32(n)) }

func appendStr(b []byte, s string) []byte { return append(appendU32(b, len(s)), s...) }

func appendStrs(b []byte, ss []string) []byte {
	b = appendU32(b, len(ss))
	for _, s := range ss {
		b = appendStr(b, s)
	}
	return b
}

func appendBool(b []byte, v bool) []byte {
	if v {
		return append(b, 1)
	}
	return append(b, 0)
}

// AppendValue appends the canonical length-prefixed encoding of v.
func AppendValue(b []byte, v Value) []byte {
	switch v.Kind {
	case ValBool:
		return appendBool(append(b, tagBool), v.Bool)
	case ValInt64:
		return appendU64(append(b, tagInt64), uint64(v.Int64))
	case ValString:
		return appendStr(append(b, tagString), v.String)
	case ValList:
		b = appendU32(append(b, tagList), len(v.List))
		for _, e := range v.List {
			b = AppendValue(b, e)
		}
		return b
	case ValMap:
		return AppendMap(b, v.Map)
	}
	return append(b, tagNull)
}

// AppendMap appends m as a canonical Map value (tag 0x05 included).
func AppendMap(b []byte, m map[string]Value) []byte {
	b = appendU32(append(b, tagMap), len(m))
	for _, k := range sortedKeys(m) {
		b = AppendValue(appendStr(b, k), m[k])
	}
	return b
}

func AppendEntity(b []byte, e *Entity) []byte {
	b = appendStr(append(b, TagEntity), e.ID)
	b = appendStr(b, e.Kind)
	b = appendStr(b, e.OwnerRole)
	b = appendStrs(b, e.Tags)
	return AppendMap(b, e.Props)
}

func AppendRelation(b []byte, r *Relation) []byte {
	b = appendStr(append(b, TagRelation), r.FromID)
	b = appendStr(b, r.RelType)
	b = appendStr(b, r.ToID)
	return AppendMap(b, r.Meta)
}

func AppendActor(b []byte, a *ActorRecord) []byte {
	b = appendStr(append(b, TagActor), a.ActorID)
	b = appendStr(b, a.Role)
	b = appendStr(b, a.EntityID)
	return appendBool(b, a.Active)
}

func AppendScheduledEvent(b []byte, s *ScheduledEvent) []byte {
	b = appendStr(append(b, TagScheduledEvent), s.EventID)
	b = appendU64(b, s.DueTime)
	b = appendU64(b, s.ScheduledSeq)
	b = appendStr(b, s.HookName)
	b = appendStr(b, s.TargetEntityID)
	b = appendStrs(b, s.CausedBy)
	return AppendMap(b, s.Payload)
}

func AppendEngineState(b []byte, s *EngineState) []byte {
	b = appendU64(append(b, TagEngineState), s.ScheduledSeq)
	b = appendU64(b, s.AllocSeq)
	b = appendU64(b, s.EventSeq)
	b = appendU32(b, len(s.PromptSteps))
	for _, k := range sortedKeys(s.PromptSteps) {
		b = appendU64(appendStr(b, k), s.PromptSteps[k])
	}
	return b
}

func AppendEvent(b []byte, e *Event) []byte {
	b = appendStr(append(b, TagEvent), e.EventID)
	b = appendStr(b, e.Type)
	b = appendStrs(b, e.Visibility)
	b = appendU64(b, uint64(e.Salience))
	b = appendStrs(b, e.CausedBy)
	return AppendMap(b, e.Payload)
}

// AppendEvents encodes a step's ordered event list, count-prefixed.
func AppendEvents(b []byte, evs []Event) []byte {
	b = appendU32(b, len(evs))
	for i := range evs {
		b = AppendEvent(b, &evs[i])
	}
	return b
}

var errCodec = errors.New("abi: malformed canonical encoding")

type reader struct {
	b   []byte
	err error
}

func (r *reader) take(n int) []byte {
	if r.err != nil || n < 0 || n > len(r.b) {
		r.err = errCodec
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *reader) byte() byte {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) bool() bool {
	b := r.byte()
	if b > 1 {
		r.err = errCodec
	}
	return b == 1
}

func (r *reader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}

// count reads a u32 element count; every element occupies at least one byte,
// so a count larger than the remaining input is malformed.
func (r *reader) count() int {
	b := r.take(4)
	if b == nil {
		return 0
	}
	n := int(binary.BigEndian.Uint32(b))
	if n > len(r.b) {
		r.err = errCodec
		return 0
	}
	return n
}

func (r *reader) str() string { return string(r.take(r.count())) }

func (r *reader) strs() []string {
	n := r.count()
	out := make([]string, 0, min(n, 1024))
	for i := 0; i < n && r.err == nil; i++ {
		out = append(out, r.str())
	}
	return out
}

func (r *reader) value(depth int) Value {
	if depth > MaxDepth+1 {
		r.err = errCodec
		return Value{}
	}
	switch r.byte() {
	case tagNull:
		return Null()
	case tagBool:
		return Bool(r.bool())
	case tagInt64:
		return Int(int64(r.u64()))
	case tagString:
		return Str(r.str())
	case tagList:
		n := r.count()
		out := make([]Value, 0, min(n, 1024))
		for i := 0; i < n && r.err == nil; i++ {
			out = append(out, r.value(depth+1))
		}
		return Value{Kind: ValList, List: out}
	case tagMap:
		n := r.count()
		out := make(map[string]Value, min(n, 1024))
		prev := ""
		for i := 0; i < n && r.err == nil; i++ {
			k := r.str()
			if i > 0 && k <= prev {
				r.err = errCodec
			}
			prev = k
			out[k] = r.value(depth + 1)
		}
		return Map(out)
	}
	r.err = errCodec
	return Value{}
}

func (r *reader) mapValue() map[string]Value {
	v := r.value(0)
	if v.Kind != ValMap {
		r.err = errCodec
	}
	return v.Map
}

func (r *reader) done() error {
	if r.err == nil && len(r.b) != 0 {
		return errCodec
	}
	return r.err
}

// DecodeValue parses a canonical encoding produced by AppendValue.
func DecodeValue(b []byte) (Value, error) {
	r := reader{b: b}
	v := r.value(0)
	return v, r.done()
}

// DecodeMap parses a canonical Map value.
func DecodeMap(b []byte) (map[string]Value, error) {
	r := reader{b: b}
	m := r.mapValue()
	return m, r.done()
}

// DecodeRecord parses any canonical state record and returns a *Entity,
// *Relation, *ActorRecord, *ScheduledEvent or *EngineState.
func DecodeRecord(b []byte) (any, error) {
	r := reader{b: b}
	var out any
	switch t := r.byte(); t {
	case TagEntity:
		out = &Entity{ID: r.str(), Kind: r.str(), OwnerRole: r.str(), Tags: r.strs(), Props: r.mapValue()}
	case TagRelation:
		out = &Relation{FromID: r.str(), RelType: r.str(), ToID: r.str(), Meta: r.mapValue()}
	case TagActor:
		out = &ActorRecord{ActorID: r.str(), Role: r.str(), EntityID: r.str(), Active: r.bool()}
	case TagScheduledEvent:
		out = &ScheduledEvent{EventID: r.str(), DueTime: r.u64(), ScheduledSeq: r.u64(), HookName: r.str(),
			TargetEntityID: r.str(), CausedBy: r.strs(), Payload: r.mapValue()}
	case TagEngineState:
		s := &EngineState{ScheduledSeq: r.u64(), AllocSeq: r.u64(), EventSeq: r.u64(), PromptSteps: map[string]uint64{}}
		for n := r.count(); n > 0 && r.err == nil; n-- {
			k := r.str()
			s.PromptSteps[k] = r.u64()
		}
		out = s
	default:
		return nil, fmt.Errorf("abi: unknown record tag 0x%02x", t)
	}
	return out, r.done()
}
