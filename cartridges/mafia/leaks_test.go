package mafia_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

// ---- what the shape of a night tells ----

// place is where an event of a night stands, counted from the public event that
// began the night. That is all a player can measure.
type place struct{ step, time, id int64 }

// places finds the events of the latest night that an actor saw, up to the first
// public event after it.
func (m *match) places(actor string) map[string]place {
	m.t.Helper()
	evs := m.chronicle(actor)
	from := -1
	for i, ev := range evs {
		if ev.Type == "phase_changed" && ev.Payload["name"].String == nightTalk {
			from = i
		}
	}
	out := map[string]place{}
	for _, ev := range evs[from+1:] {
		name := ev.Type
		switch name {
		case "night_kill", "dawn_peaceful":
			name = "dawn"
		case "phase_changed":
			if name = "next phase"; ev.Payload["name"].String == nightActions {
				name = nightActions
			}
		case "message_posted", "passed": // of the den, for its own members
			continue
		}
		out[name] = place{int64(ev.Step - evs[from].Step), int64(ev.Time - evs[from].Time), number(m.t, ev.EventID) - number(m.t, evs[from].EventID)}
		if name == "next phase" {
			break
		}
	}
	return out
}

func TestEveryNightLooksTheSame(t *testing.T) {
	framer := obj{"enable_framer": abi.Bool(true)}
	refuse := func(m *match, actor string) {
		m.t.Helper()
		if res := m.try(m.request(actor, "post_message", obj{"channel_id": abi.Str(den), "body": abi.Str(strings.Repeat("x", 801))})); res[0].Status != store.StatusRejected {
			m.t.Errorf("%+v", res[0])
		}
	}
	nights := map[string]func(m *match){
		"chatty, frame, save, investigation": func(m *match) {
			m.vote(nil)
			for _, a := range []string{"p1", "p2", "p1", "p2"} {
				m.post(a, den, "p5?")
			}
			m.night(orders{"p1": "p5", "p2": "p6", "p3": "p5", "p4": "p6"})
		},
		"one silent mafioso, no doctor, no detective": func(m *match) {
			m.out("p2")
			m.night(orders{"p1": "p3", "p3": "p5", "p4": "p5"})
			m.vote(nil)
			m.night(orders{"p1": "p4", "p4": "p6"})
			m.vote(nil)
			m.pass("p1")
			m.night(orders{"p1": "p5"})
		},
		"two pass at once": func(m *match) {
			m.vote(nil)
			m.pass("p1")
			m.pass("p2")
			m.night(orders{"p1": "p7", "p2": "p6", "p3": "p3", "p4": "p1"})
		},
		"refused posts": func(m *match) {
			m.vote(nil)
			refuse(m, "p1")
			m.post("p1", den, "hm")
			refuse(m, "p2")
			refuse(m, "p2")
			m.night(orders{"p1": "p7", "p2": "p6", "p3": "p3", "p4": "p1"})
		},
		"nobody is there": func(m *match) {
			m.vote(nil)
			for m.phase() == nightTalk || m.phase() == nightActions {
				m.force()
			}
		},
		"the referee advances the den": func(m *match) {
			m.vote(nil)
			m.control("advance")
			m.post("p1", den, "p5?")
			m.control("advance")
			m.pass("p2")
			m.night(orders{"p1": "p5", "p2": "p6", "p3": "p3", "p4": "p6"})
		},
	}
	want := map[string]place{nightActions: {4, 0, 7}, "dawn": {5, 1, 23}, "doctor_save": {5, 1, 22}, "investigation_result": {5, 1, 24}, "next phase": {5, 1, 34}}
	for name, play := range nights {
		m := start(t, framer)
		play(m)
		seen := map[string]bool{}
		for i := range 7 {
			actor := fmt.Sprintf("p%d", i+1)
			for what, p := range m.places(actor) {
				if seen[what] = true; p != want[what] {
					t.Errorf("%s: %s sees %s at %+v, want %+v", name, actor, what, p, want[what])
				}
			}
		}
		if !seen["dawn"] || !seen["next phase"] || !seen[nightActions] {
			t.Errorf("%s: only saw %v", name, seen)
		}
		m.verify()
	}
}

