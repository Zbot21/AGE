// Package mafia_test plays the mafia cartridge through the real engine.
package mafia_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

type obj = map[string]abi.Value

// orders are targets by actor.
type orders = map[string]string

const (
	town, den, lounge = "chan:town_square", "chan:mafia_den", "chan:dead_lounge"
	dayTalk, dayVote  = "day_discussion", "day_vote"
	nightTalk         = "night_mafia_chat"
	nightActions      = "night_actions"
	deadTalk          = "dead_react"
)

// The seats: p1 and p2 are mafia (p2 the framer, if there is one), p3 is the
// doctor, p4 the detective, and the rest are villagers.
var roles = abi.Map(obj{"p1": abi.Str("mafia"), "p2": abi.Str("mafia"), "p3": abi.Str("doctor"), "p4": abi.Str("detective"),
	"p5": abi.Str("villager"), "p6": abi.Str("villager"), "p7": abi.Str("villager")})

var nightVerbs = map[string]string{"p1": "mafia_kill", "p2": "mafia_frame", "p3": "doctor_protect", "p4": "detective_investigate"}

func players() (out []abi.ActorRecord) {
	for i := range 7 {
		out = append(out, abi.ActorRecord{ActorID: fmt.Sprintf("p%d", i+1), Role: "player"})
	}
	return out
}

func cast() []abi.ActorRecord {
	return append(players(), abi.ActorRecord{ActorID: "ref", Role: "dm"}, abi.ActorRecord{ActorID: "eye", Role: "observer"}, abi.ActorRecord{ActorID: "fan", Role: "spectator"})
}

type match struct {
	t  *testing.T
	e  *engine.Engine
	b  *store.SQLite
	db string
	n  int

	after func() // called after every step
}

func with(more obj) obj {
	out := obj{"fixed_roles": roles}
	maps.Copy(out, more)
	return out
}

