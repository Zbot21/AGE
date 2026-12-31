package starlark

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"go.starlark.net/starlark"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

type obj = map[string]abi.Value

func files(src map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for name, s := range src {
		fsys[name] = &fstest.MapFile{Data: []byte(s)}
	}
	return fsys
}

func loadSrc(t *testing.T, src string) engine.Cartridge {
	t.Helper()
	c, err := LoadFS(files(map[string]string{"cartridge.star": src}), nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// testWorld is a world outside any engine.
type testWorld struct{ *store.Overlay }

func (w testWorld) Step() uint64              { return 7 }
func (w testWorld) Time() uint64              { return 9 }
func (w testWorld) StepKind() string          { return "turn" }
func (w testWorld) ConnectedActors() []string { return nil }

func newWorld(t testing.TB, ms ...abi.Mutation) testWorld {
	t.Helper()
	ov := store.NewOverlay(store.NewWorldGraph())
	if err := ov.Apply(ms); err != nil {
		t.Fatal(err)
	}
	return testWorld{ov}
}

// basics declares the parts every cartridge must have.
const basics = `
def _gate(world, pending, controls):
    return gate.run("turn", 1, requests = pending, awaited = {a.actor_id: ["go", "slow"] for a in world.actors()}) if pending else gate.wait({a.actor_id: ["go", "slow"] for a in world.actors()})
def _view(ctx, world):
    return lens.view()
`

// eval runs an expression inside a hook and returns what it puts in an event.
func eval(t *testing.T, w testWorld, body string) (starlark.Value, error) {
	t.Helper()
	c := loadSrc(t, basics+"def f(ctx, world):\n    "+strings.ReplaceAll(body, "\n", "\n    ")+
		"\ncartridge(name='t', version='1', check_gate=_gate, project_view=_view, hooks=[hook('f', f)])\n")
	seed := uint64(0)
	in := abi.ExecInput{Step: 7, Time: 9, StepKind: "turn", World: w}
	return call(c.Runtime.(*Runtime).hooks["f"], 1e6, &seed, execCtx(&in), record{worldKind, w})
}

func TestVersionMatchesGoMod(t *testing.T) {
	b, err := os.ReadFile("../../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	pinned, _, _ := strings.Cut(Version, "+")
	if !strings.Contains(string(b), "go.starlark.net "+pinned+"\n") {
		t.Errorf("Version %s does not name the interpreter pinned in go.mod", Version)
	}
}

func TestLoader(t *testing.T) {
	ok := basics + "cartridge(name='t', version='1', check_gate=_gate, project_view=_view)\n"
	good := map[string]string{
		"cartridge.star":  "load('lib/a.star', 'A')\nload('lib/deep/b.star', 'B')\n" + ok,
		"lib/a.star":      "load('deep/b.star', 'B')\nA = B + 1\n",
		"lib/deep/b.star": "load('../../c.star', 'C')\nB = C + 1\n",
		"c.star":          "C = 1\n",
		"notes.txt":       "never read",
	}
	a, err := LoadFS(files(good), obj{"n": abi.Int(3)})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Load(a.Bundle)
	if err != nil || a.Hash() != b.Hash() || strings.Contains(string(a.Bundle), "never read") || a.StarlarkVersion != Version {
		t.Fatalf("reloading the bundle: %v", err)
	}

	for name, tc := range map[string]struct {
		src  map[string]string
		want string
	}{
		"absolute":           {map[string]string{"cartridge.star": "load('/etc/x.star', 'x')"}, "must be relative"},
		"other library":      {map[string]string{"cartridge.star": "load('@other/messages.star', 'x')"}, "must be relative"},
		"unknown in library": {map[string]string{"cartridge.star": "load('@age/nope.star', 'x')"}, "no library module @age/nope.star"},
		"above library":      {map[string]string{"cartridge.star": "load('@age/../loader.go', 'x')"}, "must be relative"},
		"shadowed library":   {map[string]string{"cartridge.star": ok, "@age/messages.star": "messages = 1"}, "reserved for the library"},
		"module builtin":     {map[string]string{"cartridge.star": "x = module('x')"}, "undefined: module"},
		"bad bot":            {map[string]string{"cartridge.star": basics + "cartridge(name='t', version='1', check_gate=_gate, project_view=_view, bots={'b': 1})"}, "bots must map names to functions"},
		"escape":             {map[string]string{"cartridge.star": "load('a/../../x.star', 'x')"}, "leaves the cartridge"},
		"missing":            {map[string]string{"cartridge.star": "load('x.star', 'x')"}, "no file x.star"},
		"cycle":              {map[string]string{"cartridge.star": "load('a.star', 'x')", "a.star": "load('b.star', 'x')", "b.star": "load('a.star', 'x')"}, "load cycle"},
		"no main":            {map[string]string{"a.star": ""}, "no file cartridge.star"},
		"no declaration":     {map[string]string{"cartridge.star": "x = 1"}, "does not call cartridge"},
		"twice":              {map[string]string{"cartridge.star": ok + strings.TrimPrefix(ok, basics)}, "called twice"},
		"module declares":    {map[string]string{"cartridge.star": "load('a.star', 'x')", "a.star": ok}, "only cartridge.star"},
		"math":               {map[string]string{"cartridge.star": "x = math.floor(1)"}, "undefined: math"},
		"time":               {map[string]string{"cartridge.star": "x = time.now()"}, "undefined: time"},
		"open":               {map[string]string{"cartridge.star": "x = open('f')"}, "undefined: open"},
		"print":              {map[string]string{"cartridge.star": "print('x')"}, "print is not available"},
		"endless module":     {map[string]string{"cartridge.star": "def f():\n    while True:\n        pass\nf()"}, "too many steps"},
		"hook without kind":  {map[string]string{"cartridge.star": basics + "cartridge(name='t', version='1', check_gate=_gate, project_view=_view, on_step_end=[hook('h', _view)])"}, "step_kinds is required"},
		"same hook twice":    {map[string]string{"cartridge.star": basics + "cartridge(name='t', version='1', check_gate=_gate, project_view=_view, hooks=[hook('h', _view), hook('h', _view)])"}, "declared twice"},
		"missing resolver":   {map[string]string{"cartridge.star": basics + "cartridge(name='t', version='1', check_gate=_gate, project_view=_view, verbs=[verb('v', _view, roles=['r'], params=[param.dynamic_enum('x', 'nope')])])"}, "no resolver"},
		"bad staleness":      {map[string]string{"cartridge.star": "verb('v', len, roles=['r'], staleness='never')"}, "unknown staleness"},
		"unknown keyword":    {map[string]string{"cartridge.star": basics + "cartridge(name='t', version='1', check_gate=_gate, project_view=_view, chek=1)"}, "unexpected keyword"},
	} {
		if _, err := LoadFS(files(tc.src), nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error about %q", name, err, tc.want)
		}
	}
	for _, b := range [][]byte{nil, {1, 2, 3}, abi.AppendValue(nil, abi.Str("x")), abi.AppendValue(nil, abi.Map(obj{})),
		abi.AppendValue(nil, abi.Map(obj{"files": abi.Map(obj{"cartridge.star": abi.Int(1)}), "config": abi.Map(nil)}))} {
		if _, err := Load(b); err == nil {
			t.Errorf("loaded bundle %x", b)
		}
	}
}

func TestFixedPoint(t *testing.T) {
	big := int64(math.MaxInt64)
	for _, tc := range []struct {
		expr string
		want int64
	}{
		{"fx.mul(7, 3, 2)", 10}, {"fx.mul(-7, 3, 2)", -10}, {"fx.mul(7, -3, 2)", -10}, {"fx.mul(-7, -3, 2)", 10},
		{"fx.div(7, 2, 1)", 3}, {"fx.div(-7, 2, 1)", -3}, {"fx.div(7, -2, 1)", -3}, {"fx.div(-7, -2, 1)", 3},
		{"fx.div(1, 3, 1000)", 333}, {"fx.div(-1, 3, 1000)", -333}, {"fx.mul(-1, 1, 1000)", 0},
		{fmt.Sprintf("fx.mul(%d, 1000, 1000)", big), big}, {fmt.Sprintf("fx.div(%d, 1000, 1000)", big), big},
	} {
		v, err := eval(t, newWorld(t), "return "+tc.expr)
		if err != nil || v.String() != fmt.Sprint(tc.want) {
			t.Errorf("%s = %v, %v; want %d", tc.expr, v, err, tc.want)
		}
	}
	for expr, want := range map[string]string{"fx.div(1, 0, 10)": "division by zero", "fx.mul(1, 1, 0)": "scale must be positive", "fx.mul(1.5, 1, 1)": "got float"} {
		if _, err := eval(t, newWorld(t), "return "+expr); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", expr, err, want)
		}
	}
}

func TestValuesCrossingTheBoundary(t *testing.T) {
	w := newWorld(t, abi.Mutation{Op: "create", EntityID: "e", Kind: "k", Value: abi.Map(obj{
		"n": abi.Int(math.MinInt64), "deep": abi.Map(obj{"b": abi.Bool(true), "a": abi.List(abi.Null(), abi.Str("é"))})})})
	v, err := eval(t, w, `return mut.set_prop("x", "copy", {"all": world.get_entity("e").props, "t": (1, 2)})`)
	if err != nil {
		t.Fatal(err)
	}
	e, _ := w.GetEntity("e")
	want := abi.Map(obj{"all": abi.Map(e.Props), "t": abi.List(abi.Int(1), abi.Int(2))})
	if got := v.(record).raw.(*abi.Mutation).Value; !got.Equal(want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	for body, want := range map[string]string{
		`return mut.set_prop("x", "p", 0.5)`:                    "floating-point",
		`return mut.set_prop("x", "p", [{"a": 4 / 2}])`:         "floating-point",
		`return mut.create("x", "k", {"p": 1.0})`:               "floating-point",
		`return mut.schedule_event("h", 1.0)`:                   "got float",
		`return mut.schedule_event("h", -1)`:                    "not a valid time",
		`return mut.add("x", "p", 1.0)`:                         "float",
		`return evt.public("k", {"p": 1.0})`:                    "floating-point",
		`return mut.set_prop("x", "p", 1 << 63)`:                "64 bits",
		`return mut.set_prop("x", "p", {1: 2})`:                 "not a string",
		`return mut.set_prop("x", "p", set([1]))`:               "cannot be stored",
		"l = []\nl.append(l)\nreturn mut.set_prop('x', 'p', l)": "nested deeper",
		`world.get_entity("e").props["n"] = 1`:                  "does not support item assignment",
		`world.get_entity("e").props["deep"]["b"] = 1`:          "frozen",
		`world.get_entity("e").props["deep"]["a"].append(1)`:    "frozen",
		`world.get_entity("e").kind = "z"`:                      "can't assign",
		`return world.get_entity("e").props["nope"]`:            "not in",
		`return evt.scoped("k", {})`:                            "nobody would see",
	} {
		if _, err := eval(t, w, body); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want an error about %q", body, err, want)
		}
	}
	if _, err := eval(t, w, `return mut.set_prop("x", "p", 0.5)`); !errors.Is(err, abi.ErrFloat) {
		t.Errorf("%v does not wrap ErrFloat", err)
	}
}

func TestMutationsAndEvents(t *testing.T) {
	c := loadSrc(t, basics+`
def f(ctx, world):
    e = world.get_entity("e")
    return [
        mut.create("n", "k", {"a": 1}, tags = ["t"], owner_role = "r"),
        mut.delete(e), mut.set_prop(e, "a.b", [1]), mut.del_prop("e", "a"), mut.add(e, "hp", -2),
        [None, (mut.add_tag(e, "t"), [mut.del_tag(e, "t")])],
        mut.set_owner(e, "r"), mut.link(e, "rel", "n", {"w": 1}), mut.unlink(e, "rel", "n"), mut.set_rel_meta(e, "rel", "n", {}),
        mut.spawn_actor("p", "player", e), mut.retire_actor("p"),
        mut.schedule_event("f", ctx.time + 2, target_id = e, payload = {"x": True}, caused_by = ["c"], event_id = "s"), mut.cancel_event("s"),
        evt.emit("a"), evt.emit("b", {"p": 1}, visibility = ["actor:x"], salience = 90, caused_by = ["c1", "c2"]),
        evt.public("c", {}), evt.scoped("d", {}, actors = ["x"], roles = ["dm"]),
    ]
cartridge(name="t", version="1", check_gate=_gate, project_view=_view, hooks=[hook("f", f)])`)
	w := newWorld(t, abi.Mutation{Op: "create", EntityID: "e", Kind: "k"})
	out, err := c.Runtime.CallHook("f", abi.ExecInput{Time: 9, World: w})
	if err != nil {
		t.Fatal(err)
	}
	rel := func(meta obj) *abi.RelationDelta {
		return &abi.RelationDelta{FromID: "e", RelType: "rel", ToID: "n", Meta: meta}
	}
	want := []abi.Mutation{
		{Op: "create", EntityID: "n", Kind: "k", OwnerRole: "r", Value: abi.Map(obj{"a": abi.Int(1)})}, {Op: "add_tag", EntityID: "n", Tag: "t"},
		{Op: "delete", EntityID: "e"}, {Op: "set_prop", EntityID: "e", Path: "a.b", Value: abi.List(abi.Int(1))},
		{Op: "del_prop", EntityID: "e", Path: "a"}, {Op: "add", EntityID: "e", Path: "hp", AddDelta: -2},
		{Op: "add_tag", EntityID: "e", Tag: "t"}, {Op: "del_tag", EntityID: "e", Tag: "t"}, {Op: "set_owner", EntityID: "e", OwnerRole: "r"},
		{Op: "link", Relation: rel(obj{"w": abi.Int(1)})}, {Op: "unlink", Relation: rel(nil)}, {Op: "set_rel_meta", Relation: rel(obj{})},
		{Op: "spawn_actor", Actor: &abi.ActorRecord{ActorID: "p", Role: "player", EntityID: "e"}}, {Op: "retire_actor", Actor: &abi.ActorRecord{ActorID: "p"}},
		{Op: "schedule_event", Scheduled: &abi.ScheduledEvent{EventID: "s", DueTime: 11, HookName: "f", TargetEntityID: "e", CausedBy: []string{"c"}, Payload: obj{"x": abi.Bool(true)}}},
		{Op: "cancel_event", Scheduled: &abi.ScheduledEvent{EventID: "s"}},
	}
	for i := range max(len(want), len(out.Mutations)) {
		if i >= len(want) || i >= len(out.Mutations) || !reflect.DeepEqual(out.Mutations[i], want[i]) {
			t.Fatalf("mutation %d:\n got %+v\nwant %+v", i, out.Mutations[i], want[i])
		}
	}
	var got []string
	for _, ev := range out.Events {
		got = append(got, fmt.Sprint(ev.Type, ev.Visibility, ev.Salience, ev.CausedBy, len(ev.Payload)))
	}
	if want := []string{"a[public] 25 [] 0", "b[actor:x] 90 [c1 c2] 1", "c[public] 25 [] 0", "d[actor:x role:dm] 25 [] 0"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}

	for _, bad := range []string{`return "x"`, `return [1]`, `return world`, `return reject("no")`, `return {}`} {
		c := loadSrc(t, basics+"def f(ctx, world):\n    "+bad+"\ncartridge(name='t', version='1', check_gate=_gate, project_view=_view, hooks=[hook('f', f)])")
		if _, err := c.Runtime.CallHook("f", abi.ExecInput{World: w}); err == nil {
			t.Errorf("a hook may %s", bad)
		}
	}
}

// Every query returns new records, so they compare by what they say.
func TestRecordsCompareByValue(t *testing.T) {
	w := newWorld(t, abi.Mutation{Op: "create", EntityID: "a", Kind: "k"}, abi.Mutation{Op: "create", EntityID: "b", Kind: "k"},
		abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: "a", RelType: "r", ToID: "b", Meta: obj{"n": abi.Int(1)}}},
		abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: "b", RelType: "r", ToID: "a"}},
		abi.Mutation{Op: "spawn_actor", Actor: &abi.ActorRecord{ActorID: "p", Role: "x"}})
	v, err := eval(t, w, `
r, s = world.out_edges("a", "r")[0], world.out_edges("b", "r")[0]
a, b = world.get_entity("a"), world.get_entity("b")
return [r == world.out_edges("a", "r")[0], r in world.in_edges("b", "r"), r != s, r in world.out_edges("b", "r"),
    a == world.entities_by_kind("k")[0], a == b, world.actors()[0] == world.actors()[0], a in [b, a],
    world == world, ctx == ctx, a == None, a == r, evt.public("x") == evt.public("x"),
    lens.entity("e", "k", {}, tags = ["b", "a", "b"], owner_role = "o") == lens.entity("e", "k", {}, tags = ["a", "b"], owner_role = "o")]`)
	if want := "[True, True, True, False, True, False, True, True, True, True, False, False, False, True]"; err != nil || v.String() != want {
		t.Errorf("got %v, %v\nwant %s", v, err, want)
	}
	if _, err := eval(t, w, `return world.get_entity("a") < world.get_entity("b")`); err == nil {
		t.Error("entities have an order")
	}
}