// TestGameEndHasItsPlace: the closing event of a night does not move either.
func TestGameEndHasItsPlace(t *testing.T) {
	for _, talk := range []int{0, 2} {
		m := start(t, obj{"max_rounds": abi.Int(1)})
		m.vote(nil)
		for i := range talk {
			m.post([]string{"p1", "p2"}[i], den, "hello")
		}
		m.night(orders{"p1": "p5", "p3": "p6", "p4": "p1"})
		if got := m.places("fan")["game_end"]; got != (place{5, 1, 25}) {
			t.Errorf("after %d posts the game ends at %+v", talk, got)
		}
	}
}

// TestNightWatch looks at the world as somebody would who polls it all the time.
func TestNightWatch(t *testing.T) {
	watch := func(play func(m *match)) (seen []string) {
		m := start(t, nil)
		m.vote(nil)
		m.after = func() {
			for _, actor := range []string{"p3", "p5", "fan"} {
				v := m.view(actor)
				v.Status, v.Affordances = "", nil // the status is as known a limit as the clock on the wall
				if line := jsonOf(v); !slices.Contains(seen, line) {
					seen = append(seen, line)
				}
			}
		}
		play(m)
		return seen
	}
	chatty := watch(func(m *match) {
		for _, a := range []string{"p1", "p2", "p1", "p2"} {
			m.post(a, den, "p5?")
		}
	})
	silent := watch(func(m *match) { m.pass("p1"); m.pass("p2") })
	if !slices.Equal(chatty, silent) || len(chatty) != 12 {
		t.Errorf("a night of talk looks like\n%s\nand a silent one like\n%s", strings.Join(chatty, "\n"), strings.Join(silent, "\n"))
	}
	for _, line := range append(chatty, silent...) {
		if !strings.Contains(line, `"step_kind":"night_mafia_chat"`) {
			t.Error(line)
		}
	}
}

// TestTheDeadCannotSignal: the dead know the roles. Whatever they do in the
// lounge, the living see the next day begin at the same step and event id.
func TestTheDeadCannotSignal(t *testing.T) {
	var want string
	for name, texts := range map[string]orders{"silence": nil, "talk": {"p6": "p1!", "p7": "p2!"}, "refused": {"p6": strings.Repeat("x", 801), "p7": "p2!"}, "nobody is there": nil} {
		m := start(t, nil)
		m.out("p7")
		m.night(orders{"p1": "p6", "p3": "p3", "p4": "p1"})
		m.want(deadTalk)
		if name == "nobody is there" {
			m.force()
		} else {
			var reqs []abi.ActionRequest
			for _, a := range []string{"p6", "p7"} {
				r := m.request("", "pass", nil)
				if texts[a] != "" {
					r = m.lounge(texts[a])
				}
				r.ActorID = a
				reqs = append(reqs, r)
			}
			res := m.try(reqs...)
			if refused := res[0].Status == store.StatusRejected; refused != (name == "refused") {
				t.Errorf("%s: %+v", name, res)
			}
		}
		m.want(dayTalk)
		m.post("p1", town, "good morning")
		got := jsonOf(m.chronicle("p5"))
		if want == "" {
			want = got
		}
		if got != want {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, want)
		}
		m.verify()
	}
}

// TestBetrayalIsHidden: a mafioso voted out by a friend looks like anybody else.
func TestBetrayalIsHidden(t *testing.T) {
	shape := func(victim string, ballots orders) (out []string) {
		m := start(t, nil)
		m.vote(ballots)
		for _, ev := range m.chronicle("p6", "vote_cast", "day_elimination", "mafia_bus", "phase_changed") {
			out = append(out, fmt.Sprint(ev.EventID, " ", ev.Type, " ", ev.Salience, " ", len(ev.CausedBy)))
		}
		m.post("p1", den, "well") // the counter goes on alike
		bus := m.chronicle("eye", "mafia_bus")
		if want := map[bool]int{true: 1, false: 0}[victim == "p2"]; len(bus) != want {
			t.Fatalf("%d betrayals", len(bus))
		} else if want == 1 && (bus[0].Salience != 90 || !slices.Equal(bus[0].CausedBy, []string{m.last("eye", "day_elimination").EventID}) || jsonOf(bus[0].Payload["voter_ids"]) != `["p1"]`) {
			t.Errorf("%+v", bus[0])
		}
		if ev := m.last("fan", "day_elimination"); ev.Salience != 85 {
			t.Errorf("%+v", ev)
		}
		return append(out, m.last("eye", "message_posted").EventID)
	}
	a := shape("p2", orders{"p1": "p2", "p3": "p2", "p4": "p2", "p5": "p2"})
	b := shape("p6", orders{"p1": "p6", "p3": "p6", "p4": "p6", "p5": "p6"})
	if !slices.Equal(a, b) {
		t.Errorf("\n%v\n%v", a, b)
	}
}

