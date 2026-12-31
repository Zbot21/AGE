package starlark

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// room is a run of the parley fixture.
type room struct {
	t *testing.T
	e *engine.Engine
	b *store.Mem
	n int
}

var folk = []abi.ActorRecord{
	{ActorID: "ann", Role: "player", EntityID: "char_ann"}, {ActorID: "bob", Role: "player", EntityID: "char_bob"},
	{ActorID: "cat", Role: "player", EntityID: "char_cat"}, {ActorID: "dan", Role: "player", EntityID: "char_dan"},
	{ActorID: "ref", Role: "dm"},
}

func open(t *testing.T, config obj) *room {
	t.Helper()
	c, err := LoadDir("testdata/parley", config)
	if err != nil {
		t.Fatal(err)
	}
	b := store.NewMem(store.Meta{WorldSeed: 1})
	e, err := engine.New(b, c, folk, engine.Options{CheckpointEvery: 4})
	if err != nil {
		t.Fatal(err)
	}
	return &room{t: t, e: e, b: b}
}

func (r *room) request(actor, verb string, args obj) abi.ActionRequest {
	r.n++
	role := ""
	for _, a := range r.e.Actors() {
		if a.ActorID == actor && a.Active {
			role = a.Role
		}
	}
	return abi.ActionRequest{ActorID: actor, Role: role, RequestID: fmt.Sprint("q", r.n), BasisStep: r.e.Last().Step, Verb: verb, Args: args}
}

// do submits an action, runs what became ready, and wants the given status.
func (r *room) do(status, actor, verb string, args obj) engine.Result {
	r.t.Helper()
	res, err := r.e.SubmitAndRun(r.request(actor, verb, args))
	if err != nil {
		r.t.Fatal(err)
	}
	if res[0].Status != status {
		r.t.Fatalf("%s of %s: %+v, want %s", verb, actor, res[0], status)
	}
	return res[0]
}

func say(channel, body string) obj {
	return obj{"channel_id": abi.Str(channel), "body": abi.Str(body)}
}

func (r *room) say(actor, channel, body string) {
	r.t.Helper()
	r.do("committed", actor, "post_message", say(channel, body))
}

// refused wants a post to fail and returns why.
func (r *room) refused(actor, channel, body string) string {
	r.t.Helper()
	return r.do("rejected", actor, "post_message", say(channel, body)).Message
}

func (r *room) begin(mode, actors, channels string) {
	r.t.Helper()
	r.do("committed", "ref", "begin", obj{"name": abi.Str("p" + fmt.Sprint(r.n)), "mode": abi.Str(mode), "actors": abi.Str(actors), "channels": abi.Str(channels)})
}

func (r *room) enroll(who, channel string, hidden bool) {
	r.t.Helper()
	r.do("committed", "ref", "enroll", obj{"who": abi.Str(who), "channel": abi.Str(channel), "hidden": abi.Bool(hidden)})
}

