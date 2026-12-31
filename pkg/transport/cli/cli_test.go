package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

type obj = map[string]abi.Value

// A door game: the player knocks or opens (there is nothing to open); the DM may
// end the run or promote the player to a dm.
const doors = `
def init(ctx, world):
    return mut.create("door", "door", {"knocks": 0})
def g(world, pending, controls):
    if world.get_entity("door").get("over"):
        return gate.ended("over")
    awaited = {a.actor_id: ["knock", "open", "end", "promote"] for a in world.actors() if a.active}
    return gate.run("turn", 0, requests = pending, awaited = awaited) if pending else gate.wait(awaited)
def knock(ctx, world, args):
    return [mut.add("door", "knocks", 1), mut.set_prop("door", "over", True) if world.get_entity("door").get("knocks") == 2 else None, evt.public("knocked", {"by": ctx.role})]
def end(ctx, world, args):
    return [mut.set_prop("door", "over", True), evt.public("ended")]
def promote(ctx, world, args):
    return [mut.retire_actor("p"), mut.spawn_actor("p", "guard")]
cartridge(name = "doors", version = "1", check_gate = g, project_view = lambda ctx, world: lens.view(entities = world.entities_by_kind("door")), init = init,
    bots = {"knocker": lambda ctx, view: action("knock")}, resolvers = {"none": lambda ctx, view: []},
    verbs = [verb("open", end, roles = ["player"], params = [param.dynamic_enum("key", "none")]), verb("knock", knock, roles = ["player", "guard"]),
        verb("end", end, roles = ["dm"], staleness = "revalidate"), verb("promote", promote, roles = ["dm"], staleness = "revalidate")])
`