// ---- what each role is shown ----

func keys(props obj) []string { return slices.Sorted(maps.Keys(props)) }

func TestLenses(t *testing.T) {
	public := []string{"actor_id", "alive", "display_name", "eliminated_reason", "eliminated_round", "revealed_role", "seat", "town_messages_sent", "votes_received_total"}
	and := func(more ...string) []string { return slices.Sorted(slices.Values(append(more, public...))) }
	card := and("role_secret", "faction")

	for _, reveal := range []bool{true, false} {
		m := start(t, obj{"enable_framer": abi.Bool(true), "detective_sanity": abi.Str("insane"), "dead_reveal_roles": abi.Bool(reveal)})
		m.post("p1", town, "good day")
		m.vote(nil)
		m.post("p1", den, "DEN-TALK")
		m.night(orders{"p1": "p6", "p2": "p5", "p3": "p7", "p4": "p5"})
		m.dead(orders{"p6": "LOUNGE-TALK"})

		// Actor to the players it sees more of than everybody does.
		dead := map[string][]string{"p6": card}
		if reveal {
			for i := range 7 {
				dead[fmt.Sprintf("p%d", i+1)] = card
			}
		}
		more := map[string]map[string][]string{
			"p1":  {"p1": card, "p2": card},
			"p2":  {"p1": card, "p2": card},
			"p3":  {"p3": and("role_secret", "faction", "last_protected_id")},
			"p4":  {"p4": and("role_secret", "faction", "investigation_log")},
			"p5":  {"p5": card},
			"p6":  dead,
			"fan": {},
		}
		rooms := map[string][]string{"p1": {den, town}, "p2": {den, town}, "p6": {lounge, town}}
		for actor, extra := range more {
			v := m.view(actor)
			var channels []string
			for _, e := range v.Entities {
				want := public
				switch e.Kind {
				case "player":
					if x := extra[e.Props["actor_id"].String]; x != nil {
						want = x
					}
				case "phase":
					if want = []string{"is_your_turn", "name", "round"}; actor == "fan" {
						want = want[1:]
					}
				case "channel":
					channels = append(channels, e.ID)
					continue
				default:
					t.Errorf("%s sees %s", actor, e.ID)
				}
				if got := keys(e.Props); !slices.Equal(got, want) {
					t.Errorf("%s sees of %s %v, want %v", actor, e.ID, got, want)
				}
			}
			slices.Sort(channels)
			want := rooms[actor]
			if want == nil {
				want = []string{town}
			}
			if !slices.Equal(channels, want) {
				t.Errorf("%s sees the channels %v, want %v", actor, channels, want)
			}
			if len(v.Relations)+len(v.Actors)+len(v.ScheduledEvents) != 0 {
				t.Errorf("%s sees %+v", actor, v)
			}

			all := jsonOf(v) + jsonOf(m.chronicle(actor))
			for _, secret := range []string{"SECRET", "insane", "poisoned", "night_intent", "investigation_audit", "framed", "sanity", "msg_"} {
				if strings.Contains(all, secret) {
					t.Errorf("%s can find %q in %s", actor, secret, all)
				}
			}
			for word, readers := range map[string][]string{"DEN-TALK": {"p1", "p2"}, "LOUNGE-TALK": {"p6"}, `"investigation_result"`: {"p4"}} {
				if strings.Contains(all, word) != slices.Contains(readers, actor) {
					t.Errorf("%s and %s: want it only for %v", actor, word, readers)
				}
			}
		}
		if got := find(m.view("p3"), "player:p3").Props["last_protected_id"].String; got != "p7" {
			t.Errorf("the doctor's last patient is %q", got)
		}
		for _, actor := range []string{"ref", "eye"} {
			v := m.view(actor)
			for _, id := range []string{"game:config", "game:day_votes", "game:night_intents", "phase:current", town, den, lounge} {
				if find(v, id) == nil {
					t.Errorf("%s does not see %s", actor, id)
				}
			}
			if p := find(v, "player:p4"); p.Props["sanity"].String != "insane" || len(find(v, "phase:current").Props) != 10 || len(v.Actors) != 10 {
				t.Errorf("%s sees too little", actor)
			}
			if all := jsonOf(v) + jsonOf(m.chronicle(actor)); !strings.Contains(all, "DEN-TALK") || !strings.Contains(all, "investigation_audit") || strings.Contains(all, "SECRET") {
				t.Errorf("%s: %s", actor, all)
			}
		}
	}
}

