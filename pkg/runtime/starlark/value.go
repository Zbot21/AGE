package starlark

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"

	"github.com/Zbot21/AGE/pkg/abi"
)

// ---- ABI values to Starlark ----

// toStarlark converts one value. Lists and maps become frozen native ones, with
// map keys in sorted order so that iteration is deterministic.
func toStarlark(v abi.Value) starlark.Value {
	switch v.Kind {
	case abi.ValBool:
		return starlark.Bool(v.Bool)
	case abi.ValInt64:
		return starlark.MakeInt64(v.Int64)
	case abi.ValString:
		return starlark.String(v.String)
	case abi.ValList:
		elems := make([]starlark.Value, len(v.List))
		for i, e := range v.List {
			elems[i] = toStarlark(e)
		}
		l := starlark.NewList(elems)
		l.Freeze()
		return l
	case abi.ValMap:
		return toDict(v.Map)
	}
	return starlark.None
}

func toDict(m map[string]abi.Value) *starlark.Dict {
	d := starlark.NewDict(len(m))
	for _, k := range sortedKeys(m) {
		d.SetKey(starlark.String(k), toStarlark(m[k])) // cannot fail: new dict, string keys
	}
	d.Freeze()
	return d
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.Sort(ks)
	return ks
}

// ---- Starlark values to the ABI ----

// toValue converts a value leaving Starlark. Floats never cross.
func toValue(v starlark.Value) (abi.Value, error) { return toValueAt(v, 0) }

func toValueAt(v starlark.Value, depth int) (abi.Value, error) {
	if depth > abi.MaxDepth { // also what stops a list that contains itself
		return abi.Value{}, fmt.Errorf("value nested deeper than %d", abi.MaxDepth)
	}
	switch v := v.(type) {
	case starlark.NoneType:
		return abi.Null(), nil
	case starlark.Bool:
		return abi.Bool(bool(v)), nil
	case starlark.Int:
		i, ok := v.Int64()
		if !ok {
			return abi.Value{}, fmt.Errorf("integer %s does not fit in 64 bits", v)
		}
		return abi.Int(i), nil
	case starlark.Float:
		return abi.Value{}, fmt.Errorf("%w: %s", abi.ErrFloat, v)
	case starlark.String:
		return abi.Str(string(v)), nil
	case *props:
		return abi.Map(v.m), nil
	case *starlark.Dict:
		m, err := toMapAt(v, depth)
		return abi.Map(m), err
	case *starlark.List, starlark.Tuple, *lazyList:
		seq := v.(starlark.Indexable)
		out := make([]abi.Value, seq.Len())
		for i := range out {
			var err error
			if out[i], err = toValueAt(seq.Index(i), depth+1); err != nil {
				return abi.Value{}, err
			}
		}
		return abi.List(out...), nil
	}
	return abi.Value{}, fmt.Errorf("a %s cannot be stored; use None, bool, int, string, list or dict", v.Type())
}

// toMap converts a dict with string keys; nil and None give an empty map.
func toMap(v starlark.Value) (map[string]abi.Value, error) {
	switch v := v.(type) {
	case nil, starlark.NoneType:
		return map[string]abi.Value{}, nil
	case *props:
		return v.m, nil
	case *starlark.Dict:
		return toMapAt(v, 0)
	}
	return nil, fmt.Errorf("got %s, want dict", v.Type())
}

func toMapAt(d *starlark.Dict, depth int) (map[string]abi.Value, error) {
	m := make(map[string]abi.Value, d.Len())
	for _, kv := range d.Items() {
		k, ok := kv[0].(starlark.String)
		if !ok {
			return nil, fmt.Errorf("dict key %s is not a string", kv[0])
		}
		v, err := toValueAt(kv[1], depth+1)
		if err != nil {
			return nil, fmt.Errorf("at key %s: %w", k, err)
		}
		m[string(k)] = v
	}
	return m, nil
}

// elements lists the members of an iterable; nil and None give none.
func elements(v starlark.Value) ([]starlark.Value, error) {
	switch v.(type) {
	case nil, starlark.NoneType:
		return nil, nil
	}
	it, ok := v.(starlark.Iterable)
	if !ok {
		return nil, fmt.Errorf("got %s, want a list", v.Type())
	}
	return slices.Collect(starlark.Elements(it)), nil
}

