package monbattle_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/cli"
)

var greedyPair = []cli.Seat{{ActorID: "p1", Role: "player", Driver: "bot:greedy"}, {ActorID: "p2", Role: "player", Driver: "bot:greedy"}}

func roster(species ...string) abi.Value {
	var out []abi.Value
	for _, s := range species {
		out = append(out, abi.Map(obj{"species": abi.Str(s)}))
	}
	return abi.List(out...)
}

func teams(p1, p2 abi.Value) obj { return obj{"teams": abi.Map(obj{"p1": p1, "p2": p2})} }

func (m *match) dm(verb string, args obj) abi.ActionRequest {
	m.n++
	return abi.ActionRequest{RequestID: fmt.Sprintf("dm%d", m.n), ActorID: "ref", Role: "dm", Verb: verb, Args: args, Rationale: "SECRET plan"}
}

func (m *match) inputs() []store.InputRow {
	m.t.Helper()
	rows, err := m.b.InputsAfter(0, 1<<20)
	if err != nil {
		m.t.Fatal(err)
	}
	return rows
}

func (m *match) verifyFromEveryCheckpoint() {
	m.t.Helper()
	m.verify()
	steps, err := m.b.CheckpointSteps()
	if err != nil || len(steps) == 0 {
		m.t.Fatalf("checkpoints %v, %v", steps, err)
	}
	for _, s := range steps {
		if _, err := engine.Verify(m.b, starlark.Load, engine.VerifyOptions{StarlarkVersion: starlark.Version, FromCheckpoint: &s}); err != nil {
			m.t.Errorf("from the checkpoint at step %d: %v", s, err)
		}
	}
}

func of(evs []store.ActorEvent, kind string) (out []store.ActorEvent) {
	for _, ev := range evs {
		if ev.Type == kind {
			out = append(out, ev)
		}
	}
	return out
}

func TestRulebookSize(t *testing.T) {
	cart, err := starlark.LoadDir(".", nil)
	if err != nil {
		t.Fatal(err)
	}
	m := startCart(t, 1, cart)
	var species []string
	for _, e := range m.view("ref").Entities {
		if e.Kind == "monster" {
			species = append(species, e.Props["species"].String)
		}
	}
	slices.Sort(species)
	if len(slices.Compact(species)) != 6 {
		t.Errorf("a default match has the species %v, want six different ones", species)
	}
	if man := cart.Runtime.Manifest(); len(man.OnStepEnd) != 4 || man.OnStepEnd[0].Name != "status_burn" || man.OnStepEnd[1].Name != "arena_weather" ||
		man.OnStepEnd[2].Name != "faint_check" || man.OnStepEnd[3].Name != "win_check" {
		t.Errorf("on_step_end is %+v", man.OnStepEnd)
	}
}