// TestDeadLens: with dead_reveal_roles off, the dead see no more than their own card.
func TestDeadLens(t *testing.T) {
	m := start(t, obj{"dead_reveal_roles": abi.Bool(false)})
	m.out("p2")
	m.night(orders{"p1": "p3", "p3": "p5", "p4": "p1"})
	for _, actor := range []string{"p2", "p3"} {
		for _, e := range m.view(actor).Entities {
			if e.Kind != "player" {
				continue
			}
			_, role := e.Props["role_secret"]
			_, patient := e.Props["last_protected_id"]
			if role != (e.ID == "player:"+actor) || patient {
				t.Errorf("%s sees %v", actor, keys(e.Props))
			}
		}
	}
}

// TestNoTurnInAQuietDen: a mafioso who has passed is not told to speak while the
// steps of the den run out.
func TestNoTurnInAQuietDen(t *testing.T) {
	m := start(t, nil)
	m.vote(nil)
	m.pass("p1")
	m.after = func() {
		if m.phase() == nightTalk && find(m.view("p2"), "phase:current").Props["is_your_turn"].Bool {
			t.Error("p2 is told to speak")
		}
	}
	m.pass("p2")
}

// remote lets actors read channels as the network does.
func (m *match) remote(actors ...string) *host.Host {
	m.t.Helper()
	var rs []host.Remote
	for _, a := range actors {
		rs = append(rs, host.Remote{ActorID: a, Token: "token-" + a})
	}
	h, err := host.New(m.e, host.Options{Remotes: rs})
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(h.Close)
	return h
}

type page struct {
	Messages []struct {
		Seq  int64
		Body string
	}
}

func read(t *testing.T, h *host.Host, actor, channel string) (p page, err error) {
	t.Helper()
	raw, err := h.Channel(t.Context(), actor, channel, 0, 200)
	if err == nil {
		err = json.Unmarshal(raw, &p)
	}
	return p, err
}

func TestDeadMafiaLeavesTheDen(t *testing.T) {
	m := start(t, nil)
	h := m.remote("p1", "p2")
	m.vote(nil)
	m.pass("p1")
	m.post("p2", den, "while I live")
	if p, err := read(t, h, "p2", den); err != nil || len(p.Messages) != 1 {
		t.Fatalf("%+v %v", p, err)
	}
	m.night(orders{"p1": "p7", "p3": "p7", "p4": "p1"})
	m.out("p2")
	m.post("p1", den, "ALONE NOW")
	if find(m.view("p2"), den) != nil {
		t.Error("the dead mafioso still sees the den")
	}
	if p, err := read(t, h, "p2", den); err == nil {
		t.Errorf("the dead mafioso reads %+v", p)
	}
	if strings.Contains(jsonOf(m.chronicle("p2")), "ALONE NOW") {
		t.Error("the dead mafioso hears of the message")
	}
	if p, err := read(t, h, "p1", den); err != nil || len(p.Messages) != 2 {
		t.Errorf("the living one reads %+v %v", p, err)
	}
}