func start(t *testing.T, seats ...Seat) (*engine.Engine, *store.Mem) {
	t.Helper()
	cart, err := starlark.LoadFS(fstest.MapFS{"cartridge.star": {Data: []byte(doors)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var actors []abi.ActorRecord
	for _, s := range seats {
		actors = append(actors, abi.ActorRecord{ActorID: s.ActorID, Role: s.Role})
	}
	b := store.NewMem(store.Meta{WorldSeed: 1})
	e, err := engine.New(b, cart, actors, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return e, b
}

func TestPlayBotsOnly(t *testing.T) {
	p, q := Seat{ActorID: "p", Role: "player", Driver: "bot:knocker"}, Seat{ActorID: "q", Role: "player", Driver: "bot:knocker"}
	e, _ := start(t, p)
	if rep, err := Play(e, []Seat{p}, nil); err != nil || rep.EndReason != "over" || e.Last().Step != 3 {
		t.Errorf("%+v, %v", rep, err)
	}
	e, _ = start(t, p, q)
	if _, err := Play(e, nil, nil); err == nil || !strings.Contains(err.Error(), "waiting for p, q, who has no driver") {
		t.Errorf("nobody seated: %v", err)
	}
}

func TestTerminalTurns(t *testing.T) {
	p, dm := Seat{ActorID: "p", Role: "player", Driver: DriverCLI}, Seat{ActorID: "d", Role: "dm", Driver: DriverCLI}
	play := func(in string, seats ...Seat) (*engine.Engine, string, error) {
		t.Helper()
		e, _ := start(t, seats...)
		var out bytes.Buffer
		term := NewTerminal(strings.NewReader(in), &out)
		_, err := Play(e, seats, term)
		if err == nil {
			err = term.Finish(e, seats)
		}
		return e, out.String(), err
	}

	// A verb without a legal choice is not offered, by number or by name.
	_, out, err := play("open\n1\n\nquit\n", p)
	if err != ErrQuit || strings.Contains(out, ") open") || !strings.Contains(out, "1) knock") || !strings.Contains(out, "there is no choice open") || !strings.Contains(out, "knocked") {
		t.Errorf("%v\n%s", err, out)
	}
	// A referee who ends the run is not asked again.
	_, out, err = play("end\n\n", dm)
	if err != nil || strings.Count(out, "> verb") != 1 || !strings.Contains(out, "the end ===\n#1 [t0] ended") {
		t.Errorf("%v\n%s", err, out)
	}
	// A role changed by the rules is played under the new role.
	e, out, err := play("\npromote\n\n\nknock\n\n\nquit\n", p, dm)
	if err != ErrQuit || !strings.Contains(out, "=== p (guard)") || !strings.Contains(out, "knocked  by=guard") || e.Err() != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

// A player who decides later does not keep the terminal from the others, and is
// asked again.
func TestAttendDecideLater(t *testing.T) {
	p, dm := Seat{ActorID: "p", Role: "player", Driver: DriverCLI}, Seat{ActorID: "d", Role: "dm", Driver: DriverCLI}
	e, _ := start(t, p, dm)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var out bytes.Buffer
	err := Attend(ctx, e, []Seat{p, dm}, NewTerminal(strings.NewReader("\n\nknock\n\n\nend\n\n"), &out), func() {
		for {
			rep, err := e.Step()
			if err != nil {
				t.Error(err)
			}
			if err != nil || rep.Status == abi.GateEnded {
				cancel()
			}
			if err != nil || !rep.Committed {
				return
			}
		}
	})
	asked := ""
	for _, line := range strings.Split(out.String(), "\n") {
		if who, _, ok := strings.Cut(line, "> verb"); ok {
			asked += who
		}
	}
	if err != context.Canceled || asked != "pdppd" {
		t.Errorf("%v, asked %s\n%s", err, asked, out.String())
	}
}

func TestDriversAndSeats(t *testing.T) {
	p := Seat{ActorID: "p", Role: "player", Driver: DriverCLI}
	e, b := start(t, p)
	if err := Connect(e, []Seat{p}); err != nil {
		t.Fatal(err)
	}
	if err := Disconnect(e, []Seat{p}); err != nil {
		t.Fatal(err)
	}
	if err := Connect(e, []Seat{{ActorID: "p", Role: "player", Driver: "bot:knocker"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Flush(); err != nil {
		t.Fatal(err)
	}
	if got, err := Drivers(b); err != nil || len(got) != 1 || got["p"].Driver != "bot:knocker" {
		t.Errorf("drivers %v, %v", got, err)
	}
	for want, seats := range map[string][]Seat{
		"no actor": {{ActorID: "x", Role: "player", Driver: DriverCLI}}, "has the role": {{ActorID: "p", Role: "dm", Driver: DriverCLI}}, "no bot": {{ActorID: "p", Role: "player", Driver: "bot:x"}}, "seated twice": {p, p},
	} {
		if err := Connect(e, seats); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v", seats, err)
		}
	}
}

func TestRender(t *testing.T) {
	got := Render(abi.StateSnapshot{
		Entities:  []abi.Entity{{ID: "a", Kind: "k", Tags: []string{"x", "y z"}, Props: obj{"m": abi.Map(obj{"l": abi.List(abi.Int(1), abi.Null(), abi.Str("a, b"))}), "ok": abi.Bool(true)}}},
		Relations: []abi.Relation{{FromID: "a", RelType: "r", ToID: "b", Meta: obj{"s": abi.Str("")}}},
		Actors:    []abi.ActorRecord{{ActorID: "p", Role: "player", Active: true}},
	})
	want := "  k a  m={l=[1, none, \"a, b\"]} ok=true #x #\"y z\"\n  a -r-> b  s=\"\"\n  actor p  role=player active=true\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	ev := store.ActorEvent{Seq: 3, Time: 7, Type: "said", Payload: obj{"text": abi.Str("a=\"\x1b[2J\"")}}
	if got := RenderEvent(ev); got != `#3 [t7] said  text="a=\"\x1b[2J\""` {
		t.Errorf("got %s", got)
	}
}
