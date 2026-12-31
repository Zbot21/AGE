package story

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/archive"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

type obj = map[string]abi.Value

func open(t testing.TB, path string) *archive.Reader {
	t.Helper()
	r, err := archive.Open(path, archive.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

var all = Options{ToStep: ^uint64(0), Rationales: true, Channels: true, ReconstructViews: true, CausalDepth: 3}

type record = map[string]any

func decode(t testing.TB, b []byte) (out []record) {
	t.Helper()
	for line := range bytes.Lines(b) {
		var r record
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		out = append(out, r)
	}
	return out
}

func export1(t testing.TB, path string, opts Options) ([]record, Report) {
	t.Helper()
	var b bytes.Buffer
	rep, err := JSONL(&b, open(t, path), opts)
	if err != nil {
		t.Fatal(err)
	}
	return decode(t, b.Bytes()), rep
}

func ofType(rs []record, typ string) []record {
	return slices.DeleteFunc(slices.Clone(rs), func(r record) bool { return r["record_type"] != typ })
}

func beats(rs []record, typ string) []record {
	return slices.DeleteFunc(ofType(rs, "beat"), func(r record) bool { return r["type"] != typ })
}

// triggers is triggered_by as text.
func triggers(r record) string {
	var out []string
	for _, x := range r["triggered_by"].([]any) {
		x := x.(record)
		out = append(out, fmt.Sprint(x["actor_id"], "/", x["request_id"]))
	}
	return strings.Join(out, " ")
}

func markdown(t testing.TB, path string, opts Options) string {
	t.Helper()
	var b bytes.Buffer
	if _, err := Markdown(&b, open(t, path), opts); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func has(t testing.TB, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("there is no %q in\n%s", p, text)
		}
	}
}

func fork(t testing.TB, run *playtest.Run, step uint64, upgrade *engine.Cartridge) *playtest.Run {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fork.sqlite")
	if err := engine.ForkSQLite(run.Path, starlark.Load, step, path, "what if", store.SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	return playtest.Continue(t, path, upgrade, engine.Options{})
}

func TestMonbattle(t *testing.T) {
	run := playtest.Record(t, 7, playtest.Duel(t), playtest.Trainers, engine.Options{CheckpointEvery: 4})
	run.Bots("greedy", 1000)
	last := run.E.Last()
	run.Close()
	rs, rep := export1(t, run.Path, all)
	meta := rs[0]
	if meta["record_type"] != "meta" || meta["schema_version"] != "AGE_STORY_V1_JSONL" || meta["world_seed"] != "7" || meta["to_step"] != float64(last.Step) ||
		meta["total_time"] != float64(last.Time) || meta["outcome"].(record)["source"] != "gate" || meta["outcome"].(record)["status"] != "ended" || meta["parent_run_id"] != nil {
		t.Errorf("meta is %v", meta)
	}
	actors := ofType(rs, "actor")
	if len(actors) != 2 || rs[1]["record_type"] != "actor" || rs[2]["record_type"] != "actor" || actors[0]["initial_role"] != "player" ||
		actors[0]["model_spans"].([]any)[0].(record)["model_id"] != "bot:greedy" {
		t.Errorf("actors are %v", actors)
	}
	for _, a := range ofType(rs, "action") {
		if a["view_verification"] != "verified_reconstructed" || a["rationale"] == nil || a["observed_view_hash"] == nil {
			t.Errorf("got %v", a)
		}
	}
	if n := len(ofType(rs, "action")); rep.Actions != n || rep.Views[archive.ViewReconstructed] != n || rep.Beats != len(ofType(rs, "beat")) {
		t.Errorf("got %+v", rep)
	}
	// A hook found out that the monster fainted, but an actor brought it about. The
	// other actor used the same request_id.
	fainted := beats(rs, "fainted")
	if len(fainted) == 0 {
		t.Fatal("nobody fainted")
	}
	for _, f := range fainted {
		if got := triggers(f); strings.Count(got, "/engine:bot@") != 1 || strings.HasPrefix(got, f["payload"].(record)["trainer"].(string)) {
			t.Errorf("%v goes back to %s", f, got)
		}
	}
	steps := []float64{}
	for _, r := range rs[3:] {
		steps = append(steps, r["step"].(float64))
	}
	if !slices.IsSorted(steps) {
		t.Error("the records are not in order")
	}

	part := all
	part.FromStep, part.ToStep, part.MinSalience, part.Rationales, part.ReconstructViews = 2, 5, 60, false, false
	some, _ := export1(t, run.Path, part)
	for _, r := range some[3:] {
		if s := r["step"].(float64); s < 2 || s > 5 || r["record_type"] == "beat" && r["salience"].(float64) < 60 || r["rationale"] != nil || r["view_verification"] != nil {
			t.Errorf("got %v", r)
		}
	}
	md := markdown(t, run.Path, all)
	has(t, md, "# monbattle", "- World seed: 7", "| p1 | player | bot:greedy", "**fainted**", "- caused by\n  - damaged", "- triggered by p", "- led to\n", "view `verified_reconstructed`", "  > ")
}

func TestBeyondTheEnd(t *testing.T) {
	run := playtest.Record(t, 7, playtest.Duel(t), playtest.Trainers, engine.Options{})
	last := run.Bots("greedy", 3)
	run.Close()
	opts := Options{FromStep: 500, ToStep: 600}
	rs, _ := export1(t, run.Path, opts)
	if rs[0]["from_step"] != 500.0 || rs[0]["to_step"] != 500.0 || len(ofType(rs, "action"))+len(ofType(rs, "beat")) != 0 {
		t.Errorf("got %v", rs)
	}
	has(t, markdown(t, run.Path, opts), fmt.Sprintf("- Shown: no steps, as step 500 is after the last one, %d\n", last))
}

// Causes stand below what they led to, not below whatever comes before them.
func TestCausesAsATree(t *testing.T) {
	node := func(id string, depth int) archive.CausalNode {
		return archive.CausalNode{EventRecord: archive.EventRecord{EventRow: store.EventRow{Event: abi.Event{EventID: id, Type: id}}}, Depth: depth}
	}
	var b bytes.Buffer
	s := &sheet{out: bufio.NewWriter(&b)}
	s.causes(&archive.CausalGraph{Root: "root", Nodes: []archive.CausalNode{node("c", -2), node("d", -2), node("a", -1), node("b", -1), node("root", 0)},
		Edges: []archive.CausalEdge{{Cause: "a", Effect: "root"}, {Cause: "b", Effect: "a"}, {Cause: "b", Effect: "root"}, {Cause: "c", Effect: "b"}, {Cause: "d", Effect: "a"}, {Cause: "d", Effect: "b"}}})
	s.out.Flush()
	var got []string
	for line := range strings.Lines(b.String()) {
		if line, _, ok := strings.Cut(line, " `"); ok {
			got = append(got, line)
		}
	}
	if want := []string{"  - b", "    - c", "  - a", "    - d"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestScarredWorldWithoutDeltas(t *testing.T) {
	cart := playtest.Cartridge(t, "cartridges/scarred_world", obj{"ore": abi.Int(25)})
	run := playtest.Record(t, 1, cart, []abi.ActorRecord{{ActorID: "a", Role: "polity"}, {ActorID: "b", Role: "polity"}}, engine.Options{AuditMode: store.AuditOff})
	for _, id := range []string{"t1", "t2"} {
		for _, p := range []string{"a", "b"} {
			run.Look(p)
			run.Do(p, id, "mine", obj{"amount": abi.Int(10)})
		}
		run.Step()
	}
	run.Close()
	rs, rep := export1(t, run.Path, all)
	if rep.Views[archive.ViewReconstructed] != 4 {
		t.Errorf("got %+v", rep)
	}
	if got := triggers(beats(rs, "rationed")[0]); got != "a/t2 b/t2" {
		t.Errorf("rationed goes back to %q", got)
	}
	if got := triggers(beats(rs, "ruin_formed")[0]); got != "" {
		t.Errorf("ruin_formed goes back to %q", got)
	}
	if o := rs[0]["outcome"].(record); o["status"] != "wait" {
		t.Errorf("got %v", o)
	}
	for _, a := range ofType(rs, "actor") {
		if a["roles_inferred"] != true {
			t.Errorf("got %v", a)
		}
	}
	has(t, markdown(t, run.Path, all), "Outcome: not over yet", "## Time 202, silence")
}

func keepers(t *testing.T, fuel int64) *playtest.Run {
	return playtest.Record(t, 1, playtest.Cartridge(t, "pkg/story/testdata/vigil", obj{"fuel": abi.Int(fuel)}), []abi.ActorRecord{{ActorID: "ann", Role: "keeper"}}, engine.Options{RecordViews: true})
}

// tend keeps the fire until a step, and then lets it go out.
func tend(run *playtest.Run, model string, turns int, sleep int64) {
	for i := 0; ; i++ {
		v := run.Look("ann")
		if v.Status == abi.GateEnded {
			return
		}
		req := abi.ActionRequest{RequestID: fmt.Sprint("r", run.E.Last().Step), BasisStep: v.Step, ActorID: "ann", ModelID: model, Verb: "tend", Rationale: "it is <b>cold</b> | `" + model + "`\n# and dark"}
		if i >= turns {
			req.Verb, req.Args = "sleep", obj{"hours": abi.Int(sleep)}
		}
		if got := run.Submit(req); got != "pending" {
			run.T.Fatal(got)
		}
		run.Step()
	}
}

func TestEndingAndTimers(t *testing.T) {
	run := keepers(t, 2)
	tend(run, "m", 4, 5)
	run.Close()
	rs, _ := export1(t, run.Path, all)
	if o := rs[0]["outcome"].(record); o["source"] != "game_end" || o["outcome"] != "dark" || o["reason"] != "nobody tended the fire" {
		t.Errorf("got %v", o)
	}
	if got := triggers(beats(rs, "bell")[0]); got != "" {
		t.Errorf("the bell goes back to %q", got)
	}
	if got := triggers(beats(rs, "woke")[0]); got != "ann/r4" {
		t.Errorf("waking goes back to %q", got)
	}
	opts := all
	opts.MinSalience = 50
	md := markdown(t, run.Path, opts)
	has(t, md, "- Outcome: dark: nobody tended the fire", "  > it is &lt;b\\>cold&lt;/b\\> \\| \\`m\\`\n  > \\# and dark", "`sleep(hours = 5)`")
	if strings.Contains(md, "**tended**") || strings.Contains(md, "<b>") {
		t.Error(md)
	}
}

func TestChannels(t *testing.T) {
	run := playtest.Record(t, 1, playtest.Cartridge(t, "pkg/runtime/starlark/testdata/parley", nil),
		[]abi.ActorRecord{{ActorID: "ann", Role: "player", EntityID: "e_ann"}, {ActorID: "bob", Role: "player", EntityID: "e_bob"}, {ActorID: "cat", Role: "player", EntityID: "e_cat"}}, engine.Options{})
	say := func(id, actor string, args obj) {
		t.Helper()
		run.Look(actor)
		if got := run.Do(actor, id, "post_message", args); got != "pending" {
			t.Fatal(got)
		}
		run.Step()
	}
	say("m1", "bob", obj{"channel_id": abi.Str("square"), "body": abi.Str("hello")})
	say("m2", "ann", obj{"channel_id": abi.Str("square"), "body": abi.Str("I am <i>cat</i>"), "claimed_sender_id": abi.Str("cat")})
	say("m3", "ann", obj{"channel_id": abi.Str("den"), "body": abi.Str("late"), "deliver_delay_time": abi.Int(1)})
	for i := range 3 {
		if i == 1 {
			if _, err := run.E.Control(abi.ControlInput{ControlID: "tick", Kind: "advance"}); err != nil {
				t.Fatal(err)
			}
		}
		say(fmt.Sprint("n", i), "bob", obj{"channel_id": abi.Str("square"), "body": abi.Str("tick")})
	}
	run.Close()
	opts := all
	opts.MinSalience = 90
	rs, rep := export1(t, run.Path, opts)
	msgs := ofType(rs, "channel_msg")
	if rep.Messages != len(msgs) || len(ofType(rs, "beat")) != 0 || rep.Views[archive.ViewReconstructed] != 6 {
		t.Fatalf("got %+v", rep)
	}
	find := func(event, body string) record {
		i := slices.IndexFunc(msgs, func(m record) bool { return m["event"] == event && m["body"] == body })
		if i < 0 {
			t.Fatalf("no %s %q in %v", event, body, msgs)
		}
		return msgs[i]
	}
	if m := find(posted, "hello"); m["channel_id"] != "square" || m["seq"] != 1.0 || m["true_sender"] != "bob" || m["forged"] != false {
		t.Errorf("got %v", m)
	}
	if m := find(posted, "I am <i>cat</i>"); m["claimed_sender"] != "cat" || m["true_sender"] != "ann" || m["forged"] != true {
		t.Errorf("got %v", m)
	}
	find(posted, "late")
	if m := find(delivered, "late"); m["true_sender"] != "ann" || m["forged"] != false {
		t.Errorf("got %v", m)
	}
	has(t, markdown(t, run.Path, opts), "ann as cat in `square`, message 2, says:\n\n> I am &lt;i\\>cat&lt;/i\\>")
}

// ---- diff ----

func compareRuns(t *testing.T, base, fork string, salience int64) ([]record, string) {
	t.Helper()
	var j, m bytes.Buffer
	if err := DiffJSONL(&j, open(t, base), open(t, fork), DiffOptions{MinSalience: salience}); err != nil {
		t.Fatal(err)
	}
	if err := DiffMarkdown(&m, open(t, base), open(t, fork), DiffOptions{MinSalience: salience}); err != nil {
		t.Fatal(err)
	}
	return decode(t, j.Bytes()), m.String()
}

// layout tells for each diff_step which steps are next to each other.
func layout(rs []record) string {
	var out []string
	at := func(s any) string {
		if s == nil {
			return "-"
		}
		return fmt.Sprint(s.(record)["step"])
	}
	for _, r := range ofType(rs, "diff_step") {
		out = append(out, fmt.Sprintf("%v%v%v:%s|%s", r["time"], r["step_kind"], r["index_within_group"], at(r["base"]), at(r["fork"])))
	}
	return strings.Join(out, " ")
}

func TestDiffModelSwapWithJump(t *testing.T) {
	base := keepers(t, 2)
	tend(base, "old", 3, 2) // sleeps at time 4, wakes at 6
	other := fork(t, base, 1, nil)
	tend(other, "new", 0, 3) // sleeps at time 2, wakes at 5
	base.Close()
	other.Close()
	rs, md := compareRuns(t, base.Path, other.Path, 60)
	meta := rs[0]
	if meta["fork_step"] != 1.0 || meta["lineage"] != "parent_run_id" || meta["fork_note"] != "what if" || meta["same_outcome"] != true {
		t.Errorf("got %v", meta)
	}
	cause := meta["fork_causes"].([]any)
	if len(cause) != 1 || cause[0].(record)["kind"] != "model_swap" || cause[0].(record)["actor_id"] != "ann" || fmt.Sprint(cause[0].(record)["base"], cause[0].(record)["fork"]) != "[old] [new]" {
		t.Errorf("got %v", cause)
	}
	if got, want := layout(rs), "2turn0:2|2 3turn0:3|- 3dream0:-|3 4turn0:4|- 5dream0:-|4 6dream0:5|- 6turn0:-|5 7turn0:6|-"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	has(t, md, "- Note: what if", "- Model of ann: old became new", "Both runs come to the same end.", "| | Base, no such step | Fork, step 4 |",
		"| ann | `tend()`, committed, by old<br>“it is &lt;b\\>cold&lt;/b\\> \\| \\`old\\` \\# and dark” | `sleep(hours = 3)`, committed, by new")

	// Two forks of one run are compared from where they part.
	again := fork(t, base, 1, nil)
	tend(again, "newer", 1, 3)
	again.Close()
	if rs, _ = compareRuns(t, other.Path, again.Path, 60); rs[0]["fork_step"] != 1.0 || rs[0]["lineage"] != "state_hash" {
		t.Errorf("got %v", rs[0])
	}
	stranger := keepers(t, 3)
	tend(stranger, "x", 0, 1)
	stranger.Close()
	if err := DiffJSONL(&bytes.Buffer{}, open(t, base.Path), open(t, stranger.Path), DiffOptions{}); !errors.Is(err, ErrUnrelated) {
		t.Errorf("got %v", err)
	}
}

func TestDiffRuleSwap(t *testing.T) {
	base := playtest.Record(t, 7, playtest.Duel(t), playtest.Trainers, engine.Options{})
	base.Bots("greedy", 1000)
	storm := playtest.Cartridge(t, "cartridges/monbattle", obj{"weather": abi.Str("storm")})
	other := fork(t, base, 5, &storm)
	other.Bots("greedy", 1000)
	base.Close()
	other.Close()
	rs, md := compareRuns(t, base.Path, other.Path, 75)
	cause := rs[0]["fork_causes"].([]any)
	if len(cause) != 1 || cause[0].(record)["kind"] != "rule_swap" {
		t.Errorf("got %v", cause)
	}
	if strings.Contains(fmt.Sprint(rs[0]), "seed") {
		t.Error("the seed is no cause")
	}
	for _, s := range ofType(rs, "diff_step") {
		if s["base"] != nil && s["fork"] != nil && len(s["base"].(record)["actions"].([]any)) != len(s["fork"].(record)["actions"].([]any)) {
			t.Errorf("a step is next to one of another kind: %v", s)
		}
	}
	has(t, md, "- Rules: monbattle 1.0.0", "Last step in common: 5")
}

// Replacement steps move the numbers of the turns after them, not their places.
func TestPairs(t *testing.T) {
	line := func(kinds ...string) (out []tick) {
		seen := map[string]int{}
		for i, k := range kinds {
			out = append(out, tick{step: uint64(i), kind: k, index: seen[k]})
			seen[k]++
		}
		return out
	}
	show := func(ps []pair) string {
		var out []string
		for _, p := range ps {
			a, b := "-", "-"
			if p.a != nil {
				a = fmt.Sprint(p.a.kind, p.a.index)
			}
			if p.b != nil {
				b = fmt.Sprint(p.b.kind, p.b.index)
			}
			out = append(out, a+"|"+b)
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		a, b []tick
		want string
	}{
		{line("t", "r", "t"), line("t", "t"), "t0|t0 r0|- t1|t1"},
		{line("t"), line("r", "t", "s"), "-|r0 t0|t0 -|s0"},
		{line("a", "b"), line("b", "x", "a"), "a0|a0 b0|b0 -|x0"},
		{line("a"), nil, "a0|-"},
		{nil, line("a"), "-|a0"},
	} {
		if got := show(pairs(c.a, c.b)); got != c.want && got != "-|x0 a0|a0 b0|b0" {
			t.Errorf("got %s, want %s", got, c.want)
		}
	}
}

func TestTextIsHarmless(t *testing.T) {
	for in, want := range map[string]string{"a`b": "`` a`b ``", "": "`  `", "x": "`x`", "```": "```` ``` ````"} {
		if got := code(in); got != want {
			t.Errorf("code(%q) is %q, want %q", in, got, want)
		}
	}
	if got := quote("1. a\n\n---\n<script>‮", "> "); got != "&#49;. a\n> \n> &#45;--\n> &lt;script\\>\\u202e" {
		t.Errorf("got %q", got)
	}
}