func TestGreedyAgainstGreedy(t *testing.T) {
	won := map[string]int{}
	for seed := range uint64(20) {
		m := start(t, seed, nil)
		rep, err := cli.Play(m.e, greedyPair, nil)
		if err != nil || rep.Status != abi.GateEnded {
			t.Fatalf("seed %d: %+v, %v", seed, rep, err)
		}
		won[rep.EndReason]++
		rules := map[string]int{}
		for _, r := range m.inputs() {
			if r.Kind == store.KindControl {
				continue // the actors' spawns
			}
			if r.Kind != "bot_action" || r.ModelID != "bot:greedy" || r.Rationale == "" || len(r.Rationale) > 100 || !slices.Contains([]string{"committed", "fizzled"}, r.Status) || r.ObservedViewHash == nil {
				t.Fatalf("seed %d: input %+v", seed, r)
			}
			rule, _, _ := strings.Cut(r.Rationale, ":")
			rules[rule]++
		}
		if rules["max_damage"] == 0 || rules["replace"] == 0 {
			t.Errorf("seed %d: rules fired %v", seed, rules)
		}
		m.verifyFromEveryCheckpoint()

		if seed < 3 { // a second run in memory writes the same log and hashes
			cart, _ := starlark.LoadDir(".", nil)
			b := store.NewMem(store.Meta{WorldSeed: seed})
			e, err := engine.New(b, cart, cast, engine.Options{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cli.Play(e, greedyPair, nil); err != nil || e.Last() != m.e.Last() {
				t.Errorf("seed %d: ended at %+v and %+v, %v", seed, e.Last(), m.e.Last(), err)
			}
		}
	}
	if won["p1"] == 0 || won["p2"] == 0 {
		t.Errorf("20 matches ended %v", won)
	}
}

// A bot's rationale and name are for story tools: they change no hash and no
// actor is ever shown them.
func TestBotMetadataIsPrivate(t *testing.T) {
	m := start(t, 4, nil)
	if _, err := cli.Play(m.e, greedyPair, nil); err != nil {
		t.Fatal(err)
	}
	for _, a := range cast {
		b, err := json.Marshal([]any{m.view(a.ActorID), m.chronicle(a.ActorID)})
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"max_damage", "rationale", "bot:greedy", "model_id"} {
			if strings.Contains(string(b), secret) {
				t.Errorf("%s was shown %q", a.ActorID, secret)
			}
		}
	}
	plain := start(t, 4, nil) // the same choices, made without any metadata
	for _, r := range m.inputs() {
		if r.Kind == store.KindControl {
			continue
		}
		plain.n++
		if _, err := plain.e.Submit(abi.ActionRequest{RequestID: fmt.Sprint("x", plain.n), ActorID: r.ActorID, Role: r.Role, BasisStep: r.BasisStep, Verb: r.Verb, Args: r.Args}); err != nil {
			t.Fatal(err)
		}
		if _, err := plain.e.Step(); err != nil {
			t.Fatal(err)
		}
	}
	// Fizzled actions name their request in the chronicle, so compare states only.
	if a, b := m.e.Last(), plain.e.Last(); a.Step != b.Step || a.StateHash != b.StateHash {
		t.Errorf("with metadata %+v, without %+v", a, b)
	}
}

// DM edits take no time: they leave the players' prompts and pending moves as
// they are, whenever the players had looked.
func TestDMEditsBetweenTurns(t *testing.T) {
	m := start(t, 2, duo)
	before := m.act("p2", "use_move", "tackle") // decided on step 0
	m.run("pending", m.act("p1", "use_move", "ember"))

	m.run("committed", m.dm("set_arena_weather", obj{"weather": abi.Str("drought")}))
	m.run("committed", m.dm("override_prop", obj{"monster": abi.Str("mon_3"), "prop": abi.Str("hp"), "value": abi.Int(50)}))
	m.run("committed", m.dm("override_prop", obj{"monster": abi.Str("mon_3"), "prop": abi.Str("burned"), "value": abi.Int(1)}))
	m.run("committed", m.dm("inject_hazard", obj{"hazard": abi.Str("lava"), "duration": abi.Int(1)}))
	if row := m.e.Last(); row.Step != 4 || row.Time != 0 || row.StepKind != "dm" {
		t.Fatalf("after four edits: %+v", row)
	}
	if absent, _ := m.e.Absent(); !slices.Equal(absent, []string{"p2", "ref"}) {
		t.Fatalf("absent: %v; the move of p1 must still be pending", absent)
	}
	if m.prop("arena", "weather").String != "drought" || m.prop("mon_3", "hp").Int64 != 50 || !m.prop("mon_3", "burned").Bool {
		t.Fatal("the edits were not made")
	}
	for _, bad := range []obj{
		{"monster": abi.Str("mon_3"), "prop": abi.Str("hp"), "value": abi.Int(0)},
		{"monster": abi.Str("mon_3"), "prop": abi.Str("hp"), "value": abi.Int(73)},
		{"monster": abi.Str("mon_3"), "prop": abi.Str("burned"), "value": abi.Int(2)},
		{"monster": abi.Str("mon_9"), "prop": abi.Str("hp"), "value": abi.Int(5)},
	} {
		if res := m.run("", m.dm("override_prop", bad)); res[0].Status == "committed" {
			t.Errorf("override %v was allowed", bad)
		}
	}
	if res := m.run("rejected", m.dm("inject_hazard", obj{"hazard": abi.Str("lava"), "duration": abi.Int(9)})); !strings.Contains(res[0].Message, "already") {
		t.Errorf("a second lava: %+v", res[0])
	}
	cheat := m.dm("set_arena_weather", obj{"weather": abi.Str("clear")})
	cheat.ActorID, cheat.Role = "p1", "player"
	if res := m.run("rejected", cheat); res[0].Code == "" {
		t.Errorf("a player edits the world: %+v", res[0])
	}

	m.run("committed", before) // still based on step 0
	row := m.e.Last()
	if row.StepKind != "turn" || row.Time != 1 {
		t.Fatalf("after the turn: %+v", row)
	}
	var by []string
	for _, ev := range of(m.chronicle("p2"), "damaged") {
		by = append(by, ev.Payload["by"].String)
	}
	if !slices.Equal(by, []string{"move", "burn", "lava"}) {
		t.Errorf("mon_3 was hurt by %v", by)
	}
	m.run("", m.act("p1", "use_move", "tackle"), m.act("p2", "use_move", "tackle"))
	gone := of(m.chronicle("fan"), "hazard_gone")
	if len(gone) != 1 || gone[0].Time != 2 || len(gone[0].CausedBy) != 1 || len(m.prop("arena", "hazards").Map) != 0 {
		t.Errorf("the lava ended as %+v", gone)
	}
	m.play()
	m.verifyFromEveryCheckpoint()
}

func (m *match) force() engine.StepReport {
	m.t.Helper()
	if _, err := m.e.Control(abi.ControlInput{Kind: "force_advance_step", ActorID: "ref"}); err != nil {
		m.t.Fatal(err)
	}
	rep, err := m.e.Step()
	if err != nil {
		m.t.Fatal(err)
	}
	return rep
}

func TestForceUsesDefaultActions(t *testing.T) {
	m := start(t, 1, teams(
		abi.List(mon("emberling", 1, true), mon("cragmaw", 0, false), mon("galewing", 58, false)),
		abi.List(mon("voltkit", 54, false))))
	m.run("pending", m.act("p2", "use_move", "storm_call"))
	if rep := m.force(); !rep.Committed || m.e.Last().StepKind != "turn" {
		t.Fatalf("forced turn: %+v, %+v", rep, m.e.Last())
	}
	if m.prop("arena", "weather").String != "storm" {
		t.Error("the move p2 had submitted did not run")
	}
	if rep := m.force(); !rep.Committed || m.e.Last().StepKind != "replacement" { // mon_1 burned out
		t.Fatalf("forced replacement: %+v, %+v", rep, m.e.Last())
	}
	var got []string
	for _, r := range m.inputs() {
		if r.ModelID == engine.ModelDefault {
			got = append(got, fmt.Sprintf("%s %s %s %s%s", r.Kind, r.ActorID, r.Verb, r.Args["move"].String, r.Args["monster"].String))
		} else if strings.HasPrefix(r.RequestID, "engine:") {
			t.Errorf("input %+v", r)
		}
	}
	// The first forced step chose for p1 only, the second must skip the fainted cragmaw.
	if want := []string{"action p1 use_move tackle", "action p1 switch_monster mon_3"}; !slices.Equal(got, want) {
		t.Errorf("default actions %q, want %q", got, want)
	}
	m.play()
	m.verifyFromEveryCheckpoint()
}

// Bots play while a referee interferes, over many seeds; every run is resumed,
// forked and verified.
func TestRefereedMatches(t *testing.T) {
	for seed := range uint64(6) {
		m := start(t, seed, nil)
		for i := 0; ; i++ {
			if i%3 == 1 {
				if _, err := m.e.SubmitAndRun(m.dm("set_arena_weather", obj{"weather": abi.Str([]string{"rain", "drought", "storm"}[i/3%3])})); err != nil {
					t.Fatal(err)
				}
			}
			if i == 2 {
				m.run("", m.dm("inject_hazard", obj{"hazard": abi.Str("lava"), "duration": abi.Int(3)}), m.dm("inject_hazard", obj{"hazard": abi.Str("spikes"), "duration": abi.Int(20)}))
			}
			if _, err := m.e.RunBot("p1", "greedy"); err != nil {
				break // p1 has nothing to choose now
			}
			var rep engine.StepReport
			var err error
			if i%2 == 0 { // p2 is away every other time
				rep = m.force()
			} else if _, err = m.e.RunBot("p2", "greedy"); err == nil {
				rep, err = m.e.Step()
			}
			if err != nil || rep.Status == abi.GateEnded {
				break
			}
		}
		if _, err := cli.Play(m.e, greedyPair, nil); err != nil {
			t.Fatal(err)
		}
		m.verifyFromEveryCheckpoint()
		end := m.e.Last()

		out := filepath.Join(t.TempDir(), "fork.db")
		at := end.Step / 2
		if err := engine.ForkSQLite(m.db, starlark.Load, at, out, "what if", store.SQLiteOptions{}); err != nil {
			t.Fatal(err)
		}
		b, err := store.OpenSQLite(out, store.SQLiteOptions{})
		if err != nil {
			t.Fatal(err)
		}
		e, err := engine.Resume(b, starlark.Load, nil, engine.Options{})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := m.b.Steps(at, at)
		if err != nil || e.Last() != rows[0] {
			t.Errorf("seed %d: the fork starts at %+v, want %+v", seed, e.Last(), rows)
		}
		if _, err := cli.Play(e, greedyPair, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Verify(b, starlark.Load, engine.VerifyOptions{StarlarkVersion: starlark.Version}); err != nil {
			t.Errorf("seed %d: the fork: %v", seed, err)
		}
		b.Close()
	}
}

// Priority beats speed, speed beats nothing but ties, and the seed settles ties
// the same way whoever submits first.
func TestArbitration(t *testing.T) {
	first := func(seed uint64, cfg obj, swap bool, acts [2][2]string) string {
		m := start(t, seed, cfg)
		reqs := []abi.ActionRequest{m.act("p1", acts[0][0], acts[0][1]), m.act("p2", acts[1][0], acts[1][1])}
		if swap {
			slices.Reverse(reqs)
		}
		m.run("", reqs...)
		for _, ev := range m.chronicle("fan") {
			if ev.Type == "used_move" || ev.Type == "switched" {
				return ev.Payload["trainer"].String
			}
		}
		return ""
	}
	slowFast := teams(roster("cragmaw", "tidefin"), roster("voltkit", "galewing"))
	for name, tc := range map[string]struct {
		acts [2][2]string
		want string
	}{
		"speed":    {[2][2]string{{"use_move", "tackle"}, {"use_move", "spark_bolt"}}, "p2"},
		"priority": {[2][2]string{{"use_move", "shell_guard"}, {"use_move", "quick_jab"}}, "p1"},
		"switch":   {[2][2]string{{"switch_monster", "mon_2"}, {"use_move", "quick_jab"}}, "p1"},
	} {
		if got := first(1, slowFast, name == "speed", tc.acts); got != tc.want {
			t.Errorf("%s: %q acted first, want %s", name, got, tc.want)
		}
	}
	even := teams(roster("emberling"), roster("galewing")) // both have speed 65
	wins := map[string]int{}
	for seed := range uint64(24) {
		acts := [2][2]string{{"use_move", "tackle"}, {"use_move", "gust"}}
		a, b := first(seed, even, false, acts), first(seed, even, true, acts)
		if a != b {
			t.Errorf("seed %d: the order of arrival decided the tie", seed)
		}
		wins[a]++
	}
	if wins["p1"] < 4 || wins["p2"] < 4 {
		t.Errorf("ties went %v", wins)
	}
}

func TestTypesWeatherAndHazards(t *testing.T) {
	// hit is what one attack on mon_2 takes, with the same dice each time.
	hit := func(move, weather, user, target string) int64 {
		cfg := teams(roster(user), roster(target, "tidefin"))
		cfg["weather"] = abi.Str(weather)
		m := start(t, 7, cfg)
		m.run("", m.act("p1", "use_move", move), m.act("p2", "use_move", "shell_guard"))
		for _, ev := range of(m.chronicle("ref"), "damaged") {
			if ev.Payload["by"].String == "move" {
				return ev.Payload["amount"].Int64
			}
		}
		return 0
	}
	plain := hit("ember", "clear", "emberling", "cragmaw") // half damage, half again by the guard
	if hot := hit("ember", "drought", "emberling", "cragmaw"); hot <= plain {
		t.Errorf("ember takes %d hp, in a drought %d", plain, hot)
	}
	if wet := hit("ember", "rain", "emberling", "cragmaw"); wet >= plain {
		t.Errorf("ember takes %d hp, in the rain %d", plain, wet)
	}
	if weak, strong := hit("ember", "clear", "emberling", "tidefin"), hit("ember", "clear", "emberling", "thornback"); strong < 3*weak {
		t.Errorf("ember takes %d hp from water and %d from grass", weak, strong)
	}

	m := start(t, 1, teams(roster("cragmaw", "galewing", "tidefin"), roster("emberling", "voltkit")))
	m.run("committed", m.dm("inject_hazard", obj{"hazard": abi.Str("spikes"), "duration": abi.Int(20)}))
	m.run("committed", m.dm("inject_hazard", obj{"hazard": abi.Str("lava"), "duration": abi.Int(1)}))
	m.run("committed", m.dm("override_prop", obj{"monster": abi.Str("mon_3"), "prop": abi.Str("hp"), "value": abi.Int(5)}))
	m.run("committed", m.act("p1", "switch_monster", "mon_2"), m.act("p2", "switch_monster", "mon_5"))
	by := func(id string) (out []string) {
		for _, ev := range of(m.chronicle("ref"), "damaged") {
			if ev.Payload["monster"].String == id {
				out = append(out, fmt.Sprint(ev.Payload["by"].String, ev.Payload["amount"].Int64))
			}
		}
		return out
	}
	if air, spark := by("mon_2"), by("mon_5"); !slices.Equal(air, []string{"lava5"}) || !slices.Equal(spark, []string{"spikes6", "lava5"}) {
		t.Errorf("galewing was hurt by %v, voltkit by %v", air, spark)
	}
	m.run("committed", m.act("p1", "switch_monster", "mon_3"), m.act("p2", "use_move", "storm_call"))
	if got := by("mon_3"); !slices.Equal(got, []string{"spikes4", "storm1"}) { // spikes leave 1 hp, the storm takes it
		t.Errorf("tidefin with 5 hp was hurt by %v", got)
	}
	m.verify()
}

func TestScriptedMoves(t *testing.T) {
	cfg := func(hp int64) obj {
		return teams(abi.List(mon("thornback", hp, false)), abi.List(mon("tidefin", 72, false)))
	}
	m := start(t, 1, cfg(30))
	m.run("", m.act("p1", "use_move", "siphon"), m.act("p2", "use_move", "splash_jet"))
	healed, hurt := of(m.chronicle("p1"), "healed"), of(m.chronicle("p2"), "damaged")
	if len(healed) != 1 || healed[0].Payload["amount"].Int64 != hurt[0].Payload["amount"].Int64/2 || healed[0].Payload["amount"].Int64 == 0 {
		t.Errorf("siphon healed %+v after taking %+v", healed, hurt)
	}
	if len(of(m.chronicle("p2"), "healed"))+len(of(m.chronicle("fan"), "healed")) != 0 {
		t.Error("the exact healing was shown to others")
	}
	m = start(t, 1, cfg(80)) // no healing above the maximum
	m.run("", m.act("p1", "use_move", "siphon"), m.act("p2", "use_move", "shell_guard"))
	if hp := m.prop("mon_1", "hp").Int64; hp != 80 {
		t.Errorf("a healthy thornback has %d hp", hp)
	}

	power := func(hp int64) int64 {
		m := start(t, 5, teams(abi.List(mon("emberling", hp, false)), abi.List(mon("cragmaw", 84, false))))
		m.run("", m.act("p1", "use_move", "last_stand"), m.act("p2", "use_move", "shell_guard"))
		return of(m.chronicle("p2"), "damaged")[0].Payload["amount"].Int64
	}
	if full, low := power(60), power(6); low < 3*full {
		t.Errorf("last_stand takes %d hp when healthy and %d when nearly out", full, low)
	}
}

// ---- fog of war with all six species ----

// spy records what bots are given.
type spy struct {
	abi.Runtime
	in []abi.BotInput
}

func (s *spy) CallBot(name string, in abi.BotInput) (abi.ActionRequest, error) {
	s.in = append(s.in, in)
	return s.Runtime.CallBot(name, in)
}

func TestSixSpeciesFog(t *testing.T) {
	all := []string{"cragmaw", "emberling", "galewing", "thornback", "tidefin", "voltkit"}
	exact := []string{"species", "hp", "max_hp", "burned", "guard", "moves"}
	banded := []string{"species", "hp_pct", "burned", "guard"}
	replaced := 0
	for seed := range uint64(12) {
		cart, err := starlark.LoadDir(".", nil)
		if err != nil {
			t.Fatal(err)
		}
		eyes := &spy{Runtime: cart.Runtime}
		cart.Runtime = eyes
		m := startCart(t, seed, cart)

		owner, species := map[string]string{}, map[string]string{} // by monster
		for _, r := range m.view("ref").Relations {
			if r.RelType == "owns" {
				owner[r.ToID] = strings.TrimPrefix(r.FromID, "trainer_")
				species[r.ToID] = find(m.view("ref"), r.ToID).Props["species"].String
			}
		}
		if got := slices.Sorted(maps.Values(species)); !slices.Equal(got, all) {
			t.Fatalf("the match has the species %v", got)
		}
		played := map[string]bool{} // monsters that were ever in play
		look := func() {
			for _, r := range m.view("ref").Relations {
				if r.RelType == "active" {
					played[r.ToID] = true
				}
			}
		}
		foe := map[string]string{"p1": "p2", "p2": "p1"}

		// told checks a text shown to viewer: it names no monster that was never in
		// play, nor its species, unless it is the viewer's own.
		told := func(viewer, where string, v any) {
			t.Helper()
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			for id, s := range species {
				if !played[id] && owner[id] != viewer && (strings.Contains(string(b), `"`+id+`"`) || strings.Contains(string(b), `"`+s+`"`)) {
					t.Fatalf("seed %d: %s of %s shows the hidden %s: %s", seed, where, viewer, s, b)
				}
			}
			for _, secret := range []string{"SECRET", "rationale", "model_id", "mutation", "last_hit", "observed"} {
				if strings.Contains(string(b), secret) {
					t.Fatalf("seed %d: %s of %s shows %q", seed, where, viewer, secret)
				}
			}
		}
		seen := func(viewer, where string, v abi.StateSnapshot) {
			t.Helper()
			told(viewer, where, v)
			for _, e := range v.Entities {
				if e.Kind != "monster" {
					continue
				}
				want := banded
				if owner[e.ID] == viewer {
					want = exact
				} else if e.Props["hp_pct"].Int64%25 != 0 {
					t.Fatalf("hp_pct %d", e.Props["hp_pct"].Int64)
				}
				if len(e.Props) != len(want) {
					t.Fatalf("seed %d: %s of %s: %+v, want %v", seed, where, viewer, e, want)
				}
				for _, k := range want {
					if _, ok := e.Props[k]; !ok {
						t.Fatalf("seed %d: %s of %s: %+v, want %v", seed, where, viewer, e, want)
					}
				}
			}
			if len(v.Actors)+len(v.ScheduledEvents) != 0 {
				t.Fatalf("%s of %s has actors %v and scheduled events %v", where, viewer, v.Actors, v.ScheduledEvents)
			}
		}

		look()
		for {
			for _, p := range []string{"p1", "p2"} {
				v := m.view(p)
				seen(p, "the view", v)
				for _, a := range v.Affordances {
					for _, choices := range a.DynamicEnums { // ResolveEnum
						for _, c := range choices {
							if a.Verb == "switch_monster" && owner[c] != p {
								t.Fatalf("%s may switch to %s", p, c)
							}
						}
					}
				}
				if len(v.Affordances) == 0 {
					continue
				}
				// Naming a hidden monster is refused exactly like naming nonsense.
				var hidden *engine.Result
				for id := range owner {
					if owner[id] == foe[p] && !played[id] {
						r := m.run("rejected", m.act(p, "switch_monster", id))[0]
						if hidden != nil && *hidden != r {
							t.Fatalf("refusals %+v and %+v", *hidden, r)
						}
						hidden = &r
						told(p, "the refusal", r)
					}
				}
				if nonsense := m.run("rejected", m.act(p, "switch_monster", "mon_99"))[0]; hidden != nil && nonsense != *hidden {
					t.Fatalf("hidden monster %+v, nonsense %+v", *hidden, nonsense)
				}
			}
			seen("fan", "the view", m.view("fan"))
			for _, a := range cast {
				if a.ActorID == "ref" {
					continue
				}
				evs := m.chronicle(a.ActorID) // checks the numbering
				told(a.ActorID, "the chronicle", evs)
				ids := map[string]bool{}
				for _, ev := range evs {
					ids[ev.EventID] = true
				}
				for _, ev := range evs {
					for _, c := range ev.CausedBy {
						if !ids[c] {
							t.Fatalf("%s sees that %s was caused by hidden %s", a.ActorID, ev.Type, c)
						}
					}
					if ev.Type == "damaged" && owner[ev.Payload["monster"].String] != a.ActorID {
						t.Fatalf("%s sees exact damage %v", a.ActorID, ev.Payload)
					}
				}
			}

			kind := m.e.Last().StepKind
			for _, p := range []string{"p1", "p2"} {
				if len(m.view(p).Affordances) == 0 {
					continue
				}
				n, view := len(eyes.in), m.view(p)
				if _, err := m.e.RunBot(p, "greedy"); err != nil {
					t.Fatal(err)
				}
				if len(eyes.in) != n+1 || eyes.in[n].ActorID != p {
					t.Fatalf("CallBot was called with %+v", eyes.in[n:])
				}
				seen(p, "the bot input", eyes.in[n].View)
				told(p, "the bot input", eyes.in[n])
				if !equalJSON(t, view, eyes.in[n].View) {
					t.Fatalf("the bot of %s sees more or less than %s", p, p)
				}
			}
			rep, err := m.e.Step()
			if err != nil {
				t.Fatal(err)
			}
			if rep.Status == abi.GateEnded {
				break
			}
			if !rep.Committed {
				t.Fatalf("seed %d: stuck after a %s step: %+v", seed, kind, rep)
			}
			if m.e.Last().StepKind == "replacement" {
				replaced++
			}
			look()
		}
		m.verify()
	}
	if replaced < 12 {
		t.Errorf("only %d replacements were played", replaced)
	}
}

func equalJSON(t *testing.T, a, b any) bool {
	t.Helper()
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	return string(x) == string(y)
}

// Two matches that differ only in what p1 cannot know look the same to p1.
func TestHiddenBenchChangesNothing(t *testing.T) {
	stream := func(bench abi.Value) string {
		m := start(t, 11, teams(roster("cragmaw", "tidefin"), abi.List(mon("thornback", 80, false), bench)))
		var out []any
		for range 3 {
			out = append(out, m.view("p1"), m.view("fan"))
			out = append(out, m.run("rejected", m.act("p1", "switch_monster", "mon_4"))[0])
			res, err := m.e.RunBot("p1", "greedy")
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, res)
			m.run("", m.act("p2", "use_move", "shell_guard"))
		}
		out = append(out, m.chronicle("p1"), m.chronicle("fan"))
		b, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if a, b := stream(mon("voltkit", 54, false)), stream(mon("galewing", 3, true)); a != b {
		t.Errorf("p1 can tell the benches apart:\n%s\n%s", a, b)
	}
}

// Nobody is offered a switch without a monster to send in.
func TestNoSwitchWithoutBench(t *testing.T) {
	m := start(t, 1, teams(abi.List(mon("cragmaw", 84, false), mon("tidefin", 0, false)), roster("voltkit", "galewing")))
	for who, want := range map[string]int{"p1": 1, "p2": 2} {
		if got := m.view(who).Affordances; len(got) != want {
			t.Errorf("%s may %+v", who, got)
		}
	}
}

func TestSpectator(t *testing.T) {
	m := start(t, 3, nil)
	v := m.view("fan")
	if len(v.Entities) != 5 || len(v.Relations) != 2 || len(v.Affordances) != 0 {
		t.Errorf("a spectator sees %+v", v)
	}
	q := m.act("fan", "use_move", "tackle")
	q.Role = "spectator"
	if res := m.run("rejected", q); res[0].Status != "rejected" {
		t.Errorf("a spectator plays: %+v", res[0])
	}
}

// ---- extending the cartridge ----

// extended returns the cartridge's own files with the additions of a fixture
// appended to them.
func extended(t *testing.T, fixture string) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	base := os.DirFS(".")
	err := fs.WalkDir(base, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".star" {
			return err
		}
		b, err := fs.ReadFile(base, p)
		if more, merr := os.ReadFile(filepath.Join("testdata", fixture, p+".add")); merr == nil {
			b = append(b, more...)
		}
		out[p] = &fstest.MapFile{Data: b}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSeventhSpecies(t *testing.T) {
	files := extended(t, "seventh_species")
	cart, err := starlark.LoadFS(files, teams(roster("duskowl", "voltkit"), roster("thornback", "duskowl")))
	if err != nil {
		t.Fatal(err)
	}
	m := startCart(t, 3, cart)
	for _, a := range m.view("p1").Affordances {
		if a.Verb == "use_move" && !slices.Equal(a.DynamicEnums["move"], []string{"mirror_dive", "gust"}) {
			t.Fatalf("duskowl may %v", a.DynamicEnums)
		}
	}
	if _, err := cli.Play(m.e, greedyPair, nil); err != nil { // the bot takes to it unchanged
		t.Fatal(err)
	}
	evs := m.chronicle("ref")
	recoil := slices.ContainsFunc(evs, func(ev store.ActorEvent) bool { return ev.Type == "damaged" && ev.Payload["by"].String == "recoil" })
	if len(of(evs, "mirrored")) == 0 || !recoil {
		t.Error("mirror_dive was never used")
	}
	m.verifyFromEveryCheckpoint()

	drawn := 0 // a match without teams draws from seven now
	for seed := range uint64(10) {
		if cart, err = starlark.LoadFS(files, nil); err != nil {
			t.Fatal(err)
		}
		for _, e := range startCart(t, seed, cart).view("ref").Entities {
			if e.Props["species"].String == "duskowl" {
				drawn++
			}
		}
	}
	if drawn == 0 {
		t.Error("duskowl was never drawn")
	}
}

// ---- throughput ----

// BenchmarkMonbattle100Matches plays 100 whole matches between two greedy bots,
// each with its own seed and world, in memory.
func BenchmarkMonbattle100Matches(b *testing.B) {
	cart, err := starlark.LoadDir(".", nil)
	if err != nil {
		b.Fatal(err)
	}
	const matches = 100
	b.ReportAllocs()
	steps := uint64(0)
	for b.Loop() {
		for seed := range uint64(matches) {
			e, err := engine.New(store.NewMem(store.Meta{WorldSeed: seed}), cart, cast[:2], engine.Options{})
			if err != nil {
				b.Fatal(err)
			}
			rep, err := cli.Play(e, greedyPair, nil)
			if err != nil || rep.Status != abi.GateEnded {
				b.Fatalf("seed %d: %+v, %v", seed, rep, err)
			}
			steps += e.Last().Step
		}
	}
	b.ReportMetric(float64(b.N*matches)/b.Elapsed().Seconds(), "matches/sec")
	b.ReportMetric(float64(steps)/float64(b.N*matches), "steps/match")
}