func TestRuntimeAnswersAreComplete(t *testing.T) {
	c := loadSrc(t, `
FIXED = gate.wait({"p": ["go"]})
def g(world, pending, controls):
    return gate.run("turn", 1, awaited = None) if pending else FIXED
def v(ctx, world):
    return lens.view()
cartridge(name="t", version="1", check_gate=g, project_view=v, validate=lambda world, dirty: len(dirty.entity_ids) == 0)`)
	w := newWorld(t)
	for ids, want := range map[string]string{"": "true ", "x": "false an invariant is broken"} {
		ok, why, err := c.Runtime.ValidateInvariants(w, abi.DirtySet{EntityIDs: strings.Fields(ids)})
		if got := fmt.Sprint(ok, " ", why); err != nil || got != want {
			t.Errorf("validate: %q, %v, want %q", got, err, want)
		}
	}
	if v, err := c.Runtime.ProjectView("p", "x", w); err != nil || v.Step != 7 || v.Time != 9 || v.StepKind != "turn" {
		t.Errorf("view %+v, %v", v, err)
	}
	d, err := c.Runtime.CheckGate(w, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.AwaitedActors[0].AllowedVerbs[0] = "changed"
	if d, _ = c.Runtime.CheckGate(w, nil, nil); d.AwaitedActors[0].AllowedVerbs[0] != "go" {
		t.Error("a caller changed the cartridge's own decision")
	}
	if _, err := c.Runtime.CheckGate(w, []abi.ActionRequest{{}}, nil); err != nil {
		t.Error(err)
	}
}

func TestRNG(t *testing.T) {
	if got := (&rng{}).next(); got != 0xe220a8397b1dcdaf { // published SplitMix64 vector
		t.Errorf("SplitMix64(0) starts with %#x", got)
	}
	v, err := eval(t, newWorld(t), `
rolls = [rng.int(1, 6) for _ in range(1000)]
deck = list(range(10))
mixed = rng.shuffle(deck)
wide = [rng.int(-(1 << 63), (1 << 63) - 1) for _ in range(9)]
return [min(rolls), max(rolls), deck == list(range(10)), sorted(mixed) == deck, mixed != deck, rng.choice([5]), rng.int(4, 4), min(wide) < 0, max(wide) > 0]`)
	if err != nil || v.String() != "[1, 6, True, True, True, 5, 4, True, True]" {
		t.Errorf("got %v, %v", v, err)
	}
	for _, bad := range []string{"rng.int(2, 1)", "rng.choice([])"} {
		if _, err := eval(t, newWorld(t), "return "+bad); err == nil {
			t.Errorf("%s did not fail", bad)
		}
	}
	c := loadSrc(t, "def g(world, p, c):\n    return gate.run('turn', rng.int(1, 2))\ncartridge(name='t', version='1', check_gate=g, project_view=g)")
	if _, err := c.Runtime.CheckGate(newWorld(t), nil, nil); err == nil || !strings.Contains(err.Error(), "seed") {
		t.Errorf("the pure gate rolled dice: %v", err)
	}
}

// strictWorld fails the test on any query the script did not make.
type strictWorld struct {
	testWorld
	calls []string
}

func (w *strictWorld) GetEntity(id string) (*abi.Entity, bool) {
	w.calls = append(w.calls, "get "+id)
	return w.testWorld.GetEntity(id)
}
func (w *strictWorld) EntitiesByKind(k string) []*abi.Entity {
	w.calls = append(w.calls, "kind "+k)
	return w.testWorld.EntitiesByKind(k)
}
func (w *strictWorld) EntitiesByTag(tag string) []*abi.Entity {
	w.calls = append(w.calls, "tag "+tag)
	return w.testWorld.EntitiesByTag(tag)
}
func (w *strictWorld) OutEdges(id, rel string) []abi.Relation {
	w.calls = append(w.calls, "out "+id+" "+rel)
	return w.testWorld.OutEdges(id, rel)
}
func (w *strictWorld) Actors() []abi.ActorRecord {
	w.calls = append(w.calls, "actors")
	return w.testWorld.Actors()
}

func TestWorldIsLazy(t *testing.T) {
	var ms []abi.Mutation
	for i := range 50 {
		ms = append(ms, abi.Mutation{Op: "create", EntityID: fmt.Sprintf("e%02d", i), Kind: "k", Tag: fmt.Sprintf("t%d", i%25), Value: abi.Map(obj{"i": abi.Int(int64(i))})})
	}
	ms = append(ms, abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: "e01", RelType: "r", ToID: "e02"}},
		abi.Mutation{Op: "spawn_actor", Actor: &abi.ActorRecord{ActorID: "p", Role: "player"}},
		abi.Mutation{Op: "schedule_event", Scheduled: &abi.ScheduledEvent{HookName: "f", DueTime: 30}})
	w := &strictWorld{testWorld: newWorld(t, ms...)}
	c := loadSrc(t, basics+`
def f(ctx, world):
    e = world.get_entity("e01")
    r = world.out_edges("e01", "r")[0]
    tagged = world.entities_by_tag("t3")
    kinds = world.entities_by_kind("k")
    a = world.actors()[0]
    return evt.public("seen", {
        "i": e.get("i"), "missing": e.get("a.b", "none"), "none": world.get_entity("zz") == None, "to": r.to_id,
        "in": [x.from_id for x in world.in_edges("e02", "r")], "tagged": [x.id for x in tagged], "n": len(kinds),
        "slice": [x.id for x in kinds[1:6:2]], "back": [x.id for x in kinds[::-20]], "last": kinds[-1].id,
        "actor": [a.actor_id, a.role, a.entity_id, a.active], "next": world.next_scheduled_time(),
        "now": [world.step(), world.time(), world.step_kind(), ctx.step, ctx.time], "tags": list(e.tags), "has": e.has_tag("t1"),
        "props": dict(e.props), "keys": e.props.keys(), "in_props": "i" in e.props,
    })
cartridge(name="t", version="1", check_gate=_gate, project_view=_view, hooks=[hook("f", f)])`)
	out, err := c.Runtime.CallHook("f", abi.ExecInput{Step: 7, Time: 9, World: w})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(abi.Map(out.Events[0].Payload))
	want := `{"actor":["p","player",null,true],"back":["e49","e29","e09"],"has":true,"i":1,"in":["e01"],"in_props":true,"keys":["i"],"last":"e49",` +
		`"missing":"none","n":50,"next":30,"none":true,"now":[7,9,"turn",7,9],"props":{"i":1},"slice":["e01","e03","e05"],"tagged":["e03","e28"],"tags":["t1"],"to":"e02"}`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
	if want := []string{"get e01", "out e01 r", "tag t3", "kind k", "actors", "get zz"}; !slices.Equal(w.calls, want) {
		t.Errorf("queries %q, want exactly %q", w.calls, want)
	}
}

