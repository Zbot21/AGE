package abi

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
)

func TestValueJSONPreservesInt64(t *testing.T) {
	for _, n := range []int64{0, -1, 1<<53 - 1, 1<<53 + 1, -(1<<53 + 1), 9007199254740993, math.MaxInt64, math.MinInt64} {
		in := Map(map[string]Value{"n": Int(n), "l": List(Int(n), Null(), Bool(true), Str("é\"<"))})
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		var out Value
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		if !out.Equal(in) || out.Map["n"].Int64 != n {
			t.Errorf("%d came back as %s", n, b)
		}
	}
}

func TestValueJSONRejectsFloats(t *testing.T) {
	for _, s := range []string{`1.0`, `0.5`, `1e3`, `1E3`, `-2.5e-1`, `[1,2.0]`, `{"a":{"b":[1e0]}}`} {
		var v Value
		if err := json.Unmarshal([]byte(s), &v); !errors.Is(err, ErrFloat) {
			t.Errorf("%s: got %v, want ErrFloat", s, err)
		}
		// The same must hold when a Value sits inside an ABI struct.
		var r ActionRequest
		if err := json.Unmarshal([]byte(`{"args":{"x":`+s+`}}`), &r); !errors.Is(err, ErrFloat) {
			t.Errorf("args %s: got %v, want ErrFloat", s, err)
		}
	}
	for _, s := range []string{`9223372036854775808`, `-9223372036854775809`, `{"a":1,"a":2}`, `1 2`, `[1`} {
		var v Value
		if err := v.UnmarshalJSON([]byte(s)); err == nil {
			t.Errorf("%s was accepted as %v", s, v)
		}
	}
}

func TestValueValidate(t *testing.T) {
	deep := Null()
	for range MaxDepth + 1 {
		deep = List(deep)
	}
	for name, v := range map[string]Value{"utf8": Str("\xff"), "key": Map(map[string]Value{"\xff": Null()}), "kind": {Kind: 99}, "deep": deep} {
		if v.Validate() == nil {
			t.Errorf("%s: invalid value accepted", name)
		}
	}
}

func TestCanonicalValueEncoding(t *testing.T) {
	// {"a": [null, true, -1], "b": "hi"} written out by hand from Section 2.2.
	v := Map(map[string]Value{"b": Str("hi"), "a": List(Null(), Bool(true), Int(-1))})
	want := []byte{
		0x05, 0, 0, 0, 2,
		0, 0, 0, 1, 'a', 0x04, 0, 0, 0, 3, 0x00, 0x01, 1, 0x02, 255, 255, 255, 255, 255, 255, 255, 255,
		0, 0, 0, 1, 'b', 0x03, 0, 0, 0, 2, 'h', 'i',
	}
	if got := AppendValue(nil, v); !bytes.Equal(got, want) {
		t.Fatalf("got  %x\nwant %x", got, want)
	}
	back, err := DecodeValue(want)
	if err != nil || !back.Equal(v) {
		t.Fatalf("decode: %v %v", back, err)
	}
	for i := range want {
		if _, err := DecodeValue(want[:i]); err == nil {
			t.Errorf("truncation at %d accepted", i)
		}
	}
	if _, err := DecodeValue(append(want, 0)); err == nil {
		t.Error("trailing byte accepted")
	}
}

func TestRecordRoundTrip(t *testing.T) {
	m := map[string]Value{"k": Int(1 << 60)}
	recs := []any{
		&Entity{ID: "e", Kind: "k", OwnerRole: "o", Tags: []string{"a", "b"}, Props: m},
		&Relation{FromID: "a", RelType: "r", ToID: "b", Meta: m},
		&ActorRecord{ActorID: "p", Role: "player", EntityID: "e", Active: true},
		&ScheduledEvent{EventID: "s", DueTime: math.MaxUint64, ScheduledSeq: 2, HookName: "h", TargetEntityID: "e", CausedBy: []string{"c", "a"}, Payload: m},
		&EngineState{ScheduledSeq: 1, AllocSeq: 2, EventSeq: 3, PromptSteps: map[string]uint64{"p": 4, "q": 5}},
	}
	for _, rec := range recs {
		var b []byte
		switch r := rec.(type) {
		case *Entity:
			b = AppendEntity(nil, r)
		case *Relation:
			b = AppendRelation(nil, r)
		case *ActorRecord:
			b = AppendActor(nil, r)
		case *ScheduledEvent:
			b = AppendScheduledEvent(nil, r)
		case *EngineState:
			b = AppendEngineState(nil, r)
		}
		got, err := DecodeRecord(b)
		if err != nil || !reflect.DeepEqual(got, rec) {
			t.Errorf("%T: got %+v, %v", rec, got, err)
		}
	}
}

func FuzzDecodeRecord(f *testing.F) {
	f.Add(AppendEntity(nil, &Entity{ID: "e", Tags: []string{"t"}, Props: map[string]Value{"a": List(Int(1))}}))
	f.Fuzz(func(t *testing.T, b []byte) { DecodeRecord(b) })
}