// TestLoungeArchive: whoever dies late reads the lounge from its first message,
// also what has left the world since.
func TestLoungeArchive(t *testing.T) {
	m := start(t, nil)
	h := m.remote("p5", "p7")
	m.out("p2")
	m.night(orders{"p1": "p6", "p3": "p3", "p4": "p1"})
	said := 0
	patient := []string{"p7", "p4"}
	for round := range 5 {
		texts := orders{}
		for _, a := range m.awaited() {
			said++
			texts[a] = fmt.Sprintf("message %d", said)
		}
		m.dead(texts)
		if _, err := read(t, h, "p5", lounge); err == nil {
			t.Fatal("the living read the lounge")
		}
		m.vote(nil)
		target := patient[round%2]
		if round == 4 {
			target = "p3"
			m.night(orders{"p1": "p5", "p3": target, "p4": "p1"})
		} else {
			m.night(orders{"p1": target, "p3": target, "p4": "p1"})
		}
	}
	if got := m.prop(lounge, "archived_before_seq").Int64; got == 0 {
		t.Fatal("nothing was compacted")
	}
	p, err := read(t, h, "p5", lounge)
	if err != nil || len(p.Messages) != said {
		t.Fatalf("%d of %d messages, %v", len(p.Messages), said, err)
	}
	for i, msg := range p.Messages {
		if msg.Seq != int64(i+1) || msg.Body != fmt.Sprintf("message %d", i+1) {
			t.Errorf("message %d is %+v", i+1, msg)
		}
	}
	m.verify()
}

// TestWakes: whoever is not concerned by a step hears nothing of it.
func TestWakes(t *testing.T) {
	m := start(t, nil)
	wakes := map[string]<-chan engine.Wake{}
	for i := range 7 {
		id := fmt.Sprintf("p%d", i+1)
		ch, cancel := m.e.Subscribe(id, false)
		defer cancel()
		wakes[id] = ch
	}
	woken := func() (out []string) {
		for id, ch := range wakes {
			select {
			case <-ch:
				out = append(out, id)
			default:
			}
		}
		slices.Sort(out)
		return out
	}
	m.vote(orders{"p1": "p7", "p2": "p7", "p3": "p7", "p4": "p7", "p5": "p7"})
	woken()
	for _, a := range []string{"p1", "p2", "p1"} {
		m.post(a, den, "psst")
		if got := woken(); !slices.Equal(got, []string{"p1", "p2"}) {
			t.Errorf("a word in the den wakes %v", got)
		}
	}
	m.post("p2", den, "yes")
	if got := woken(); !slices.Equal(got, []string{"p1", "p2", "p3", "p4"}) {
		t.Errorf("the night wakes %v", got)
	}
	m.night(orders{"p1": "p6", "p3": "p3", "p4": "p1"})
	m.want(deadTalk)
	woken()
	last := m.lounge("oh")
	last.ActorID = "p6"
	if _, err := m.e.Submit(last); err != nil {
		t.Fatal(err)
	}
	m.idle()
	m.want(deadTalk)
	if got := woken(); len(got) != 0 {
		t.Errorf("one of the dead wakes %v", got)
	}
	m.pass("p7") // the living are only woken when it is their turn again
	if got := woken(); !slices.Equal(got, []string{"p1", "p6", "p7"}) {
		t.Errorf("the morning wakes %v", got)
	}
}

// TestRefusals: what a player may not do says nothing about the others.
func TestRefusals(t *testing.T) {
	m := start(t, nil)
	code := func(actor, verb string) string {
		t.Helper()
		return m.try(m.target(actor, verb, "p6"))[0].Code
	}
	if got := code("p5", "mafia_kill"); got != "not_awaited" && got != "verb_not_allowed" {
		t.Error(got)
	}
	m.vote(nil)
	m.hush(nightTalk)
	for _, verb := range slices.Sorted(maps.Values(nightVerbs)) {
		for _, actor := range []string{"p5", "p2"} { // the second mafioso does nothing tonight
			if got := code(actor, verb); got != "not_awaited" {
				t.Errorf("%s by %s: %s", verb, actor, got)
			}
		}
	}
	if got := code("p4", "mafia_kill"); got != "cannot_use" {
		t.Error(got)
	}
	verbs := func(role string) string {
		vs, err := m.e.Verbs(role)
		if err != nil {
			t.Fatal(err)
		}
		return jsonOf(vs)
	}
	if verbs("fan") != "[]" || verbs("dm") != "[]" || strings.Count(verbs("player"), `"staleness_policy"`) != 7 {
		t.Error(verbs("player"))
	}
}