// Values kept in a cartridge's globals or closures cannot change between calls.
func TestNoStateBetweenCalls(t *testing.T) {
	for _, src := range []string{
		"LOG = []\ndef f(ctx, world):\n    LOG.append(1)\n",
		"def make():\n    log = []\n    def g(ctx, world):\n        log.append(1)\n    return g\nf = make()\n",
		"def f(ctx, world, log = []):\n    log.append(1)\n",
	} {
		c := loadSrc(t, basics+src+"cartridge(name='t', version='1', check_gate=_gate, project_view=_view, hooks=[hook('f', f)])")
		if _, err := c.Runtime.CallHook("f", abi.ExecInput{World: newWorld(t)}); err == nil || !strings.Contains(err.Error(), "frozen") {
			t.Errorf("%q: %v", src, err)
		}
	}
	// A function that no global names must be frozen too.
	c := loadSrc(t, basics+`
def make():
    log = []
    return lambda ctx, world: log.append(1)
cartridge(name="t", version="1", check_gate=_gate, project_view=_view, hooks=[hook("f", make())])`)
	if _, err := c.Runtime.CallHook("f", abi.ExecInput{World: newWorld(t)}); err == nil || !strings.Contains(err.Error(), "frozen") {
		t.Errorf("closure: %v", err)
	}
}