func (r *room) control(kind string) engine.StepReport {
	r.t.Helper()
	if _, err := r.e.Control(abi.ControlInput{Kind: kind, ActorID: "ref"}); err != nil {
		r.t.Fatal(err)
	}
	rep, err := r.e.Step()
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

func (r *room) channel(actor, id string) obj {
	r.t.Helper()
	v, err := r.e.View(actor)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, e := range v.Entities {
		if e.ID == id {
			return e.Props
		}
	}
	return nil
}

func (r *room) chronicle(actor string) []store.ActorEvent {
	r.t.Helper()
	evs, err := r.e.Chronicle(actor, 0, 10000)
	if err != nil {
		r.t.Fatal(err)
	}
	for i, ev := range evs {
		if ev.Seq != uint64(i+1) {
			r.t.Fatalf("%s: event %d has seq %d", actor, i, ev.Seq)
		}
	}
	return evs
}

// line is a message as a player reads it.
func line(seq int64, sender, body string) string { return fmt.Sprintf("%d %s: %s", seq, sender, body) }

// hot returns the messages of a channel in an actor's view.
func (r *room) hot(actor, channel string) []string {
	r.t.Helper()
	out := []string{}
	for _, m := range r.channel(actor, channel)["messages"].List {
		p := m.Map
		sender := p["sender"].String
		if actor == "ref" {
			sender = p["claimed_sender_id"].String
		}
		out = append(out, line(p["seq"].Int64, sender, p["body"].String))
	}
	return out
}

// archive returns the messages of a channel in an actor's chronicle that have
// arrived, by seq.
func (r *room) archive(actor, channel string) []string {
	r.t.Helper()
	bySeq := map[int64]string{}
	for _, ev := range r.chronicle(actor) {
		p := ev.Payload
		_, transit := p["deliver_at_time"]
		if (ev.Type == "message_posted" && !transit || ev.Type == "message_delivered") && p["channel_id"].String == channel {
			seq := p["seq"].Int64
			if bySeq[seq] != "" {
				r.t.Errorf("%s was told message %d of %s twice", actor, seq, channel)
			}
			bySeq[seq] = line(seq, p["claimed_sender_id"].String, p["body"].String)
		}
	}
	out := []string{}
	for _, seq := range slices.Sorted(maps.Keys(bySeq)) {
		out = append(out, bySeq[seq])
	}
	return out
}

func (r *room) stored(kind string) (out []*abi.Entity) {
	r.t.Helper()
	if err := r.e.Flush(); err != nil {
		r.t.Fatal(err)
	}
	st, err := store.Reconstruct(r.b, r.e.Last().Step)
	if err != nil {
		r.t.Fatal(err)
	}
	return store.NewOverlay(st.Graph).EntitiesByKind(kind)
}

func (r *room) verify() {
	r.t.Helper()
	if err := r.e.Flush(); err != nil {
		r.t.Fatal(err)
	}
	if _, err := engine.Verify(r.b, Load, engine.VerifyOptions{StarlarkVersion: Version}); err != nil {
		r.t.Error(err)
	}
}

func wantLines(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

func awaits(t *testing.T, r *room, want ...string) {
	t.Helper()
	absent, err := r.e.Absent()
	if err != nil {
		t.Fatal(err)
	}
	if want = append(want, "ref"); !slices.Equal(absent, want) {
		t.Errorf("the gate waits for %v, want %v", absent, want)
	}
}

func TestTalkingStick(t *testing.T) {
	r := open(t, obj{"mode": abi.Str("talking_stick")})
	awaits(t, r, "ann")
	if res := r.do("rejected", "bob", "post_message", say("square", "me first")); res.Code != "not_awaited" {
		t.Errorf("bob spoke out of turn: %+v", res)
	}
	r.say("ann", "square", "one") // she keeps the floor until she passes
	r.say("ann", "square", "two")
	if row := r.e.Last(); row.Step != 2 || row.Time != 0 {
		t.Errorf("talk took time: %+v", row)
	}
	r.do("committed", "ann", "pass", obj{"note": abi.Str("yields the floor")})
	awaits(t, r, "bob")
	for _, who := range []string{"bob", "cat", "dan"} {
		r.do("committed", who, "pass", nil)
	}
	awaits(t, r, "ann") // round again
	if rep := r.control("advance"); !rep.Committed || r.e.Last().Time != 1 {
		t.Errorf("advance: %+v, %+v", rep, r.e.Last())
	}
	r.verify()
}

func TestOpenFloor(t *testing.T) {
	r := open(t, nil)
	awaits(t, r, "ann", "bob", "cat", "dan")

	// Two people draft at the same step. The second message is still good after
	// the first has been committed, though its author has not seen it.
	first, second := r.request("cat", "post_message", say("square", "hello")), r.request("ann", "post_message", say("square", "anyone here?"))
	if _, err := r.e.Submit(first, second); err != nil {
		t.Fatal(err)
	}
	for step := uint64(1); step <= 2; step++ {
		rep, err := r.e.Step()
		if err != nil || !rep.Committed || r.e.Last().Step != step || r.e.Last().Time != 0 {
			t.Fatalf("step %d: %+v, %+v, %v", step, rep, r.e.Last(), err)
		}
	}
	late := r.request("bob", "post_message", say("square", "sorry, was typing"))
	late.BasisStep = 0
	if res, err := r.e.SubmitAndRun(late); err != nil || res[0].Status != "committed" {
		t.Errorf("a draft from step 0: %+v, %v", res, err)
	}
	wantLines(t, "square", r.hot("dan", "square"), "1 cat: hello", "2 ann: anyone here?", "3 bob: sorry, was typing")
	r.do("committed", "bob", "pass", nil)
	awaits(t, r, "ann", "cat", "dan")
	r.verify()
}

func TestSubsetSimultaneous(t *testing.T) {
	r := open(t, nil)
	r.begin("subset_simultaneous", "ann,bob", "den")
	awaits(t, r, "ann", "bob")
	if res := r.do("rejected", "cat", "post_message", say("square", "psst")); res.Code != "not_awaited" {
		t.Errorf("cat acted: %+v", res)
	}
	if why := r.do("rejected", "ann", "post_message", say("square", "psst")); why.Code != "bad_args" { // only the den is open
		t.Errorf("ann posted elsewhere: %+v", why)
	}
	r.do("pending", "ann", "post_message", say("den", "you?"))
	awaits(t, r, "bob")
	if len(r.hot("bob", "den")) != 0 {
		t.Error("bob sees a message that is still pending")
	}
	r.do("committed", "bob", "post_message", say("den", "me."))
	if row := r.e.Last(); row.Time != 1 || row.Step != 2 {
		t.Errorf("the phase ran as %+v", row)
	}
	if got := r.hot("ann", "den"); len(got) != 2 {
		t.Errorf("den: %q", got)
	}

	// A force or a deadline runs it with whoever is there.
	r.do("pending", "ann", "post_message", say("den", "still there?"))
	if rep := r.control("force_advance_step"); !rep.Committed || r.e.Last().Time != 2 || len(r.hot("bob", "den")) != 3 {
		t.Errorf("forced: %+v, %+v", rep, r.e.Last())
	}
	r.do("committed", "ref", "begin", obj{"name": abi.Str("dusk"), "mode": abi.Str("all_simultaneous"), "actors": abi.Str("ann,bob"), "deadline": abi.Int(2)})
	if rep, err := r.e.Step(); err != nil || !rep.Committed || r.e.Last().Time != 3 {
		t.Errorf("past the deadline: %+v, %v", rep, err)
	}
	r.verify()
}

// A post left over from an earlier phase comes to nothing in the next one.
func TestStalePosts(t *testing.T) {
	r := open(t, nil)
	queue := func(who, body string) abi.ActionRequest {
		t.Helper()
		q := r.request(who, "post_message", say("square", body))
		if _, err := r.e.Submit(q); err != nil {
			t.Fatal(err)
		}
		return q
	}
	status := func(q abi.ActionRequest, want string) {
		t.Helper()
		res, err := r.e.Submit(q) // a retry returns the first result
		if err != nil || res[0].Status != want {
			t.Errorf("post of %s: %+v, %v, want %s", q.ActorID, res, err, want)
		}
	}
	step := func() {
		t.Helper()
		if _, err := r.e.Step(); err != nil {
			t.Fatal(err)
		}
	}
	a, b := queue("ann", "one"), queue("bob", "two")
	step()
	status(a, "committed")
	status(b, "pending")
	r.do("committed", "ref", "begin", obj{"name": abi.Str("vote"), "mode": abi.Str("all_simultaneous"), "actors": abi.Str("ann,bob"), "verbs": abi.Str("pass")})
	step()
	status(b, "fizzled") // bob is still active, but may not post any more
	if row := r.e.Last(); row.StepKind != "stale" || row.Time != 0 {
		t.Errorf("the leftover ran in %+v", row)
	}
	awaits(t, r, "ann", "bob")

	r.begin("open_floor", "ann,bob,cat", "")
	a, b = queue("ann", "three"), queue("cat", "four")
	step()
	r.begin("talking_stick", "ann,bob", "")
	step()
	status(a, "committed")
	status(b, "fizzled") // cat is no longer in it
	wantLines(t, "square", r.hot("dan", "square"), "1 ann: one", "2 ann: three")

	// A control is not used up by clearing leftovers.
	r.begin("open_floor", "ann,bob", "")
	queue("ann", "five")
	b = queue("bob", "six")
	step()
	r.begin("talking_stick", "ann", "")
	if _, err := r.e.Control(abi.ControlInput{Kind: "advance", ActorID: "ref"}); err != nil {
		t.Fatal(err)
	}
	step()
	if r.e.Last().Time != 1 {
		t.Errorf("the clock was not advanced: %+v", r.e.Last())
	}
	status(b, "pending")
	step()
	status(b, "fizzled")
	r.verify()
}

func TestCapsAndLocks(t *testing.T) {
	r := open(t, obj{"limits": abi.Map(obj{
		"square": abi.Map(obj{"max_msgs_per_actor_per_phase": abi.Int(2), "max_msgs_per_phase": abi.Int(3), "max_body_bytes": abi.Int(4)}),
	})})
	wantWhy := func(got, want string) {
		t.Helper()
		if !strings.Contains(got, want) {
			t.Errorf("refused with %q, want %q", got, want)
		}
	}
	wantWhy(r.refused("ann", "square", "hello"), "5 bytes, the channel allows 4")
	wantWhy(r.refused("ann", "square", "ééé"), "6 bytes") // bytes, not characters
	wantWhy(r.refused("ann", "square", ""), "empty")
	r.say("ann", "square", "éé")
	r.say("ann", "square", "2")
	wantWhy(r.refused("ann", "square", "3"), "all 2 messages")
	r.say("bob", "square", "3")
	wantWhy(r.refused("cat", "square", "4"), "reached its 3 messages")
	r.say("ann", "den", "no limits in here")
	r.begin("open_floor", "ann,bob,cat,dan", "")
	r.say("ann", "square", "5") // counts start afresh

	// A channel that locks between the look and the post refuses in the verb.
	draft := r.request("bob", "post_message", say("square", "6"))
	r.do("committed", "ref", "lock", obj{"channel": abi.Str("square"), "locked": abi.Bool(true)})
	if res, err := r.e.SubmitAndRun(draft); err != nil || res[0].Status != "rejected" {
		t.Errorf("posting in a locked channel: %+v, %v", res, err)
	}
	if ch := r.channel("bob", "square"); !ch["locked"].Bool || ch["can_post"].Bool || len(ch["messages"].List) != 4 {
		t.Errorf("a locked channel shows as %+v", ch)
	}
	r.do("committed", "ref", "lock", obj{"channel": abi.Str("square"), "locked": abi.Bool(false)})
	r.say("bob", "square", "6")

	// A channel one cannot write to is no choice, and neither is one that does not exist.
	a, b := r.do("rejected", "dan", "post_message", say("den", "x")), r.do("rejected", "dan", "post_message", say("nowhere", "x"))
	if a.Code != "bad_args" || a.Message != b.Message {
		t.Errorf("hidden channel %+v, missing channel %+v", a, b)
	}
	r.verify()
}

// The verb itself enforces every rule: no resolver stands before it here.
func TestPostRulesInVerb(t *testing.T) {
	r := open(t, nil)
	c, err := LoadDir("testdata/parley", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.e.Flush(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Reconstruct(r.b, 0)
	if err != nil {
		t.Fatal(err)
	}
	for channel, want := range map[string]string{"den": "cannot post", "nowhere": "cannot post", "char_ann": "cannot post"} {
		out, err := c.Runtime.CallVerb("post_message", abi.ExecInput{ActorID: "dan", Role: "player", Args: say(channel, "x"), World: withIDs{testWorld{store.NewOverlay(st.Graph)}}})
		if err != nil || !strings.Contains(out.Error, want) {
			t.Errorf("posting to %s: %+v, %v", channel, out, err)
		}
	}
}

type withIDs struct{ testWorld }

func (withIDs) AllocID(prefix string) string { return prefix + "_1" }
func (withIDs) NextEventID() string          { return "ev" }

func TestForgedSender(t *testing.T) {
	r := open(t, nil)
	forged := func(who string) obj {
		args := say("square", "I did it")
		args["claimed_sender_id"] = abi.Str(who)
		return args
	}
	if res := r.do("rejected", "bob", "post_message", forged("cat")); !strings.Contains(res.Message, "another name") {
		t.Errorf("bob forged: %+v", res)
	}
	r.do("committed", "bob", "post_message", forged("bob"))
	r.do("committed", "ann", "post_message", forged("cat"))

	for _, who := range []string{"ann", "bob", "cat", "dan"} {
		wantLines(t, who, r.hot(who, "square"), "1 bob: I did it", "2 cat: I did it")
		b, err := json.Marshal([]any{r.channel(who, "square"), r.chronicle(who)})
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"true_sender_id", "forged", "readers"} {
			if strings.Contains(string(b), secret) {
				t.Errorf("%s was shown %q", who, secret)
			}
		}
	}
	m := r.channel("ref", "square")["messages"].List
	if m[0].Map["forged"].Bool || !m[1].Map["forged"].Bool || m[1].Map["true_sender_id"].String != "ann" || m[1].Map["claimed_sender_id"].String != "cat" {
		t.Errorf("the DM sees %+v", m)
	}
	evs := r.chronicle("ref")
	if last := evs[len(evs)-1]; last.Type != "message_forged" || last.Payload["true_sender_id"].String != "ann" || len(last.CausedBy) != 1 {
		t.Errorf("the DM's chronicle ends with %+v", last)
	}
	r.verify()
}

func TestHiddenMember(t *testing.T) {
	r := open(t, nil)
	r.say("ann", "den", "before the wire")
	r.enroll("dan", "den", true)
	r.say("bob", "den", "after the wire")

	names := func(v abi.Value) (out []string) {
		for _, n := range v.List {
			out = append(out, n.String)
		}
		return out
	}
	for _, who := range []string{"ann", "bob", "dan"} {
		wantLines(t, "members as "+who+" sees them", names(r.channel(who, "den")["members"]), "ann", "bob")
	}
	b, err := json.Marshal([]any{r.channel("ann", "den"), r.chronicle("ann")})
	if err != nil || strings.Contains(string(b), "dan") || strings.Contains(string(b), "hidden") {
		t.Errorf("ann could find the wiretap: %s, %v", b, err)
	}
	dm := r.channel("ref", "den")
	wantLines(t, "members as the DM sees them", names(dm["members"]), "ann", "bob", "dan")
	wantLines(t, "hidden members", names(dm["hidden_members"]), "dan")

	wantLines(t, "wiretap", r.hot("dan", "den"), "2 bob: after the wire")
	if ch := r.channel("dan", "den"); ch["can_post"].Bool {
		t.Error("the wiretap may post")
	}
	if r.channel("cat", "den") != nil {
		t.Error("cat sees the den")
	}
	r.verify()
}

// A pass is heard in the rooms its actor is known to be in, and nowhere else.
func TestPassIsHeardWhereOneIs(t *testing.T) {
	r := open(t, nil)
	r.enroll("dan", "den", true)
	r.begin("open_floor", "ann,bob,cat,dan", "square,den")
	r.do("committed", "ref", "kill", obj{"who": abi.Str("bob")})
	heard := func(who string) (out []string) {
		for _, ev := range r.chronicle(who) {
			if ev.Type == "passed" {
				out = append(out, ev.Payload["actor_id"].String)
			}
		}
		return out
	}

	r.begin("open_floor", "ann,cat,dan", "den")
	r.do("committed", "cat", "pass", obj{"note": abi.Str("nobody in the den should read this")})
	wantLines(t, "ann in the den", heard("ann"))
	wantLines(t, "cat, who passed", heard("cat"), "cat")
	wantLines(t, "the DM", heard("ref"), "cat")
	r.do("committed", "dan", "pass", nil) // the wiretap does not give itself away
	wantLines(t, "ann in the den", heard("ann"))
	r.do("committed", "ann", "pass", nil)
	wantLines(t, "bob in the den", heard("bob"), "ann")
	wantLines(t, "dan on the wire", heard("dan"), "dan", "ann")
	wantLines(t, "cat outside", heard("cat"), "cat")

	// A channel that is gone stops nobody.
	r.begin("open_floor", "ann,cat", "square,lounge")
	r.do("committed", "ref", "close", obj{"channel": abi.Str("lounge")})
	r.do("committed", "ann", "pass", nil)
	wantLines(t, "cat in the square", heard("cat"), "cat", "ann")
	r.verify()
}

// Posting by role changes neither what one reads nor who is listed.
func TestRoleReaders(t *testing.T) {
	r := open(t, obj{"hot_window": abi.Int(4), "limits": abi.Map(obj{"lounge": abi.Map(obj{"history_policy": abi.Str("join_forward")})})})
	roster := func(viewer string) (out []string) {
		for _, n := range r.channel(viewer, "lounge")["members"].List {
			out = append(out, n.String)
		}
		return out
	}
	r.do("committed", "ref", "kill", obj{"who": abi.Str("ann")})
	r.do("committed", "ref", "kill", obj{"who": abi.Str("bob")})
	wantLines(t, "members before anybody spoke", roster("ann"), "ann", "bob")
	for i := range 3 {
		r.say("ann", "lounge", fmt.Sprint(i))
	}
	before := r.hot("bob", "lounge")
	r.say("bob", "lounge", "hi")
	wantLines(t, "bob after posting", r.hot("bob", "lounge"), append(before, "4 bob: hi")...)

	for i := range 3 {
		r.say("ann", "lounge", fmt.Sprint(i))
	}
	r.do("committed", "ref", "kill", obj{"who": abi.Str("cat")})
	wantLines(t, "members", roster("ann"), "ann", "bob", "cat")
	wantLines(t, "a new ghost", r.hot("cat", "lounge"))
	r.say("cat", "lounge", "me too")
	ch := r.channel("cat", "lounge")
	if ch["archived_before_seq"].Int64 != 0 || ch["unread_count"].Int64 != 0 { // what is archived was never cat's
		t.Errorf("cat can tell what was there before: %+v", ch)
	}
	wantLines(t, "a new ghost who posted", r.hot("cat", "lounge"), "8 cat: me too")
	wantLines(t, "in the chronicle", r.archive("cat", "lounge"), "8 cat: me too")
	r.verify()
}

// Reading by role leaves no trace of what was missed while the role was gone, or
// of when it came, at any window.
func TestRoleReadersAreNotCounted(t *testing.T) {
	recast := func(r *room, who, role string) {
		r.do("committed", "ref", "kill", obj{"who": abi.Str(who), "role": abi.Str(role)})
	}
	for _, window := range []int64{1, 1000} {
		cfg := obj{"hot_window": abi.Int(window), "limits": abi.Map(obj{"lounge": abi.Map(obj{"history_policy": abi.Str("join_forward")})})}
		quiet := func(r *room, when string) {
			t.Helper()
			if ch := r.channel("bob", "lounge"); ch["unread_count"].Int64 != 0 || ch["archived_before_seq"].Int64 != 0 {
				t.Errorf("window %d, %s: %+v", window, when, ch)
			}
		}
		r := open(t, cfg)
		recast(r, "ann", "ghost")
		recast(r, "bob", "ghost")
		r.say("bob", "lounge", "1")
		recast(r, "bob", "player")
		for range 3 {
			r.say("ann", "lounge", "behind bob's back")
		}
		recast(r, "bob", "ghost")
		quiet(r, "after regaining the role")
		if b, _ := json.Marshal([]any{r.channel("bob", "lounge"), r.chronicle("bob")}); strings.Contains(string(b), "behind") {
			t.Errorf("bob reads what he missed: %s", b)
		}
		r.verify()

		r = open(t, cfg)
		recast(r, "ann", "ghost")
		r.say("ann", "lounge", "1")
		letter := say("lounge", "2")
		letter["deliver_delay_time"] = abi.Int(1)
		r.do("committed", "ann", "post_message", letter)
		recast(r, "bob", "ghost")
		r.say("ann", "lounge", "3")
		r.say("bob", "lounge", "4")
		r.say("ann", "lounge", "5")
		r.control("advance")
		quiet(r, "after a late letter")
		r.verify()
	}
}

// A referee of the cartridge's own making posts out of turn.
func TestRefereeRole(t *testing.T) {
	c, err := LoadDir("testdata/parley", obj{"mode": abi.Str("talking_stick")})
	if err != nil {
		t.Fatal(err)
	}
	b := store.NewMem(store.Meta{WorldSeed: 1})
	e, err := engine.New(b, c, append(slices.Clone(folk), abi.ActorRecord{ActorID: "host", Role: "host", EntityID: "char_host"}), engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r := &room{t: t, e: e, b: b}
	r.say("host", "square", "welcome")
	r.say("ann", "square", "thanks")
	wantLines(t, "square", r.hot("bob", "square"), "1 host: welcome", "2 ann: thanks")
	r.verify()
}

func TestDelayedDelivery(t *testing.T) {
	r := open(t, nil)
	r.enroll("cat", "den", false)
	letter := say("den", "by courier")
	letter["deliver_delay_time"] = abi.Int(2)
	r.do("committed", "ann", "post_message", letter)
	r.say("bob", "den", "overtakes it")
	r.enroll("dan", "den", false) // joined after posting, before arrival: seq 1 is not his

	wantLines(t, "before arrival", r.hot("bob", "den"), "2 bob: overtakes it")
	if b, _ := json.Marshal([]any{r.channel("bob", "den"), r.chronicle("bob")}); strings.Contains(string(b), "courier") {
		t.Errorf("bob knows of the letter: %s", b)
	}
	if m := r.stored("message"); len(m) != 2 || !slices.Equal(m[0].Tags, []string{"msg:in_transit"}) || m[0].Props["delivered"].Bool || m[0].Props["deliver_at_time"].Int64 != 2 {
		t.Errorf("in transit: %+v", m[0])
	}
	if m := r.channel("ref", "den")["messages"].List; len(m) != 2 || m[0].Map["delivered"].Bool {
		t.Errorf("the DM sees %+v", m)
	}
	r.control("advance")
	if len(r.hot("bob", "den")) != 1 {
		t.Error("the letter came early")
	}
	r.control("advance")
	wantLines(t, "after arrival", r.hot("bob", "den"), "1 ann: by courier", "2 bob: overtakes it")
	wantLines(t, "dan", r.hot("dan", "den"))
	if m := r.stored("message"); !slices.Equal(m[0].Tags, []string{"msg:active"}) || !m[0].Props["delivered"].Bool {
		t.Errorf("delivered: %+v", m[0])
	}

	// Nobody but its readers can notice the arrival, and for them it is news.
	unread := func(who string) int64 { return r.channel(who, "den")["unread_count"].Int64 }
	quiet := open(t, nil)
	quiet.do("committed", "ann", "post_message", letter)
	quiet.enroll("dan", "den", true)
	quiet.enroll("cat", "den", false)
	quiet.say("bob", "den", "x")
	quiet.say("cat", "den", "y")
	view := func(who string) string {
		b, _ := json.Marshal(quiet.channel(who, "den"))
		return string(b)
	}
	dan, cat, heard := view("dan"), view("cat"), len(quiet.chronicle("cat"))
	quiet.control("advance")
	quiet.control("advance")
	if view("dan") != dan || view("cat") != cat || len(quiet.chronicle("cat")) != heard {
		t.Errorf("the arrival shows to those it is hidden from:\n%s\n%s\n%s\n%s", dan, view("dan"), cat, view("cat"))
	}
	if unread("bob") == 0 || unread("dan") != 0 {
		t.Errorf("unread: bob %d, dan %d", unread("bob"), unread("dan"))
	}

	// The cause is whole for those who saw the posting, and scrubbed for the rest.
	causes := func(who string) (posted string, by []string) {
		for _, ev := range r.chronicle(who) {
			if ev.Type == "message_posted" && ev.Payload["seq"].Int64 == 1 {
				posted = ev.EventID
			}
			if ev.Type == "message_delivered" {
				by = append(by, ev.CausedBy...)
			}
		}
		return posted, by
	}
	for _, who := range []string{"ann", "ref"} {
		if posted, by := causes(who); posted == "" || !slices.Equal(by, []string{posted}) {
			t.Errorf("%s sees event %q delivered by %q", who, posted, by)
		}
	}
	if posted, by := causes("bob"); posted != "" || len(by) != 0 {
		t.Errorf("bob sees event %q delivered by %q", posted, by)
	}
	r.verify()
}

// converse is a long talk with everything in it: joins, a wiretap, deaths,
// forgeries and letters.
func converse(r *room) {
	talk := func(round, n int) {
		for i := range n {
			r.say([]string{"ann", "bob"}[i%2], "den", fmt.Sprintf("den %d.%d", round, i))
			r.say([]string{"ann", "bob", "cat"}[i%3], "square", fmt.Sprintf("square %d.%d", round, i))
		}
	}
	talk(1, 4)
	letter := say("den", "slow letter")
	letter["deliver_delay_time"] = abi.Int(3)
	r.do("committed", "bob", "post_message", letter)
	r.enroll("dan", "den", true) // the wiretap
	talk(2, 5)
	r.do("committed", "ref", "kill", obj{"who": abi.Str("cat")})
	r.begin("open_floor", "ann,bob,cat,dan", "")
	for i := range 6 {
		r.say("cat", "lounge", fmt.Sprintf("boo %d", i))
	}
	r.control("advance")
	r.enroll("cat", "den", false) // a late joiner
	fake := say("den", "sincerely, bob")
	fake["claimed_sender_id"] = abi.Str("bob")
	r.do("committed", "ann", "post_message", fake)
	talk(3, 5-2)
	r.control("advance")
	r.control("advance")                                         // the letter arrives
	r.do("committed", "ref", "kill", obj{"who": abi.Str("dan")}) // hears of the lounge only now
	r.say("dan", "lounge", "what did I miss?")
	talk(4, 3)
}

// What anybody can read never depends on how much of it is still in the world:
// at any window the view shows a tail of the chronicle's transcript, and that
// transcript is the same for every window.
func TestHotWindowIsUnobservable(t *testing.T) {
	type reading struct {
		hot, archive map[string][]string
		unread       map[string]int64
	}
	read := func(window int64) (*room, reading) {
		r := open(t, obj{"hot_window": abi.Int(window), "window": abi.Map(obj{"k": abi.Int(1000), "max_bytes": abi.Int(1 << 20)})})
		converse(r)
		out := reading{map[string][]string{}, map[string][]string{}, map[string]int64{}}
		for _, who := range []string{"ann", "bob", "cat", "dan", "ref"} {
			for _, ch := range []string{"square", "den", "lounge"} {
				out.hot[who+" "+ch], out.archive[who+" "+ch] = r.hot(who, ch), r.archive(who, ch)
				out.unread[who+" "+ch] = r.channel(who, ch)["unread_count"].Int64
			}
		}
		r.verify()
		return r, out
	}
	big, all := read(1000)
	small, few := read(3)

	for key, whole := range all.archive {
		if !slices.Equal(few.archive[key], whole) {
			t.Errorf("%s: the transcript depends on the hot window:\n%q\n%q", key, few.archive[key], whole)
		}
		if !slices.Equal(all.hot[key], whole) {
			t.Errorf("%s: with nothing compacted the view has\n%q\nand the chronicle\n%q", key, all.hot[key], whole)
		}
		if few.unread[key] != all.unread[key] {
			t.Errorf("%s: %d unread, or %d with everything in the world", key, few.unread[key], all.unread[key])
		}
		tail := few.hot[key]
		if len(tail) > 4 || len(tail) > len(whole) || !slices.Equal(tail, whole[len(whole)-len(tail):]) {
			t.Errorf("%s: the view has %q, no tail of %q", key, tail, whole)
		}
	}
	if len(big.stored("message")) < 30 || len(small.stored("message")) != 9 {
		t.Errorf("%d and %d messages are left in the worlds", len(big.stored("message")), len(small.stored("message")))
	}

	// join_forward: the wiretap and the late joiner get nothing from before.
	first := func(key string) string { return all.archive[key][0] }
	if got := first("dan den"); got != "6 ann: den 2.0" {
		t.Errorf("the wiretap starts at %q", got)
	}
	if got := first("cat den"); got != "11 bob: sincerely, bob" {
		t.Errorf("the late joiner starts at %q", got)
	}
	for _, who := range []string{"dan", "cat"} {
		if slices.ContainsFunc(all.archive[who+" den"], func(s string) bool { return strings.Contains(s, "slow letter") }) {
			t.Errorf("%s got a letter posted before joining", who)
		}
	}
	// full_on_join: a new ghost gets the lounge from its first word.
	if len(all.archive["dan lounge"]) != 7 || first("dan lounge") != "1 cat: boo 0" || len(few.archive["dan lounge"]) != 7 {
		t.Errorf("dan reads the lounge as %q", all.archive["dan lounge"])
	}
	if len(all.archive["ann lounge"]) != 0 || all.hot["ann lounge"] != nil && len(all.hot["ann lounge"]) != 0 || big.channel("ann", "lounge") != nil {
		t.Error("the living hear the dead")
	}

	// The archive is announced only to those whose own messages went there.
	if n := small.channel("ann", "den")["archived_before_seq"].Int64; n == 0 {
		t.Error("ann is not told that older messages are in her chronicle")
	}
	fresh := open(t, obj{"hot_window": abi.Int(1)})
	for i := range 4 {
		fresh.say("ann", "den", fmt.Sprint(i))
	}
	fresh.enroll("dan", "den", true)
	if ch := fresh.channel("dan", "den"); ch["archived_before_seq"].Int64 != 0 || ch["unread_count"].Int64 != 0 || len(ch["messages"].List) != 0 {
		t.Errorf("a new wiretap can tell what was there before: %+v", ch)
	}
}

func TestCompaction(t *testing.T) {
	r := open(t, obj{"hot_window": abi.Int(2)})
	letter := say("den", "slow")
	letter["deliver_delay_time"] = abi.Int(1)
	r.do("committed", "ann", "post_message", letter)
	for i := range 5 {
		r.say("bob", "den", fmt.Sprint(i))
	}
	seqs := func() (out []int64) {
		for _, m := range r.stored("message") {
			out = append(out, m.Props["seq"].Int64)
		}
		slices.Sort(out)
		return out
	}
	if got := seqs(); !slices.Equal(got, []int64{1, 5, 6}) { // what is under way is never dropped
		t.Errorf("messages %v are left", got)
	}
	r.control("advance")
	if got := seqs(); !slices.Equal(got, []int64{5, 6}) {
		t.Errorf("messages %v are left after the delivery", got)
	}
	i := slices.IndexFunc(r.stored("channel"), func(e *abi.Entity) bool { return e.ID == "den" })
	if ch := r.stored("channel")[i]; ch.Props["archived_before_seq"].Int64 != 4 || ch.Props["seq_counter"].Int64 != 6 {
		t.Errorf("the den is %+v", ch.Props)
	}
	st, err := store.Reconstruct(r.b, r.e.Last().Step)
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"char_ann", "char_bob"} {
		for _, rel := range store.NewOverlay(st.Graph).OutEdges(who, "AUTHORED") {
			if _, ok := store.NewOverlay(st.Graph).GetEntity(rel.ToID); !ok {
				t.Errorf("a dropped message left %+v", rel)
			}
		}
	}
	r.verify()
}

func TestWindows(t *testing.T) {
	with := func(window obj) *room {
		r := open(t, obj{"window": abi.Map(window)})
		for i := range 6 {
			r.say("bob", "den", fmt.Sprint(i))
		}
		return r
	}
	r := with(obj{"k": abi.Int(2)})
	if got := r.hot("ann", "den"); len(got) != 6 { // all unread
		t.Errorf("unread: %q", got)
	}
	wantLines(t, "read", r.hot("bob", "den"), "5 bob: 4", "6 bob: 5")
	r.say("ann", "den", "hm")
	r.say("bob", "den", "what?")
	if ch := r.channel("ann", "den"); ch["unread_count"].Int64 != 1 {
		t.Errorf("unread: %+v", ch["unread_count"])
	}
	if got := r.hot("ann", "den"); len(got) != 4 || got[0] != "5 bob: 4" { // with 3 for context
		t.Errorf("ann reads %q", got)
	}
	r.verify()

	r = with(obj{"k": abi.Int(2), "window_mode": abi.Str("last_k")})
	wantLines(t, "last_k", r.hot("ann", "den"), "5 bob: 4", "6 bob: 5")
	r = with(obj{"max_bytes": abi.Int(150)})
	wantLines(t, "max_bytes", r.hot("ann", "den"), "5 bob: 4", "6 bob: 5")
	if !r.channel("ann", "den")["truncated"].Bool {
		t.Error("the cut is not announced")
	}
}

func TestChannelSchemas(t *testing.T) {
	r := open(t, nil)
	r.say("ann", "square", "hi")
	keys := func(e *abi.Entity) []string { return slices.Sorted(maps.Keys(e.Props)) }
	want := map[string]string{
		"channel": "allowed_roles archived_before_seq history_policy hot_window locked max_body_bytes max_msgs_per_actor_per_phase max_msgs_per_phase name phase_msg_count seq_counter visibility_mode",
		"message": "body claimed_sender_id deliver_at_time delivered phase_name posted_step posted_time readers seq true_sender_id",
		"phase":   "active_actor_ids active_channel_ids allowed_verbs deadline_time exec_mode mode name passed_actor_ids round speaker_index",
	}
	for kind, props := range want {
		if got := strings.Join(keys(r.stored(kind)[0]), " "); got != props {
			t.Errorf("%s has %s, want %s", kind, got, props)
		}
	}
	m := r.stored("message")[0]
	if m.Props["posted_step"].Int64 != 1 {
		t.Errorf("posted_step %d", m.Props["posted_step"].Int64)
	}
	st, _ := store.Reconstruct(r.b, 1)
	ov := store.NewOverlay(st.Graph)
	if len(ov.OutEdges(m.ID, "POSTED_IN")) != 1 || len(ov.InEdges(m.ID, "AUTHORED")) != 1 {
		t.Error("the message lacks its edges")
	}
	meta := ov.OutEdges("char_ann", "MEMBER_OF")[0].Meta
	if got := strings.Join(slices.Sorted(maps.Keys(meta)), " "); got != "can_read can_write hidden_member joined_at_seq last_seen_seq phase_sent" {
		t.Errorf("MEMBER_OF has %s", got)
	}
	for args, want := range map[string]string{
		"'c', 'c', history_policy = 'full_on_join'": "full_on_join needs",
		"'c', 'c', visibility_mode = 'secret'":      "unknown visibility_mode",
		"'c', 'c', hot_window = -1":                 "must not be negative",
	} {
		src := "load('@age/messages.star', 'messages')\nmessages.channel(" + args + ")\n"
		if _, err := LoadFS(files(map[string]string{"cartridge.star": src}), nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("channel(%s): %v", args, err)
		}
	}
}

// A run keeps the library it started with, whatever the binary ships.
func TestLibraryIsPinned(t *testing.T) {
	c, err := LoadDir("testdata/parley", nil)
	if err != nil {
		t.Fatal(err)
	}
	v, err := abi.DecodeValue(c.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	src := v.Map["files"].Map["@age/messages.star"].String
	if disk, err := os.ReadFile("stdlib/messages.star"); err != nil || src != string(disk) {
		t.Fatalf("the bundle does not hold the exact library: %v", err)
	}
	plain := loadSrc(t, basics+"cartridge(name='t', version='1', check_gate=_gate, project_view=_view)")
	if strings.Contains(string(plain.Bundle), "@age/") {
		t.Error("a cartridge that loads no library carries it")
	}

	// A bundle from an AGE that shipped another library.
	const now, then = `return reject("the message is empty")`, `return reject("say something")`
	if strings.Count(src, now) != 1 {
		t.Fatal("the library has changed; change this test")
	}
	v.Map["files"].Map["@age/messages.star"] = abi.Str(strings.Replace(src, now, then, 1))
	old, err := Load(abi.AppendValue(nil, v))
	if err != nil {
		t.Fatal(err)
	}
	if old.Hash() == c.Hash() {
		t.Error("the library is not part of the cartridge hash")
	}
	b := store.NewMem(store.Meta{WorldSeed: 1})
	e, err := engine.New(b, old, folk, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	r := &room{t: t, e: e, b: b}
	if why := r.refused("ann", "square", ""); why != "say something" {
		t.Errorf("the old bundle ran the new library: %q", why)
	}
	r.say("ann", "square", "hello")
	r.verify()
	if r.e, err = engine.Resume(b, Load, nil, engine.Options{}); err != nil {
		t.Fatal(err)
	}
	if why := r.refused("ann", "square", ""); why != "say something" {
		t.Errorf("the resumed run took the new library: %q", why)
	}

	// Without its library a bundle does not load.
	delete(v.Map["files"].Map, "@age/messages.star")
	if _, err := Load(abi.AppendValue(nil, v)); err == nil || !strings.Contains(err.Error(), "no file @age/messages.star") {
		t.Errorf("a bundle without its library: %v", err)
	}
}

func TestBotsAndDefaultAction(t *testing.T) {
	c := loadSrc(t, basics+`
def bot(ctx, view):
    if ctx.role == "bad":
        return "nothing"
    return action("go", {"n": rng.int(1, 1000), "legal": view.affordances[0].choices["x"], "seen": [e.id for e in view.entities], "at": ctx.step}, rationale = "because")
def default(ctx, world):
    return action("go", {"who": ctx.actor_id}) if ctx.role == "player" else None
cartridge(name="t", version="1", check_gate=_gate, project_view=_view, bots={"b": bot}, default_action=default)`)
	if got := c.Runtime.Manifest().Bots; !slices.Equal(got, []string{"b"}) {
		t.Errorf("bots %v", got)
	}
	in := abi.BotInput{Step: 4, Seed: 9, ActorID: "p", Role: "player", View: abi.StateSnapshot{
		Entities: []abi.Entity{{ID: "e", Kind: "k"}}, Affordances: []abi.Affordance{{Verb: "go", DynamicEnums: map[string][]string{"x": {"a", "b"}}}}}}
	a, err := c.Runtime.CallBot("b", in)
	if err != nil || a.Verb != "go" || a.Rationale != "because" || a.Args["at"].Int64 != 4 || len(a.Args["legal"].List) != 2 || a.Args["seen"].List[0].String != "e" {
		t.Errorf("%+v, %v", a, err)
	}
	if b, _ := c.Runtime.CallBot("b", in); !b.Args["n"].Equal(a.Args["n"]) {
		t.Error("the same seed gave another choice")
	}
	in.Seed++
	if b, _ := c.Runtime.CallBot("b", in); b.Args["n"].Equal(a.Args["n"]) {
		t.Error("another seed gave the same choice")
	}
	in.Role = "bad"
	for _, name := range []string{"b", "nope"} {
		if _, err := c.Runtime.CallBot(name, in); err == nil {
			t.Errorf("bot %s: no error", name)
		}
	}
	w := newWorld(t)
	if a, err := c.Runtime.DefaultAction("p", "player", w); err != nil || a == nil || a.Args["who"].String != "p" {
		t.Errorf("%+v, %v", a, err)
	}
	for range 2 { // a caller may change what it is given
		if a, err := c.Runtime.DefaultAction("p", "player", w); err != nil || a.Args["who"].String != "p" {
			t.Errorf("%+v, %v", a, err)
		} else {
			a.Args["who"] = abi.Str("changed")
		}
	}
	if a, err := c.Runtime.DefaultAction("p", "dm", w); err != nil || a != nil {
		t.Errorf("%+v, %v", a, err)
	}
	if a, err := loadSrc(t, basics+"cartridge(name='t', version='1', check_gate=_gate, project_view=_view)").Runtime.DefaultAction("p", "player", w); err != nil || a != nil {
		t.Errorf("%+v, %v", a, err)
	}
}

func TestConfigOfBundle(t *testing.T) {
	c, err := LoadDir("testdata/parley", obj{"hot_window": abi.Int(7)})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Config(c.Bundle); err != nil || got["hot_window"].Int64 != 7 {
		t.Errorf("%v, %v", got, err)
	}
	if _, err := Config([]byte("x")); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("%v", err)
	}
}