func toStrings(v starlark.Value) ([]string, error) {
	vs, err := elements(v)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(vs))
	for i, e := range vs {
		s, ok := e.(starlark.String)
		if !ok {
			return nil, fmt.Errorf("element %d is a %s, want string", i, e.Type())
		}
		out[i] = string(s)
	}
	return out, nil
}

// ---- lazy read-only proxies ----

// record is a read-only view of one Go value. Nothing is copied or converted
// until a script asks for an attribute.
type record struct {
	kind *recordKind
	raw  any // always a pointer, or an interface holding one
}

type recordKind struct {
	name  string
	attrs map[string]func(r record) starlark.Value
}

func (r record) String() string        { return "<" + r.kind.name + ">" }
func (r record) Type() string          { return r.kind.name }
func (r record) Freeze()               {}
func (r record) Truth() starlark.Bool  { return true }
func (r record) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable: %s", r.kind.name) }
func (r record) AttrNames() []string   { return sortedKeys(r.kind.attrs) }
func (r record) Attr(name string) (starlark.Value, error) {
	if f := r.kind.attrs[name]; f != nil {
		return f(r), nil
	}
	return nil, nil
}

// CompareSameType compares the facts of the world by value, because every query
// returns new records. Anything else equals only itself.
func (r record) CompareSameType(op syntax.Token, y starlark.Value, _ int) (bool, error) {
	eq, other := false, y.(record).raw
	raw := r.raw
	if r.kind != y.(record).kind {
		raw = nil // equals nothing
	}
	switch a := raw.(type) {
	case nil:
	case *abi.Entity:
		b := other.(*abi.Entity)
		eq = a == b || a.ID == b.ID && a.Kind == b.Kind && a.OwnerRole == b.OwnerRole && slices.Equal(a.Tags, b.Tags) && abi.Map(a.Props).Equal(abi.Map(b.Props))
	case *abi.Relation:
		b := other.(*abi.Relation)
		eq = a.FromID == b.FromID && a.RelType == b.RelType && a.ToID == b.ToID && abi.Map(a.Meta).Equal(abi.Map(b.Meta))
	case *abi.ActorRecord:
		eq = *a == *other.(*abi.ActorRecord)
	case *abi.ActionRequest:
		b := other.(*abi.ActionRequest)
		eq = a == b || a.ActorID == b.ActorID && a.RequestID == b.RequestID && a.Verb == b.Verb && abi.Map(a.Args).Equal(abi.Map(b.Args))
	case abi.WorldReadOnly:
		eq = true // a script is only ever given one
	default:
		eq = a == other
	}
	switch op {
	case syntax.EQL:
		return eq, nil
	case syntax.NEQ:
		return !eq, nil
	}
	return false, fmt.Errorf("%s %s %s not implemented", r.Type(), op, y.Type())
}

type attrs = map[string]func(record) starlark.Value

// method exposes a builtin whose receiver is the record.
func method(name string, f func(r record, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error)) func(record) starlark.Value {
	b := starlark.NewBuiltin(name, func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		return f(b.Receiver().(record), args, kwargs)
	})
	return func(r record) starlark.Value { return b.BindReceiver(r) }
}

// lazyList is an immutable sequence that wraps each element when it is read.
type lazyList struct {
	n  int
	at func(i int) starlark.Value
}

func newList[T any](s []T, wrap func(*T) starlark.Value) *lazyList {
	return &lazyList{len(s), func(i int) starlark.Value { return wrap(&s[i]) }}
}

func stringList(s []string) *lazyList {
	return newList(s, func(p *string) starlark.Value { return starlark.String(*p) })
}

func (l *lazyList) String() string             { return fmt.Sprintf("<list of %d>", l.n) }
func (l *lazyList) Type() string               { return "read_only_list" }
func (l *lazyList) Freeze()                    {}
func (l *lazyList) Truth() starlark.Bool       { return l.n > 0 }
func (l *lazyList) Hash() (uint32, error)      { return 0, errors.New("unhashable: read_only_list") }
func (l *lazyList) Len() int                   { return l.n }
func (l *lazyList) Index(i int) starlark.Value { return l.at(i) }
func (l *lazyList) Iterate() starlark.Iterator { return &lazyIterator{l: l} }
func (l *lazyList) Has(y starlark.Value) (bool, error) {
	for i := range l.n {
		if eq, err := starlark.Equal(l.at(i), y); eq || err != nil {
			return eq, err
		}
	}
	return false, nil
}