func startRun(t *testing.T, src string, actors ...string) (*engine.Engine, *store.Mem, error) {
	t.Helper()
	var recs []abi.ActorRecord
	for _, a := range actors {
		recs = append(recs, abi.ActorRecord{ActorID: a, Role: "player"})
	}
	b := store.NewMem(store.Meta{WorldSeed: 5})
	e, err := engine.New(b, loadSrc(t, src), recs, engine.Options{})
	return e, b, err
}

func action(actor, id, verb string, basis uint64) abi.ActionRequest {
	return abi.ActionRequest{ActorID: actor, Role: "player", RequestID: id, Verb: verb, BasisStep: basis}
}

func fatals(t *testing.T, b store.Backend) (kinds []string, detail string) {
	t.Helper()
	rows, err := b.Audit(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Kind == "script_error" || r.Kind == "fatal" {
			kinds, detail = append(kinds, r.Kind), detail+r.Detail
		}
	}
	return kinds, detail
}

const endless = "    while True:\n        pass\n"

func TestStepBudgetOfVerb(t *testing.T) {
	e, b, err := startRun(t, basics+`
def init(ctx, world):
    return mut.create("e", "k", {"n": 0})
def go(ctx, world, args):
    return [mut.add("e", "n", 1), evt.public("went", {"by": ctx.actor_id})]
def slow(ctx, world, args):
    x = ctx.alloc_id("lost")
`+endless+`
cartridge(name="t", version="1", check_gate=_gate, project_view=_view, init=init, max_steps=100000,
    verbs=[verb("go", go, roles=["player"]), verb("slow", slow, roles=["player"])])`, "p1", "p2")
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.SubmitAndRun(action("p1", "1", "slow", 0))
	if err != nil {
		t.Fatal(err)
	}
	if r := res[0]; r.Status != "dropped" || r.Code != "script_error" || r.Message != "the action could not be processed" {
		t.Fatalf("endless verb: %+v", r)
	}
	if kinds, detail := fatals(t, b); !slices.Equal(kinds, []string{"script_error"}) || !strings.Contains(detail, "step budget exhausted (100000 steps)") ||
		!strings.Contains(detail, "in slow") {
		t.Errorf("audit log has %v: %s", kinds, detail)
	}
	if res, err = e.SubmitAndRun(action("p1", "2", "slow", 1), action("p2", "1", "go", 1)); err != nil || res[0].Code != "script_error" || res[1].Status != "committed" {
		t.Fatalf("the other batch of the step: %+v, %v", res, err)
	}
	if res, err = e.SubmitAndRun(action("p1", "3", "go", 2)); err != nil || res[0].Status != "committed" {
		t.Fatalf("the run did not go on: %+v, %v", res, err)
	}
	evs, _ := e.Chronicle("p2", 0, 100)
	for _, ev := range evs {
		if ev.Type == "script_error" {
			t.Error("p2 was told about p1's script error")
		}
	}
	if len(evs) != 2 {
		t.Errorf("p2 saw %d events, want the 2 of go", len(evs))
	}
	if _, err := engine.Verify(b, Load, engine.VerifyOptions{StarlarkVersion: Version}); err != nil {
		t.Error(err)
	}
}

