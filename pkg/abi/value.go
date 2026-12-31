// Package abi is the language-agnostic contract between the AGE core and
// cartridge runtimes: strict typed values, mutations, events, the canonical
// binary codec used by the state hash, and the Runtime interface.
package abi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ValueKind enumerates all legal deterministic values in game state and args.
// float64 is strictly prohibited; JSON unmarshaling uses json.Decoder.UseNumber()
// and rejects any number containing a decimal point, exponent, or int64 overflow.
type ValueKind uint8

const (
	ValNull ValueKind = iota
	ValBool
	ValInt64
	ValString
	ValList
	ValMap
)

func (k ValueKind) String() string {
	switch k {
	case ValNull:
		return "null"
	case ValBool:
		return "bool"
	case ValInt64:
		return "int"
	case ValString:
		return "string"
	case ValList:
		return "list"
	case ValMap:
		return "map"
	}
	return fmt.Sprintf("ValueKind(%d)", uint8(k))
}

// Value is the strict typed union for all game-state values. The zero Value is Null.
type Value struct {
	Kind   ValueKind
	Bool   bool
	Int64  int64
	String string
	List   []Value
	Map    map[string]Value // Encoded/iterated strictly in UTF-8 sorted key order
}

// ErrFloat is wrapped by every rejection of a non-integer JSON number.
var ErrFloat = errors.New("abi: floating-point numbers are not allowed")

// MaxDepth bounds the nesting of lists and maps in a Value.
const MaxDepth = 512

func Null() Value                  { return Value{} }
func Bool(b bool) Value            { return Value{Kind: ValBool, Bool: b} }
func Int(i int64) Value            { return Value{Kind: ValInt64, Int64: i} }
func Str(s string) Value           { return Value{Kind: ValString, String: s} }
func List(vs ...Value) Value       { return Value{Kind: ValList, List: vs} }
func Map(m map[string]Value) Value { return Value{Kind: ValMap, Map: m} }

// Clone returns a deep copy that shares no mutable storage with v.
func (v Value) Clone() Value {
	switch v.Kind {
	case ValList:
		out := make([]Value, len(v.List))
		for i, e := range v.List {
			out[i] = e.Clone()
		}
		v.List = out
	case ValMap:
		v.Map = CloneMap(v.Map)
	}
	return v
}

// CloneMap deep-copies a value map. The result is never nil.
func CloneMap(m map[string]Value) map[string]Value {
	out := make(map[string]Value, len(m))
	for k, e := range m {
		out[k] = e.Clone()
	}
	return out
}

// Equal reports whether two values are semantically identical.
func (v Value) Equal(o Value) bool {
	if v.Kind != o.Kind {
		return false
	}
	switch v.Kind {
	case ValBool:
		return v.Bool == o.Bool
	case ValInt64:
		return v.Int64 == o.Int64
	case ValString:
		return v.String == o.String
	case ValList:
		return slices.EqualFunc(v.List, o.List, Value.Equal)
	case ValMap:
		return maps.EqualFunc(v.Map, o.Map, Value.Equal)
	}
	return true
}

// Validate rejects unknown kinds, invalid UTF-8 and excessive nesting.
func (v Value) Validate() error { return v.validate(0) }

// ValidateAt is Validate for a value that will be stored depth levels deep.
func (v Value) ValidateAt(depth int) error { return v.validate(depth) }

// ValidateMap validates every key and value of m.
func ValidateMap(m map[string]Value) error { return Map(m).validate(0) }