func (l *lazyList) Slice(start, end, step int) starlark.Value {
	n := 0
	if step > 0 && end > start {
		n = (end-start-1)/step + 1
	} else if step < 0 && start > end {
		n = (start-end-1)/-step + 1
	}
	return &lazyList{n, func(i int) starlark.Value { return l.at(start + i*step) }}
}

type lazyIterator struct {
	l *lazyList
	i int
}

func (it *lazyIterator) Next(p *starlark.Value) bool {
	if it.i >= it.l.n {
		return false
	}
	*p = it.l.at(it.i)
	it.i++
	return true
}
func (it *lazyIterator) Done() {}

// props is a read-only dict over an entity's properties, iterated in key order.
type props struct{ m map[string]abi.Value }

func (p *props) String() string        { return toDict(p.m).String() }
func (p *props) Type() string          { return "read_only_dict" }
func (p *props) Freeze()               {}
func (p *props) Truth() starlark.Bool  { return len(p.m) > 0 }
func (p *props) Hash() (uint32, error) { return 0, errors.New("unhashable: read_only_dict") }
func (p *props) Len() int              { return len(p.m) }
func (p *props) Iterate() starlark.Iterator {
	return stringList(sortedKeys(p.m)).Iterate()
}

func (p *props) Get(k starlark.Value) (starlark.Value, bool, error) {
	s, ok := k.(starlark.String)
	if !ok {
		return nil, false, nil
	}
	v, ok := p.m[string(s)]
	if !ok {
		return nil, false, nil
	}
	return toStarlark(v), true, nil
}

func (p *props) Items() []starlark.Tuple {
	out := make([]starlark.Tuple, 0, len(p.m))
	for _, k := range sortedKeys(p.m) {
		out = append(out, starlark.Tuple{starlark.String(k), toStarlark(p.m[k])})
	}
	return out
}

func (p *props) CompareSameType(op syntax.Token, y starlark.Value, _ int) (bool, error) {
	eq := abi.Map(p.m).Equal(abi.Map(y.(*props).m))
	switch op {
	case syntax.EQL:
		return eq, nil
	case syntax.NEQ:
		return !eq, nil
	}
	return false, fmt.Errorf("%s %s %s not implemented", p.Type(), op, y.Type())
}

func (p *props) AttrNames() []string { return []string{"get", "items", "keys", "values"} }

func (p *props) Attr(name string) (starlark.Value, error) {
	list := func(f func(kv starlark.Tuple) starlark.Value) starlark.Value {
		return starlark.NewBuiltin(name, func(_ *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if err := starlark.UnpackPositionalArgs(name, args, kwargs, 0); err != nil {
				return nil, err
			}
			items := p.Items()
			out := make([]starlark.Value, len(items))
			for i, kv := range items {
				out[i] = f(kv)
			}
			return starlark.NewList(out), nil
		})
	}
	switch name {
	case "get":
		return propsGet.BindReceiver(p), nil
	case "keys":
		return list(func(kv starlark.Tuple) starlark.Value { return kv[0] }), nil
	case "values":
		return list(func(kv starlark.Tuple) starlark.Value { return kv[1] }), nil
	case "items":
		return list(func(kv starlark.Tuple) starlark.Value { return kv }), nil
	}
	return nil, nil
}

var propsGet = starlark.NewBuiltin("get", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var k, dflt starlark.Value = nil, starlark.None
	if err := starlark.UnpackPositionalArgs("get", args, kwargs, 1, &k, &dflt); err != nil {
		return nil, err
	}
	if v, ok, _ := b.Receiver().(*props).Get(k); ok {
		return v, nil
	}
	return dflt, nil
})

// propAt reads a dot-separated property path.
func propAt(m map[string]abi.Value, path string) (abi.Value, bool) {
	for {
		seg, rest, nested := strings.Cut(path, ".")
		v, ok := m[seg]
		if !ok || !nested {
			return v, ok
		}
		if v.Kind != abi.ValMap {
			return abi.Value{}, false
		}
		m, path = v.Map, rest
	}
}