func open(t *testing.T, seed uint64, config obj, actors []abi.ActorRecord) *match {
	t.Helper()
	cart, err := starlark.LoadDir(".", config)
	if err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(t.TempDir(), "match.db")
	b, err := store.CreateSQLite(db, store.Meta{WorldSeed: seed}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	e, err := engine.New(b, cart, actors, engine.Options{CheckpointEvery: 10})
	if err != nil {
		t.Fatal(err)
	}
	return &match{t: t, e: e, b: b, db: db}
}

func start(t *testing.T, more obj) *match {
	t.Helper()
	return open(t, 1, with(more), cast())
}

func (m *match) request(actor, verb string, args obj) abi.ActionRequest {
	m.n++
	return abi.ActionRequest{RequestID: fmt.Sprintf("r%d", m.n), ActorID: actor, BasisStep: m.e.Last().Step, Verb: verb, Args: args,
		Rationale: "SECRET rationale", ModelID: "SECRET model"}
}

func (m *match) try(reqs ...abi.ActionRequest) []engine.Result {
	m.t.Helper()
	res, err := m.e.SubmitAndRun(reqs...)
	if err != nil {
		m.t.Fatal(err)
	}
	m.idle()
	return res
}

func (m *match) run(reqs ...abi.ActionRequest) {
	m.t.Helper()
	for i, r := range m.try(reqs...) {
		if r.Status != store.StatusCommitted {
			m.t.Fatalf("%s %v by %s in %s: %+v", reqs[i].Verb, reqs[i].Args, reqs[i].ActorID, m.phase(), r)
		}
	}
}

// idle runs the steps that wait for nobody.
func (m *match) idle() {
	m.t.Helper()
	for committed := true; committed; {
		if m.after != nil {
			m.after()
		}
		rep, err := m.e.Step()
		if err != nil {
			m.t.Fatal(err)
		}
		committed = rep.Committed
	}
}

func (m *match) post(actor, channel, body string) {
	m.t.Helper()
	m.run(m.request(actor, "post_message", obj{"channel_id": abi.Str(channel), "body": abi.Str(body)}))
}

func (m *match) pass(actor string) {
	m.t.Helper()
	m.run(m.request(actor, "pass", nil))
}

func (m *match) lounge(body string) abi.ActionRequest {
	return m.request("", "post_message", obj{"channel_id": abi.Str(lounge), "body": abi.Str(body)})
}

// dead gives the lounge to the dead: each says its text, or passes without one.
func (m *match) dead(texts orders) {
	m.t.Helper()
	m.want(deadTalk)
	var reqs []abi.ActionRequest
	for _, a := range m.awaited() {
		r := m.request(a, "pass", nil)
		if texts[a] != "" {
			r = m.lounge(texts[a])
			r.ActorID = a
		}
		reqs = append(reqs, r)
	}
	m.run(reqs...)
}

// hush lets everybody pass until a discussion is over.
func (m *match) hush(phase string) {
	m.t.Helper()
	m.want(phase)
	for m.phase() == phase {
		for _, a := range m.awaited() {
			if m.phase() == phase {
				m.pass(a)
			}
		}
	}
}

func (m *match) target(actor, verb, target string) abi.ActionRequest {
	return m.request(actor, verb, obj{"target_id": abi.Str(target)})
}

// vote goes from the discussion to the end of the vote. Whoever is not named abstains.
func (m *match) vote(ballots orders) {
	m.t.Helper()
	if m.phase() == deadTalk {
		m.dead(nil)
	}
	if m.phase() == dayTalk {
		m.hush(dayTalk)
	}
	m.want(dayVote)
	var reqs []abi.ActionRequest
	for _, a := range m.awaited() {
		target := ballots[a]
		if target == "" {
			target = "abstain"
		}
		reqs = append(reqs, m.target(a, "cast_vote", target))
	}
	m.run(reqs...)
}

// out is a unanimous vote.
func (m *match) out(victim string) {
	m.t.Helper()
	all := orders{}
	for i := range 7 {
		all[fmt.Sprintf("p%d", i+1)] = victim
	}
	m.vote(all)
}

// night goes from the den to the morning. The verb of an order follows from the
// actor, unless the order names it, as in "mafia_kill p5".
func (m *match) night(o orders) {
	m.t.Helper()
	if m.phase() == nightTalk {
		m.hush(nightTalk)
	}
	m.want(nightActions)
	var reqs []abi.ActionRequest
	for _, a := range slices.Sorted(maps.Keys(o)) {
		verb, target, named := strings.Cut(o[a], " ")
		if !named {
			verb, target = nightVerbs[a], o[a]
		}
		reqs = append(reqs, m.target(a, verb, target))
	}
	m.run(reqs...)
	m.passNight()
}

func (m *match) passNight() {
	m.t.Helper()
	if m.phase() == nightActions && m.prop("game:config", "outcome").String == "" {
		m.t.Fatalf("the night still waits for %v", m.awaited())
	}
}

// awaited lists the players the gate waits for who have not acted.
func (m *match) awaited() []string {
	m.t.Helper()
	ids, err := m.e.Absent()
	if err != nil {
		m.t.Fatal(err)
	}
	return slices.DeleteFunc(ids, func(id string) bool { return id == "ref" })
}

func (m *match) wantAwaited(ids ...string) {
	m.t.Helper()
	if got := m.awaited(); !slices.Equal(got, ids) {
		m.t.Fatalf("%s waits for %v, want %v", m.phase(), got, ids)
	}
}

func (m *match) want(phase string) {
	m.t.Helper()
	if got := m.phase(); got != phase {
		m.t.Fatalf("the phase is %s, want %s", got, phase)
	}
}

func (m *match) phase() string { m.t.Helper(); return m.prop("phase:current", "name").String }

func (m *match) view(actor string) abi.StateSnapshot {
	m.t.Helper()
	v, err := m.e.View(actor)
	if err != nil {
		m.t.Fatal(err)
	}
	return v
}

func find(v abi.StateSnapshot, id string) *abi.Entity {
	if i := slices.IndexFunc(v.Entities, func(e abi.Entity) bool { return e.ID == id }); i >= 0 {
		return &v.Entities[i]
	}
	return nil
}

func (m *match) prop(id, prop string) abi.Value {
	m.t.Helper()
	e := find(m.view("eye"), id)
	if e == nil {
		m.t.Fatalf("no entity %s", id)
	}
	return e.Props[prop]
}

func (m *match) alive(actor string) bool { m.t.Helper(); return m.prop("player:"+actor, "alive").Bool }

// choices are what a verb offers an actor now, or nil if it is not offered.
func (m *match) choices(actor, verb string) []string {
	m.t.Helper()
	for _, a := range m.view(actor).Affordances {
		if a.Verb == verb {
			return a.DynamicEnums["target_id"]
		}
	}
	return nil
}

func (m *match) chronicle(actor string, kinds ...string) []store.ActorEvent {
	m.t.Helper()
	evs, err := m.e.Chronicle(actor, 0, 100000)
	if err != nil {
		m.t.Fatal(err)
	}
	if len(kinds) > 0 {
		evs = slices.DeleteFunc(evs, func(ev store.ActorEvent) bool { return !slices.Contains(kinds, ev.Type) })
	}
	return evs
}

// last is the latest event of a kind that an actor saw.
func (m *match) last(actor, kind string) store.ActorEvent {
	m.t.Helper()
	evs := m.chronicle(actor, kind)
	if len(evs) == 0 {
		m.t.Fatalf("%s has seen no %s", actor, kind)
	}
	return evs[len(evs)-1]
}

func (m *match) force() { m.t.Helper(); m.control("force_advance_step") }

func (m *match) control(kind string) {
	m.t.Helper()
	res, err := m.e.Control(abi.ControlInput{ControlID: fmt.Sprintf("c%d", m.n), Kind: kind, ActorID: "ref"})
	if err != nil || res.Status == store.StatusRejected {
		m.t.Fatal(res, err)
	}
	m.n++
	if rep, err := m.e.Step(); err != nil || !rep.Committed {
		m.t.Fatalf("%+v %v", rep, err)
	}
	m.idle()
}

func (m *match) ended(outcome, reason string) {
	m.t.Helper()
	rep, err := m.e.Step()
	if err != nil || rep.Status != abi.GateEnded || rep.EndReason != outcome {
		m.t.Fatalf("%+v %v, want the end: %s", rep, err, outcome)
	}
	end := m.chronicle("fan", "game_end")
	if len(end) != 1 || end[0].Salience != 100 || end[0].Payload["outcome"].String != outcome || (reason != "" && end[0].Payload["reason"].String != reason) {
		m.t.Fatalf("%+v, want one game_end: %s, %s", end, outcome, reason)
	}
	left := []abi.Value{}
	for i := range 7 {
		if id := fmt.Sprintf("p%d", i+1); m.alive(id) {
			left = append(left, abi.Str(id))
		}
	}
	if got := end[0].Payload["survivors"]; !got.Equal(abi.List(left...)) {
		m.t.Fatalf("survivors %v, want %v", got, left)
	}
}

func (m *match) verify() {
	m.t.Helper()
	rep, err := engine.Verify(m.b, starlark.Load, engine.VerifyOptions{StarlarkVersion: starlark.Version})
	if err != nil {
		m.t.Fatal(err)
	}
	if rep.LastStep != m.e.Last().Step {
		m.t.Fatalf("verified up to step %d of %d", rep.LastStep, m.e.Last().Step)
	}
}

func number(t *testing.T, id string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(strings.TrimPrefix(id, "ev_"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func jsonOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// ---- whole matches ----

func botMatch(t *testing.T, seed uint64, config obj) (*match, string) {
	t.Helper()
	m := open(t, seed, config, players())
	for {
		m.idle()
		absent, err := m.e.Absent()
		if err != nil {
			t.Fatal(err)
		}
		if len(absent) == 0 {
			break
		}
		for _, id := range absent {
			if res, err := m.e.RunBot(id, "heuristic"); err != nil || res.Status == store.StatusRejected {
				t.Fatalf("seed %d, %s: %+v %v", seed, id, res, err)
			}
		}
	}
	rep, err := m.e.Step()
	if err != nil || rep.Status != abi.GateEnded {
		t.Fatalf("seed %d: %+v %v", seed, rep, err)
	}
	return m, rep.EndReason
}

func TestFiftyBotMatches(t *testing.T) {
	variants := []obj{
		nil,
		{"enable_framer": abi.Bool(true)},
		{"detective_sanity": abi.Str("insane"), "day_discussion_mode": abi.Str("open_floor")},
		{"reveal_role_on_death": abi.Bool(true), "enable_framer": abi.Bool(true)},
		{"dead_chat_enabled": abi.Bool(false), "dead_reveal_roles": abi.Bool(false)},
	}
	wins := map[string]int{}
	for seed := range uint64(50) {
		m, outcome := botMatch(t, seed, variants[seed%uint64(len(variants))])
		wins[outcome]++
		end := m.chronicle("p1", "game_end")
		if len(end) != 1 || end[0].Payload["outcome"].String != outcome || end[0].Salience != 100 {
			t.Fatalf("seed %d ended with %s, but its closing event is %+v", seed, outcome, end)
		}
		rows, err := m.b.InputsAfter(0, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Kind != store.KindControl && (r.Status != store.StatusCommitted || r.Rationale == "" || r.ModelID != "bot:heuristic") {
				t.Errorf("seed %d: %+v", seed, r)
			}
		}
		m.verify()
		m.b.Close()
	}
	if wins["town"] == 0 || wins["mafia"] == 0 {
		t.Errorf("one side never won: %v", wins)
	}
	t.Log(wins)
}

func TestDraw(t *testing.T) {
	m := start(t, obj{"max_rounds": abi.Int(2)})
	for range 2 {
		m.vote(nil)
		m.night(orders{"p1": "p5", "p3": map[bool]string{true: "p5", false: "p6"}[m.prop("phase:current", "round").Int64 == 1], "p4": "p1"})
	}
	m.ended("draw", "max_rounds")
	m.verify()
}

func TestResume(t *testing.T) {
	m := start(t, nil)
	m.vote(orders{"p1": "p7"})
	m.post("p1", den, "before the break")
	if err := m.e.Close(); err != nil {
		t.Fatal(err)
	}
	e, err := engine.Resume(m.b, starlark.Load, nil, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	m.e = e
	m.want(nightTalk)
	m.wantAwaited("p2")
	m.night(orders{"p1": "p5", "p3": "p3", "p4": "p1"})
	m.verify()
}

func TestBadConfig(t *testing.T) {
	for name, c := range map[string]obj{
		"unknown":        {"revote": abi.Bool(true)},
		"type":           {"max_rounds": abi.Str("3")},
		"choice":         {"detective_sanity": abi.Str("naive")},
		"budget":         {"fixed_night_event_id_budget": abi.Int(23)},
		"huge budget":    {"fixed_night_event_id_budget": abi.Int(1 << 62)},
		"roles":          {"fixed_roles": abi.Map(obj{"p1": abi.Int(1)})},
		"role list":      {"fixed_roles": abi.Map(obj{"p1": abi.List()})},
		"steps":          {"fixed_night_chat_steps": abi.Int(13)},
		"cast":           {"fixed_roles": abi.Map(obj{"p1": abi.Str("mafia")})},
		"framer unasked": {"fixed_roles": abi.Map(func() obj { r := maps.Clone(roles.Map); r["p2"] = abi.Str("framer"); return r }())},
	} {
		cart, err := starlark.LoadDir(".", c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.New(store.NewMem(store.Meta{}), cart, cast(), engine.Options{}); err == nil || !strings.Contains(err.Error(), "mafia: ") {
			t.Errorf("%s: %v gave %v", name, c, err)
		}
	}
	cart, err := starlark.LoadDir(".", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, actors := range [][]abi.ActorRecord{players()[:6], append(players(), abi.ActorRecord{ActorID: "x", Role: "ghost"}), append(players()[:6], abi.ActorRecord{ActorID: "evt_p1", Role: "player"})} {
		if _, err := engine.New(store.NewMem(store.Meta{}), cart, actors, engine.Options{}); err == nil {
			t.Errorf("%v was accepted", actors)
		}
	}
}

// ---- the day ----

func TestSevenBallots(t *testing.T) {
	m := start(t, nil)
	ballots := orders{"p1": "p5", "p2": "p5", "p3": "p5", "p4": "p6", "p5": "p6", "p6": "p1", "p7": "abstain"}
	m.vote(ballots)
	cast := m.chronicle("fan", "vote_cast")
	if len(cast) != 7 {
		t.Fatalf("%d votes were announced", len(cast))
	}
	for _, ev := range cast {
		if ballots[ev.Payload["actor_id"].String] != ev.Payload["target_id"].String || ev.Salience != 30 {
			t.Errorf("%+v", ev)
		}
	}
	// What the tally found on game:day_votes, after all seven were merged.
	out := m.last("fan", "day_elimination")
	if got := out.Payload["ballots"].Map; len(got) != 7 || got["p7"].String != "abstain" || got["p6"].String != "p1" {
		t.Errorf("tallied %v", got)
	}
	if out.Payload["actor_id"].String != "p5" || out.Salience != 85 || len(out.CausedBy) != 3 || m.alive("p5") {
		t.Errorf("%+v", out)
	}
	if _, shown := out.Payload["revealed_role"]; shown || m.prop("player:p5", "revealed_role").String != "" {
		t.Error("the role of the dead was revealed")
	}
	if got := m.prop("player:p5", "votes_received_total").Int64; got != 3 {
		t.Errorf("p5 has %d votes", got)
	}
	for k, v := range find(m.view("eye"), "game:day_votes").Props {
		if v.String != "" {
			t.Errorf("%s is still %v", k, v)
		}
	}
	m.want(nightTalk)
	m.verify()
}

func TestNoElimination(t *testing.T) {
	for name, c := range map[string]struct {
		ballots orders
		kind    string
	}{
		"two lead":            {orders{"p1": "p5", "p2": "p5", "p3": "p5", "p4": "p6", "p5": "p6", "p6": "p6"}, "vote_tie"},
		"tied with abstained": {orders{"p1": "p5", "p2": "p5", "p3": "p5", "p4": "p6"}, "vote_tie"},
		"abstained":           {orders{"p1": "p5", "p2": "p5"}, "no_elimination"},
		"nobody":              {nil, "no_elimination"},
	} {
		m := start(t, nil)
		m.vote(c.ballots)
		if ev := m.last("fan", c.kind); ev.Salience != 60 {
			t.Errorf("%s: %+v", name, ev)
		}
		if n := len(m.chronicle("eye", "vote_tie", "no_elimination", "day_elimination")); n != 1 {
			t.Errorf("%s: %d results", name, n)
		}
		m.want(nightTalk)
	}
}

func TestRevealOnDeath(t *testing.T) {
	m := start(t, obj{"reveal_role_on_death": abi.Bool(true)})
	m.out("p2")
	if got := m.last("p5", "day_elimination").Payload["revealed_role"].String; got != "mafia" {
		t.Errorf("revealed %q", got)
	}
	m.night(orders{"p1": "p4", "p3": "p3", "p4": "p1"})
	if got := m.last("p5", "night_kill").Payload["revealed_role"].String; got != "detective" {
		t.Errorf("revealed %q", got)
	}
	if got := find(m.view("fan"), "player:p2").Props["revealed_role"].String; got != "mafia" {
		t.Errorf("a spectator sees %q", got)
	}
}

func TestTalkingStick(t *testing.T) {
	m := start(t, nil)
	// p2 posts too much text first, p3 passes at once, p5 passes after one post.
	turns := []string{"p1+", "p2!", "p2+", "p3-", "p4+", "p5+", "p6+", "p7+", "p1+", "p2+", "p4+", "p5-", "p6+", "p7+"}
	for i, turn := range turns {
		who := turn[:2]
		m.wantAwaited(who)
		index := m.prop("phase:current", "speaker_index")
		for _, p := range m.view("fan").Entities {
			if p.Kind == "phase" && len(p.Props) != 2 {
				t.Errorf("a spectator sees the phase as %v", p.Props)
			}
		}
		if mine := find(m.view(who), "phase:current").Props["is_your_turn"].Bool; !mine {
			t.Errorf("turn %d: %s is not told", i, who)
		}
		switch turn[2] {
		case '+':
			m.post(who, town, "hello")
		case '-':
			m.pass(who)
		case '!':
			res := m.try(m.request(who, "post_message", obj{"channel_id": abi.Str(town), "body": abi.Str(strings.Repeat("x", 1001))}))
			if res[0].Status != store.StatusRejected {
				t.Errorf("%+v", res[0])
			}
			if got := m.prop("phase:current", "speaker_index"); !got.Equal(index) {
				t.Errorf("a refused post moved the floor from %v to %v", index, got)
			}
		}
	}
	m.want(dayVote)
	if got := m.prop("player:p1", "town_messages_sent").Int64; got != 2 {
		t.Errorf("p1 has sent %d", got)
	}
	m.vote(nil)
	m.post("p1", den, "psst")
	if got := m.prop("player:p1", "town_messages_sent").Int64; got != 2 {
		t.Errorf("the den counts as the town: %d", got)
	}
}

func TestOpenFloor(t *testing.T) {
	m := start(t, obj{"day_discussion_mode": abi.Str("open_floor")})
	m.wantAwaited("p1", "p2", "p3", "p4", "p5", "p6", "p7")
	m.post("p7", town, "one")
	m.post("p7", town, "two")
	m.wantAwaited("p1", "p2", "p3", "p4", "p5", "p6")
	m.pass("p3")
	m.vote(nil)
	m.want(nightTalk)
	m.verify()
}

// TestCutShort: a referee's advance runs the vote and the night with whoever has
// acted. Silence then counts as abstention, and a night without a kill looks like
// one with a rescue.
func TestCutShort(t *testing.T) {
	m := start(t, nil)
	m.hush(dayTalk)
	submit := func(r abi.ActionRequest) {
		t.Helper()
		if _, err := m.e.Submit(r); err != nil {
			t.Fatal(err)
		}
		m.control("advance")
	}
	submit(m.target("p1", "cast_vote", "p5"))
	if m.last("fan", "no_elimination"); !m.alive("p5") {
		t.Error("one vote was enough")
	}
	m.hush(nightTalk)
	submit(m.target("p3", "doctor_protect", "p3"))
	if ev, p := m.last("fan", "dawn_peaceful"), m.places("fan")["dawn"]; ev.Salience != 65 || p != (place{5, 1, 23}) {
		t.Errorf("%+v at %+v", ev, p)
	}
	m.verify()
}

// TestAdvanceInTalk: an advance runs a step of a discussion, but no time passes.
func TestAdvanceInTalk(t *testing.T) {
	for _, mode := range []string{"talking_stick", "open_floor"} {
		m := start(t, obj{"day_discussion_mode": abi.Str(mode)})
		m.post("p1", town, "one")
		before, waits := m.e.Last(), m.awaited()
		m.control("advance")
		if now := m.e.Last(); now.Step != before.Step+1 || now.Time != before.Time {
			t.Errorf("%s: from step %d at %d to step %d at %d", mode, before.Step, before.Time, now.Step, now.Time)
		}
		m.wantAwaited(waits...)
		m.post(waits[len(waits)-1], town, "two")
		m.vote(nil)
		m.verify()
	}
}

// TestBotsRememberTheDetective: what a detective found out counts after their death.
func TestBotsRememberTheDetective(t *testing.T) {
	m := start(t, nil)
	for m.phase() == dayTalk {
		if a := m.awaited()[0]; a == "p4" && m.prop("player:p4", "town_messages_sent").Int64 == 0 {
			m.post(a, town, "I investigated p2: mafia.")
		} else {
			m.pass(a)
		}
	}
	m.vote(nil)
	m.night(orders{"p1": "p4", "p3": "p3", "p4": "p1"})
	m.dead(nil)
	m.hush(dayTalk)
	for _, a := range []string{"p3", "p5", "p6", "p7"} {
		if res, err := m.e.RunBot(a, "heuristic"); err != nil || res.Status == store.StatusRejected {
			t.Fatalf("%+v %v", res, err)
		}
	}
	m.run(m.target("p1", "cast_vote", "abstain"), m.target("p2", "cast_vote", "abstain"))
	if m.alive("p2") {
		t.Error("the town has forgotten the detective")
	}
}

// ---- the night ----

func TestNightResolution(t *testing.T) {
	framer, insane := obj{"enable_framer": abi.Bool(true)}, obj{"detective_sanity": abi.Str("insane")}
	both := obj{"enable_framer": abi.Bool(true), "detective_sanity": abi.Str("insane")}
	for name, c := range map[string]struct {
		config   obj
		orders   orders
		told     string
		poisoned bool
		reason   string
	}{
		"sane, town":            {nil, orders{"p1": "p7", "p3": "p3", "p4": "p5"}, "town", false, "none"},
		"sane, mafia":           {nil, orders{"p1": "p7", "p3": "p3", "p4": "p2"}, "mafia", false, "none"},
		"framed the same night": {framer, orders{"p1": "p7", "p2": "p5", "p3": "p3", "p4": "p5"}, "mafia", true, "framed"},
		"another was framed":    {framer, orders{"p1": "p7", "p2": "p6", "p3": "p3", "p4": "p5"}, "town", false, "none"},
		"a framer":              {framer, orders{"p1": "p7", "p2": "p6", "p3": "p3", "p4": "p2"}, "mafia", false, "none"},
		"insane, town":          {insane, orders{"p1": "p7", "p3": "p3", "p4": "p5"}, "mafia", true, "insane"},
		"insane, mafia":         {insane, orders{"p1": "p7", "p3": "p3", "p4": "p1"}, "town", true, "insane"},
		"insane, framed":        {both, orders{"p1": "p7", "p2": "p5", "p3": "p3", "p4": "p5"}, "town", false, "insane_and_framed"},
		"killed the same night": {framer, orders{"p1": "p4", "p2": "p5", "p3": "p3", "p4": "p5"}, "mafia", true, "framed"},
		"the target dies":       {nil, orders{"p1": "p5", "p3": "p3", "p4": "p5"}, "town", false, "none"},
	} {
		m := start(t, c.config)
		m.vote(nil)
		m.night(c.orders)
		got, truth, audit := m.last("p4", "investigation_result"), m.last("eye", "investigation_result"), m.last("ref", "investigation_audit")
		if got.Payload["result"].String != c.told || got.Payload["target_id"].String != c.orders["p4"] || got.Salience != 75 {
			t.Errorf("%s: the detective got %+v", name, got)
		}
		if p := audit.Payload; p["poisoned"].Bool != c.poisoned || p["reason"].String != c.reason || p["delivered_alignment"].String != c.told || audit.Salience != 40 {
			t.Errorf("%s: audit %+v", name, p)
		}
		framed := c.orders["p2"] != "" && c.orders["p2"] == c.orders["p4"]
		if want := map[bool]int{true: 2, false: 1}[framed]; len(truth.CausedBy) != want {
			t.Errorf("%s: caused by %v", name, truth.CausedBy)
		}
		if len(got.CausedBy) != 0 {
			t.Errorf("%s: the detective learns of the causes %v", name, got.CausedBy)
		}
		if framed && !slices.Contains(truth.CausedBy, m.last("eye", "night_intent_frame").EventID) {
			t.Errorf("%s: the frame is not among the causes", name)
		}
		if !slices.Equal(audit.CausedBy, truth.CausedBy) {
			t.Errorf("%s: the audit is caused by %v, the result by %v", name, audit.CausedBy, truth.CausedBy)
		}
		if m.alive(c.orders["p1"]) {
			t.Errorf("%s: %s lives", name, c.orders["p1"])
		}
		log := find(m.view("p4"), "player:p4").Props["investigation_log"].List
		if len(log) != 1 || log[0].Map["result"].String != c.told {
			t.Errorf("%s: log %v", name, log)
		}
		if n := len(find(m.view("eye"), "game:night_intents").Props); n != 0 {
			t.Errorf("%s: %d fields of the orders are left", name, n)
		}
		m.verify()
	}
}

func TestDoctor(t *testing.T) {
	m := start(t, nil)
	m.vote(nil)
	m.night(orders{"p1": "p5", "p3": "p5", "p4": "p1"})
	if !m.alive("p5") {
		t.Fatal("p5 was not saved")
	}
	save := m.last("eye", "doctor_save")
	want := []string{m.last("eye", "night_intent_kill").EventID, m.last("eye", "night_intent_protect").EventID}
	if !slices.Equal(save.CausedBy, want) || save.Salience != 90 {
		t.Errorf("%+v, want causes %v", save, want)
	}
	if dawn := m.last("eye", "dawn_peaceful"); dawn.Salience != 65 || !slices.Equal(dawn.CausedBy, []string{save.EventID}) {
		t.Errorf("%+v", dawn)
	}
	m.last("p3", "doctor_save")
	if n := len(m.chronicle("p1", "doctor_save")) + len(m.chronicle("p5", "doctor_save")) + len(m.chronicle("fan", "doctor_save")); n != 0 {
		t.Error("others know of the save")
	}
	if dawn := m.last("p6", "dawn_peaceful"); len(dawn.CausedBy) != 0 {
		t.Errorf("a villager learns of the causes %v", dawn.CausedBy)
	}

	m.vote(nil)
	m.hush(nightTalk)
	if got := m.choices("p3", "doctor_protect"); slices.Contains(got, "p5") || len(got) != 6 {
		t.Errorf("the doctor may choose from %v", got)
	}
	step := m.e.Last().Step
	res := m.try(m.target("p3", "doctor_protect", "p5"))
	if res[0].Status != store.StatusRejected || res[0].Code != "bad_args" || m.e.Last().Step != step {
		t.Errorf("%+v at step %d", res[0], m.e.Last().Step)
	}
	m.night(orders{"p1": "p5", "p3": "p6", "p4": "p2"}) // the retry counts
	if m.alive("p5") || m.prop("player:p3", "last_protected_id").String != "p6" {
		t.Error("the second night went wrong")
	}
	m.vote(nil)
	m.hush(nightTalk)
	if got := m.choices("p3", "doctor_protect"); slices.Contains(got, "p6") || slices.Contains(got, "p5") {
		t.Errorf("the doctor may choose from %v", got)
	}
	m.verify()
}

func TestKillInheritance(t *testing.T) {
	m := start(t, obj{"enable_framer": abi.Bool(true)})
	m.out("p1")
	m.hush(nightTalk)
	m.wantAwaited("p2", "p3", "p4")
	if m.choices("p2", "mafia_frame") != nil || !slices.Equal(m.choices("p2", "mafia_kill"), []string{"p3", "p4", "p5", "p6", "p7"}) {
		t.Errorf("the framer may frame %v and kill %v", m.choices("p2", "mafia_frame"), m.choices("p2", "mafia_kill"))
	}
	m.night(orders{"p2": "mafia_kill p5", "p3": "p3", "p4": "p6"})
	if m.alive("p5") {
		t.Error("nobody died")
	}

	m = start(t, nil) // two plain mafiosi: the second one waits, then inherits
	m.vote(nil)
	m.hush(nightTalk)
	m.wantAwaited("p1", "p3", "p4")
	m.night(orders{"p1": "p7", "p3": "p3", "p4": "p1"})
	m.out("p1")
	m.night(orders{"p2": "mafia_kill p6", "p3": "p4", "p4": "p2"})
	if m.alive("p6") {
		t.Error("nobody died")
	}
	m.out("p2")
	m.ended("town", "all_mafia_eliminated")
	m.verify()
}

func TestMafiaWins(t *testing.T) {
	m := start(t, nil)
	m.out("p5")
	m.night(orders{"p1": "p6", "p3": "p3", "p4": "p1"})
	m.vote(nil)
	m.night(orders{"p1": "p7", "p3": "p4", "p4": "p1"}) // two against two
	m.ended("mafia", "mafia_parity")
	m.verify()
}

// TestForcedDefaults plays with nobody there but the referee.
func TestForcedDefaults(t *testing.T) {
	m := start(t, obj{"enable_framer": abi.Bool(true), "max_rounds": abi.Int(3)})
	want := []orders{
		{"p1": "p3", "p2": "p3", "p3": "p3", "p4": "p1"},
		{"p1": "p3", "p2": "p3", "p3": "p1", "p4": "p2"}, // not the same patient, and somebody new to investigate
		{"p1": "p4", "p2": "p4", "p4": "p5"},
	}
	seen := map[string]bool{}
	for range 200 {
		if m.prop("game:config", "outcome").String != "" {
			break
		}
		seen[m.phase()] = true
		m.force()
	}
	given := []orders{{}, {}, {}}
	for _, ev := range m.chronicle("eye", "night_intent_kill", "night_intent_frame", "night_intent_protect", "night_intent_investigate") {
		given[(ev.Time-2)/2][ev.Payload["actor_id"].String] = ev.Payload["target_id"].String
	}
	if !reflect.DeepEqual(given, want) {
		t.Errorf("the defaults were %v, want %v", given, want)
	}
	if len(seen) != 5 {
		t.Errorf("only saw %v", seen)
	}
	rows, err := m.b.InputsAfter(0, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Kind == store.KindAction && r.Status != store.StatusCommitted {
			t.Errorf("%+v", r)
		}
	}
	m.ended("draw", "max_rounds")
	m.verify()
}