// Step 0 is validated under the budget of init, and no later step is.
func TestGenesisIsValidatedWithTheInitBudget(t *testing.T) {
	src := `
def init(ctx, world):
    return [mut.create("e%d" % i, "x", {"n": i}) for i in range(N)]
def step(ctx, world):
    return [mut.add("e%d" % i, "n", 1) for i in range(TOUCH)]
def validate(world, dirty):
    for id in dirty.entity_ids:
        if world.get_entity(id).get("n") < 0:
            return id + " is negative"
def gate_(world, pending, controls):
    return gate.run("turn", 1)
def view(ctx, world):
    return lens.view()
cartridge(name = "t", version = "1", check_gate = gate_, project_view = view, init = init, validate = validate,
    on_step_end = [hook("step", step, step_kinds = ["turn"])], max_steps = MAX)
`
	load := func(n, touch, max int) engine.Cartridge {
		return loadSrc(t, fmt.Sprintf("N, TOUCH, MAX = %d, %d, %d\n", n, touch, max)+src)
	}
	run := func(c engine.Cartridge) error {
		mem := store.NewMem(store.Meta{WorldSeed: 1})
		e, err := engine.New(mem, c, nil, engine.Options{AuditMode: store.AuditOff})
		if err != nil {
			return fmt.Errorf("step 0: %w", err)
		}
		if _, _, err = e.RunUntilBlocked(2); err == nil {
			_, err = engine.Verify(mem, Load, engine.VerifyOptions{StarlarkVersion: Version})
		}
		return err
	}
	// Validating this many entities takes more than the 5M steps of any later call.
	const many = 500_000
	if err := run(load(many, 1, defaultMaxSteps)); err != nil {
		t.Error(err)
	}
	if err := run(load(1000, 1000, 5000)); !errors.Is(err, ErrStepBudget) || strings.Contains(err.Error(), "step 0") {
		t.Errorf("max_steps does not bind a later step: %v", err)
	}
}