func (v Value) validate(depth int) error {
	if depth > MaxDepth {
		return fmt.Errorf("abi: value nested deeper than %d", MaxDepth)
	}
	switch v.Kind {
	case ValNull, ValBool, ValInt64:
	case ValString:
		if !utf8.ValidString(v.String) {
			return errors.New("abi: string is not valid UTF-8")
		}
	case ValList:
		for i := range v.List {
			if err := v.List[i].validate(depth + 1); err != nil {
				return err
			}
		}
	case ValMap:
		for k, e := range v.Map {
			if !utf8.ValidString(k) {
				return errors.New("abi: map key is not valid UTF-8")
			}
			if err := e.validate(depth + 1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("abi: unknown value kind %d", v.Kind)
	}
	return nil
}

// MarshalJSON renders the value as plain JSON; ints keep full 64-bit precision.
func (v Value) MarshalJSON() ([]byte, error) { return v.appendJSON(nil, 0) }

func (v Value) appendJSON(b []byte, depth int) ([]byte, error) {
	if depth > MaxDepth {
		return nil, fmt.Errorf("abi: value nested deeper than %d", MaxDepth)
	}
	var err error
	switch v.Kind {
	case ValNull:
		return append(b, "null"...), nil
	case ValBool:
		return strconv.AppendBool(b, v.Bool), nil
	case ValInt64:
		return strconv.AppendInt(b, v.Int64, 10), nil
	case ValString:
		return appendJSONString(b, v.String)
	case ValList:
		b = append(b, '[')
		for i, e := range v.List {
			if i > 0 {
				b = append(b, ',')
			}
			if b, err = e.appendJSON(b, depth+1); err != nil {
				return nil, err
			}
		}
		return append(b, ']'), nil
	case ValMap:
		b = append(b, '{')
		for i, k := range sortedKeys(v.Map) {
			if i > 0 {
				b = append(b, ',')
			}
			if b, err = appendJSONString(b, k); err != nil {
				return nil, err
			}
			b = append(b, ':')
			if b, err = v.Map[k].appendJSON(b, depth+1); err != nil {
				return nil, err
			}
		}
		return append(b, '}'), nil
	}
	return nil, fmt.Errorf("abi: unknown value kind %d", v.Kind)
}

func appendJSONString(b []byte, s string) ([]byte, error) {
	if !utf8.ValidString(s) {
		return nil, errors.New("abi: string is not valid UTF-8")
	}
	q, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return append(b, q...), nil
}

// UnmarshalJSON decodes strictly: numbers must be plain int64 literals.
func (v *Value) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	out, err := decodeValue(dec, 0)
	if err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("abi: trailing data after JSON value")
	}
	*v = out
	return nil
}

func decodeValue(dec *json.Decoder, depth int) (Value, error) {
	if depth > MaxDepth {
		return Value{}, fmt.Errorf("abi: value nested deeper than %d", MaxDepth)
	}
	tok, err := dec.Token()
	if err != nil {
		return Value{}, err
	}
	switch t := tok.(type) {
	case nil:
		return Null(), nil
	case bool:
		return Bool(t), nil
	case string:
		return Str(t), nil
	case json.Number:
		if strings.ContainsAny(string(t), ".eE") {
			return Value{}, fmt.Errorf("%w: %s", ErrFloat, t)
		}
		i, err := strconv.ParseInt(string(t), 10, 64)
		if err != nil {
			return Value{}, fmt.Errorf("abi: number %s does not fit in int64", t)
		}
		return Int(i), nil
	case json.Delim:
		if t == '[' {
			list := []Value{}
			for dec.More() {
				e, err := decodeValue(dec, depth+1)
				if err != nil {
					return Value{}, err
				}
				list = append(list, e)
			}
			_, err := dec.Token()
			return Value{Kind: ValList, List: list}, err
		}
		m := map[string]Value{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return Value{}, err
			}
			k, ok := kt.(string)
			if !ok {
				return Value{}, fmt.Errorf("abi: bad object key %v", kt)
			}
			if _, dup := m[k]; dup {
				return Value{}, fmt.Errorf("abi: duplicate object key %q", k)
			}
			if m[k], err = decodeValue(dec, depth+1); err != nil {
				return Value{}, err
			}
		}
		_, err := dec.Token()
		return Map(m), err
	}
	return Value{}, fmt.Errorf("abi: unexpected JSON token %v", tok)
}

func sortedKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}