func TestStepBudgetOfWorldRules(t *testing.T) {
	const tail = "cartridge(name='t', version='1', check_gate=_gate, project_view=_view, max_steps=100000, verbs=[verb('go', go, roles=['player'])], "
	go1 := "def go(ctx, world, args):\n    return None\n"
	for name, tc := range map[string]struct{ src, halt string }{
		"hook": {basics + go1 + "def h(ctx, world):\n" + endless + tail + "on_step_end=[hook('h', h, step_kinds=['turn'])])", `hook "h" failed`},
		"scheduled event": {basics + "def go(ctx, world, args):\n    return mut.schedule_event('h', ctx.time)\ndef h(ctx, world):\n" + endless +
			tail + "hooks=[hook('h', h)])", `hook "h" failed`},
		"gate": {"def _gate(world, pending, controls):\n    while pending:\n        pass\n    return gate.wait({'p1': ['go']})\ndef _view(ctx, world):\n    return lens.view()\n" +
			go1 + tail + ")", "CheckGate failed"},
	} {
		e, b, err := startRun(t, tc.src, "p1")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_, err = e.SubmitAndRun(action("p1", "1", "go", 0))
		var h *engine.HaltError
		if !errors.As(err, &h) || !errors.Is(err, ErrStepBudget) || h.Reason != tc.halt {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if kinds, detail := fatals(t, b); !slices.Equal(kinds, []string{"fatal"}) || !strings.Contains(detail, "too many steps") {
			t.Errorf("%s: audit log has %v: %s", name, kinds, detail)
		}
		if last, _ := b.LastStep(); last.Step != 0 || e.Last() != last {
			t.Errorf("%s: a failed step was committed: %+v", name, last)
		}
	}
}

func TestHooksRunOnlyInTheirStepKinds(t *testing.T) {
	e, _, err := startRun(t, `
def g(world, pending, controls):
    return gate.run("dm" if world.step() % 2 else "turn", 1)
def v(ctx, world):
    return lens.view()
def note(name):
    return lambda ctx, world: evt.public(name, {"kind": ctx.step_kind})
cartridge(name="t", version="1", check_gate=g, project_view=v, on_step_end=[
    hook("b", note("b"), step_kinds=["turn"]), hook("a", note("a"), step_kinds=["dm", "turn"])])`, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RunUntilBlocked(3); err != nil {
		t.Fatal(err)
	}
	evs, _ := e.Chronicle("p1", 0, 100)
	got := ""
	for _, ev := range evs {
		got += ev.Type + ":" + ev.Payload["kind"].String + " "
	}
	if got != "b:turn a:turn a:dm b:turn a:turn " {
		t.Errorf("hooks ran as %s", got)
	}
}

func TestArbitrateAndReject(t *testing.T) {
	e, _, err := startRun(t, `
def g(world, pending, controls):
    awaited = {a.actor_id: ["go"] for a in world.actors()}
    return gate.run("turn", 1, requests = pending) if len(pending) == 3 else gate.wait(awaited)
def v(ctx, world):
    return lens.view()
def order(ctx, world, requests):
    return [requests[2], requests[1], gate.cancel(requests[0]), evt.public("clash", {"roll": rng.int(1, 1)})]
def go(ctx, world, args):
    return reject("not today") if ctx.actor_id == "p2" else evt.public("went", {"by": ctx.actor_id, "id": ctx.next_event_id()[:0]})
cartridge(name="t", version="1", check_gate=g, project_view=v, arbitrate=order, verbs=[verb("go", go, roles=["player"])])`, "p1", "p2", "p3")
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.SubmitAndRun(action("p1", "x", "go", 0), action("p2", "x", "go", 0), action("p3", "x", "go", 0))
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Code != "cancelled" || res[1].Status != "rejected" || res[1].Message != "not today" || res[2].Status != "committed" {
		t.Errorf("got %+v", res)
	}
}

// The read-only lists handed to scripts may be returned and stored as they are.
func TestReadOnlyListsRoundTrip(t *testing.T) {
	c := loadSrc(t, basics+`
def f(ctx, world):
    return mut.set_prop("e", "copy", world.get_entity("e").tags)
cartridge(name="t", version="1", check_gate=_gate, project_view=_view, arbitrate=lambda ctx, world, requests: requests[::-1], hooks=[hook("f", f)])`)
	w := newWorld(t, abi.Mutation{Op: "create", EntityID: "e", Kind: "k", Tag: "x"})
	out, err := c.Runtime.CallHook("f", abi.ExecInput{World: w})
	if err != nil || !out.Mutations[0].Value.Equal(abi.List(abi.Str("x"))) {
		t.Errorf("got %+v, %v", out, err)
	}
	reqs := []abi.ActionRequest{action("a", "1", "go", 0), action("b", "1", "go", 0)}
	arb, err := c.Runtime.ArbitrateIntents(abi.ArbitrateInput{Requests: reqs, World: w})
	if err != nil || len(arb.OrderedRequests) != 2 || arb.OrderedRequests[0].ActorID != "b" {
		t.Errorf("got %+v, %v", arb, err)
	}
}

// Editing a served snapshot changes neither the world nor any later snapshot.
func TestSnapshotsAreCopies(t *testing.T) {
	c := loadSrc(t, `
FIXED = lens.entity("a", "k", {"x": 1}, tags = ["t"])
def g(world, pending, controls):
    return gate.wait({})
def v(ctx, world):
    return lens.view(entities = [FIXED, world.get_entity("e")], relations = world.out_edges("e", "self"))
cartridge(name="t", version="1", check_gate=g, project_view=v)`)
	w := newWorld(t, abi.Mutation{Op: "create", EntityID: "e", Kind: "k", Tag: "t", Value: abi.Map(obj{"x": abi.Int(1)})},
		abi.Mutation{Op: "link", Relation: &abi.RelationDelta{FromID: "e", RelType: "self", ToID: "e", Meta: obj{"x": abi.Int(1)}}})
	view := func() abi.StateSnapshot {
		v, err := c.Runtime.ProjectView("p", "player", w)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	want, _ := json.Marshal(view())
	v := view()
	for _, e := range v.Entities {
		e.Tags[0], e.Props["x"] = "changed", abi.Int(9)
	}
	v.Relations[0].Meta["x"] = abi.Int(9)
	if got, _ := json.Marshal(view()); string(got) != string(want) {
		t.Errorf("got %s, want %s", got, want)
	}
}

// One loaded cartridge serves several runs at the same time.
func TestSharedRuntime(t *testing.T) {
	c, err := LoadDir("../../../cartridges/scale_grid", obj{"tiles": abi.Int(400), "foragers": abi.Int(20)})
	if err != nil {
		t.Fatal(err)
	}
	last := make([]store.StepRow, 4)
	var wg sync.WaitGroup
	for i := range last {
		wg.Go(func() {
			b := store.NewMem(store.Meta{WorldSeed: 1})
			e, err := engine.New(b, c, nil, engine.Options{})
			if err == nil {
				_, _, err = e.RunUntilBlocked(20)
			}
			if err == nil {
				_, err = e.View("forager_3")
			}
			if err != nil {
				t.Error(err)
				return
			}
			last[i] = e.Last()
			if _, err := engine.Verify(b, Load, engine.VerifyOptions{StarlarkVersion: Version}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, row := range last {
		if row != last[0] || row.Step != 20 {
			t.Fatalf("identical runs ended at %+v and %+v", row, last[0])
		}
	}
}

// The rulebook travels in the bundle, and only a cartridge that has one is
// changed by it.
func TestRulebook(t *testing.T) {
	src := map[string]string{"cartridge.star": `cartridge(name = "m", version = "1", check_gate = lambda w, p, c: gate.wait({}), project_view = lambda ctx, w: lens.view())`}
	plain, err := LoadFS(files(src), nil)
	if err != nil || plain.Rules != "" || strings.Contains(string(plain.Bundle), "rules") {
		t.Fatalf("%q %v", plain.Rules, err)
	}
	src["rules.md"] = "# Rules\n"
	c, err := LoadFS(files(src), nil)
	if err != nil || c.Rules != "# Rules\n" || c.Hash() == plain.Hash() {
		t.Fatalf("%q %v", c.Rules, err)
	}
	if again, err := Load(c.Bundle); err != nil || again.Rules != c.Rules {
		t.Errorf("%q %v", again.Rules, err)
	}
}
