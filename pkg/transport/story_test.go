package transport_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
)

// playTurns plays a few turns of a duel over both transports and returns the
// raw state p1 was given at every step it acted on.
func playTurns(r *rig) map[uint64]string {
	r.t.Helper()
	p1, p2 := r.mcp("p1"), r.http("p2")
	shown := map[uint64]string{}
	for i, move := range []string{"tackle", "shell_guard", "splash_jet"} {
		raw := p1.MustRead("age://view/state")
		var v abi.StateSnapshot
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			r.t.Fatal(err)
		}
		shown[v.Step] = raw
		done := make(chan reply)
		go func() {
			done <- p2.Post("/v1/actions", args{"request_id": fmt.Sprint(i), "basis_step": v.Step, "verb": "use_move", "args": tackle(), "rationale": "because", "observed_view_hash": "ff", "model_id": "liar"})
		}()
		r.want(p1.Act(fmt.Sprint(i), v.Step, "use_move", args{"move": move, "observed_view_hash": "ff", "model_id": "liar", "rationale": "since"}), "committed")
		r.want(<-done, "committed")
	}
	return shown
}

func TestProvenance(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers, views: true})
	shown := playTurns(r)
	for _, row := range r.inputs() {
		if row.Kind != store.KindAction {
			continue
		}
		if row.ModelID != "model-of-"+row.ActorID || row.Rationale == "" {
			t.Errorf("logged %+v", row)
		}
		if row.ActorID == "p1" {
			// The hash of exactly the bytes the client was sent.
			if want := sha256.Sum256([]byte(shown[row.BasisStep])); !bytes.Equal(row.ObservedViewHash, want[:]) {
				t.Errorf("step %d: logged view %x, sent %x", row.BasisStep, row.ObservedViewHash, want)
			}
		}
	}
	// p2 never looked before its first move, only at what its actions returned.
	if h := r.input("p2", "0").ObservedViewHash; h != nil {
		t.Errorf("p2 saw %x before looking", h)
	}
	if h := r.input("p2", "1").ObservedViewHash; len(h) != 32 {
		t.Error("the view in an answer does not count as seen")
	}

	// actor_views has one row for each actor and step, and every logged hash is there.
	r.mcp("p1").MustRead("age://view/chronicle?since_seq=2")
	r.mcp("p1").State()
	r.mcp("p1").State()
	views, err := r.b.ActorViews(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]string{}
	for _, v := range views {
		key := fmt.Sprint(v.ActorID, "@", v.Step)
		sum := sha256.Sum256(v.Snapshot)
		if byKey[key] != "" || !bytes.Equal(sum[:], v.Hash) {
			t.Errorf("%s: twice, or not what its hash says", key)
		}
		byKey[key] = hex.EncodeToString(v.Hash)
	}
	for _, row := range r.inputs() {
		if row.ObservedViewHash != nil && byKey[fmt.Sprint(row.ActorID, "@", row.BasisStep)] != hex.EncodeToString(row.ObservedViewHash) {
			t.Errorf("no view for %s at step %d", row.ActorID, row.BasisStep)
		}
	}
	reads, err := r.b.ResourceReads(0, 100)
	if err != nil || len(reads) != 1 {
		t.Fatalf("%+v %v", reads, err)
	}
	if got := reads[0]; got.ActorID != "p1" || got.Step != 3 || got.URI != "age://view/chronicle" || got.Query != `{"since_seq":2}` || len(got.ResultHash) != 32 {
		t.Errorf("logged the read as %+v", got)
	}
	r.verify()
}

// Recording views changes neither the run nor, when it is off, the save file.
func TestRecordViewsChangesNothing(t *testing.T) {
	with, without := serve(t, setup{cart: duel(t), actors: trainers, views: true}), serve(t, setup{cart: duel(t), actors: trainers})
	playTurns(with)
	playTurns(without)
	with.e.Flush()
	without.e.Flush()
	a, _ := with.b.Steps(0, 100)
	b, _ := without.b.Steps(0, 100)
	if len(a) != 4 || len(a) != len(b) {
		t.Fatalf("%d and %d steps", len(a), len(b))
	}
	for i := range a {
		if a[i].StateHash != b[i].StateHash || a[i].EventsHash != b[i].EventsHash {
			t.Errorf("step %d differs", i)
		}
	}
	without.mcp("p1").MustRead("age://view/chronicle")
	views, _ := without.b.ActorViews(0, 100)
	reads, _ := without.b.ResourceReads(0, 100)
	if len(views)+len(reads) != 0 {
		t.Errorf("recorded %d views and %d reads without being asked", len(views), len(reads))
	}
}

func TestRequireRationale(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers, bots: map[string]string{"p2": "greedy"}, host: host.Options{RequireRationale: true}})
	p1, web := r.mcp("p1"), r.http("p1")
	_, tools := p1.Tools()
	has(t, "the schema", jsonOf(tools["use_move"].InputSchema), `"required":["request_id","basis_step","rationale","move"]`)
	for _, why := range []any{nil, "", " \n\t"} {
		a := args{"move": "tackle"}
		body := args{"request_id": "a", "basis_step": 0, "verb": "use_move", "args": tackle()}
		if why != nil {
			a["rationale"], body["rationale"] = why, why
		}
		if got := r.refused(p1.Act("a", 0, "use_move", a), "rationale_required"); !got.Failed || got.Can("use_move") == nil {
			t.Errorf("%q: %s", why, got.Raw)
		}
		if got := r.refused(web.Post("/v1/actions", body), "rationale_required"); got.HTTP != 400 {
			t.Errorf("%q: %d", why, got.HTTP)
		}
	}
	if n := len(r.inputs()); n > 1 { // p2's
		t.Errorf("%d inputs were logged", n)
	}
	r.want(p1.Act("a", 0, "use_move", args{"move": "tackle", "rationale": "it is sturdy"}), "committed") // the ID is still free
	if row := r.input("p1", "a"); row.Rationale != "it is sturdy" {
		t.Errorf("logged %+v", row)
	}
	r.want(p1.Act("a", 0, "use_move", args{"move": "tackle"}), "committed") // a retry needs no new reason
}

// ---- channels ----

var folk = []abi.ActorRecord{
	{ActorID: "ann", Role: "player", EntityID: "char_ann"}, {ActorID: "bob", Role: "player", EntityID: "char_bob"},
	{ActorID: "cat", Role: "player", EntityID: "char_cat"}, {ActorID: "dan", Role: "player", EntityID: "char_dan"},
	{ActorID: "ref", Role: "dm"},
}

type page struct {
	ChannelID string `json:"channel_id"`
	Messages  []struct {
		Seq       int64  `json:"seq"`
		Sender    string `json:"sender"`
		Body      string `json:"body"`
		Claimed   string `json:"claimed_sender_id"`
		True      string `json:"true_sender_id"`
		Forged    bool   `json:"forged"`
		Delivered bool   `json:"delivered"`
		DeliverAt int64  `json:"deliver_at_time"`
	} `json:"messages"`
	Next int64  `json:"next_after_seq"`
	More bool   `json:"more"`
	Step uint64 `json:"step"`
}

// talk serves a long conversation with joins, a wiretap, a death, a forgery and
// letters, in channels that keep only window messages in the world.
func talk(t *testing.T, window int64, views bool) *rig {
	t.Helper()
	r := serve(t, setup{cart: load(t, parley, obj{"hot_window": abi.Int(window)}), actors: folk, stopped: true, views: views})
	n := 0
	do := func(actor, verb string, a obj) {
		t.Helper()
		n++
		who, _ := r.e.Actor(actor)
		res, err := r.e.SubmitAndRun(abi.ActionRequest{RequestID: fmt.Sprint("q", n), ActorID: actor, Role: who.Role, BasisStep: r.e.Last().Step, Verb: verb, Args: a})
		if err != nil || res[0].Status != "committed" {
			t.Fatalf("%s of %s: %+v %v", verb, actor, res, err)
		}
	}
	say := func(actor, channel, body string, more ...obj) {
		t.Helper()
		a := obj{"channel_id": abi.Str(channel), "body": abi.Str(body)}
		for _, m := range more {
			for k, v := range m {
				a[k] = v
			}
		}
		do(actor, "post_message", a)
	}
	advance := func() {
		t.Helper()
		if _, err := r.e.ControlAndRun(abi.ControlInput{Kind: "advance", ActorID: "ref"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	chat := func(round, count int) {
		for i := range count {
			say([]string{"ann", "bob"}[i%2], "den", fmt.Sprintf("den %d.%d", round, i))
		}
	}
	chat(1, 4)                                                              // 1-4
	say("bob", "den", "slow letter", obj{"deliver_delay_time": abi.Int(2)}) // 5
	do("ref", "enroll", obj{"who": abi.Str("dan"), "channel": abi.Str("den"), "hidden": abi.Bool(true)})
	chat(2, 4) // 6-9
	advance()
	say("ann", "den", "sincerely, bob", obj{"claimed_sender_id": abi.Str("bob")}) // 10
	do("ref", "kill", obj{"who": abi.Str("cat")})
	do("ref", "begin", obj{"name": abi.Str("night"), "mode": abi.Str("open_floor"), "actors": abi.Str("ann,bob,cat,dan")})
	for i := range 6 {
		say("cat", "lounge", fmt.Sprintf("boo %d", i))
	}
	advance()  // the letter arrives
	chat(3, 4) // 11-14
	do("ref", "kill", obj{"who": abi.Str("dan")})
	say("ann", "den", "late letter", obj{"deliver_delay_time": abi.Int(9)}) // 15, under way
	return r
}

func (r *rig) page(c *playtest.MCP, a args) (p page) {
	r.t.Helper()
	got := c.Call("read_channel", a)
	if err := json.Unmarshal([]byte(got.Raw), &p); err != nil || got.Failed {
		r.t.Fatalf("read_channel %v: %s", a, got.Raw)
	}
	return p
}

func TestReadChannel(t *testing.T) {
	small, big := talk(t, 2, true), talk(t, 1000, false)
	inputs, last := small.inputs(), small.e.Last()

	read := func(r *rig, who, channel string) (whole page, raw string) {
		c := r.mcp(who)
		raw = c.MustRead("age://view/channel/" + channel + "?limit=200&after_seq=0") // in any order
		if err := json.Unmarshal([]byte(raw), &whole); err != nil {
			t.Fatal(err)
		}
		tool := c.Call("read_channel", args{"channel_id": channel, "limit": 200})
		if tool.Raw != raw {
			t.Errorf("%s in %s: the tool says\n%s\nthe resource\n%s", who, channel, tool.Raw, raw)
		}
		// Page by page it is the same transcript.
		after := int64(0)
		for i := 0; ; {
			p := r.page(c, args{"channel_id": channel, "after_seq": after, "limit": 3})
			for _, m := range p.Messages {
				if i >= len(whole.Messages) || m != whole.Messages[i] {
					t.Fatalf("%s in %s: page by page message %d is %+v", who, channel, i, m)
				}
				i++
			}
			after = p.Next
			if !p.More {
				if i != len(whole.Messages) {
					t.Errorf("%s in %s: page by page there are %d messages of %d", who, channel, i, len(whole.Messages))
				}
				return whole, raw
			}
		}
	}
	seqs := func(p page) (out []int64) {
		for _, m := range p.Messages {
			out = append(out, m.Seq)
		}
		return out
	}
	upTo := func(from, to int64) (out []int64) {
		for ; from <= to; from++ {
			out = append(out, from)
		}
		return out
	}
	for _, tc := range []struct {
		who, channel string
		want         []int64
	}{
		{"ann", "den", upTo(1, 14)}, {"bob", "den", upTo(1, 14)}, // a letter shows only once it has arrived
		{"dan", "den", upTo(6, 14)},                                  // join_forward, and no letter from before
		{"cat", "lounge", upTo(1, 6)}, {"dan", "lounge", upTo(1, 6)}, // full_on_join by role
		{"ref", "den", upTo(1, 15)}, {"ref", "lounge", upTo(1, 6)},
		{"ann", "square", nil},
	} {
		few, rawFew := read(small, tc.who, tc.channel)
		_, rawAll := read(big, tc.who, tc.channel)
		if rawFew != rawAll {
			t.Errorf("%s in %s: the hot window shows:\n%s\n%s", tc.who, tc.channel, rawFew, rawAll)
		}
		if got := seqs(few); !slices.Equal(got, tc.want) {
			t.Errorf("%s in %s reads %v, want %v", tc.who, tc.channel, got, tc.want)
		}
		if tc.who != "ref" {
			lacks(t, tc.who, rawFew, "true_sender_id", "forged", "delivered", "archived", "hot", "late letter")
			for _, m := range few.Messages {
				if tc.channel == "den" && m.Seq == 10 && m.Sender != "bob" {
					t.Errorf("%s reads the forgery as from %q", tc.who, m.Sender)
				}
			}
		}
	}
	den, _ := read(small, "ref", "den")
	if m := den.Messages[9]; m.True != "ann" || m.Claimed != "bob" || !m.Forged || !m.Delivered {
		t.Errorf("the referee reads the forgery as %+v", m)
	}
	if m := den.Messages[4]; m.True != "bob" || m.Forged || !m.Delivered || m.DeliverAt != 2 {
		t.Errorf("the referee reads the letter as %+v", m)
	}
	if m := den.Messages[14]; m.Delivered || m.DeliverAt != 11 {
		t.Errorf("the referee reads the letter under way as %+v", m)
	}

	// A channel one may not read is a channel that does not exist.
	cat, ann := small.mcp("cat"), small.mcp("ann")
	for _, c := range []*playtest.MCP{cat, ann} {
		id := "lounge"
		if c == cat {
			id = "den"
		}
		hidden, none := c.Call("read_channel", args{"channel_id": id}), c.Call("read_channel", args{"channel_id": "nowhere"})
		if hidden.Error != "not_found" || hidden.Message != "there is no channel \""+id+"\" that you can read" || none.Error != "not_found" {
			t.Errorf("%s: %s, %s", id, hidden.Raw, none.Raw)
		}
		if got, err := c.Read("age://view/channel/" + id); err == nil {
			t.Errorf("%s: %s", id, got)
		}
	}
	if got := ann.Call("read_channel", args{"channel_id": "char_bob"}); got.Error != "not_found" {
		t.Errorf("an entity that is no channel: %s", got.Raw)
	}

	if got := ann.Call("read_channel", args{"channel_id": "den", "after": 3}); got.Error != "malformed_request" {
		t.Errorf("an argument that does not exist: %s", got.Raw)
	}
	if got := ann.Call("read_channel", args{"channel_id": "den", "actor_id": "ref"}); got.Failed || strings.Contains(got.Raw, "true_sender_id") {
		t.Errorf("a claimed identity: %s", got.Raw)
	}

	// Reading is no input and no step, but it is on record.
	if now := small.inputs(); len(now) != len(inputs) || small.e.Last() != last {
		t.Errorf("reading made %d inputs and led to step %d", len(now)-len(inputs), small.e.Last().Step)
	}
	reads, err := small.b.ResourceReads(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(reads, func(r store.ReadRow) bool {
		return r.ActorID == "ann" && r.URI == "age://view/channel/den" && r.Query == `{"after_seq":0,"limit":200}` && r.Step == last.Step
	}) {
		t.Errorf("the reads are recorded as %+v", reads)
	}
	small.verify()
	big.verify()
}

// A transcript of many chunks reads the same forwards, from the middle and again.
func TestLongScrollback(t *testing.T) {
	const total = 1300
	r := serve(t, setup{cart: load(t, parley, obj{"hot_window": abi.Int(5)}), actors: folk, stopped: true})
	for i := range total {
		a := obj{"channel_id": abi.Str("den"), "body": abi.Str(fmt.Sprint("m", i+1))}
		if i%100 == 6 {
			a["claimed_sender_id"] = abi.Str("bob") // ann forges
		}
		who := "ann"
		if i%3 == 0 && i%100 != 6 {
			who = "bob"
		}
		if res, err := r.e.SubmitAndRun(abi.ActionRequest{RequestID: fmt.Sprint(i), ActorID: who, Role: "player", BasisStep: r.e.Last().Step, Verb: "post_message", Args: a}); err != nil || res[0].Status != "committed" {
			t.Fatal(res, err)
		}
	}
	for _, who := range []string{"bob", "ref"} {
		c := r.mcp(who)
		for _, after := range []int64{1200, 0, 600, 499, 1290, 3} {
			for {
				p := r.page(c, args{"channel_id": "den", "after_seq": after, "limit": 200})
				if want := min(200, total-after); int64(len(p.Messages)) != want || p.More != (total-after > 200) {
					t.Fatalf("%s after %d: %d messages, more %t", who, after, len(p.Messages), p.More)
				}
				for i, m := range p.Messages {
					if m.Seq != after+int64(i)+1 || m.Body != fmt.Sprint("m", m.Seq) || who == "ref" && m.Forged != (m.Seq%100 == 7) {
						t.Fatalf("%s after %d: message %d is %+v", who, after, i, m)
					}
				}
				if after = p.Next; !p.More {
					break
				}
			}
		}
	}
}

func TestChannelToolOnlyWithChannels(t *testing.T) {
	for dir, want := range map[string]bool{monbattle: false, parley: true} {
		actors := trainers
		if want {
			actors = folk
		}
		_, tools := serve(t, setup{cart: load(t, dir, nil), actors: actors, stopped: true}).mcp(actors[0].ActorID).Tools()
		if _, ok := tools["read_channel"]; ok != want {
			t.Errorf("%s: read_channel is there: %t", dir, ok)
		}
	}
}

// Speaking over MCP in a room with channels, with the roles that change there.
func TestConversationOverMCP(t *testing.T) {
	r := serve(t, setup{cart: load(t, parley, nil), actors: folk})
	ann, cat := r.mcp("ann"), playtest.Connect(t, playtest.Streamable(r.mcpURL, "token-cat"), true)
	got := r.want(ann.Act("1", 0, "post_message", args{"channel_id": "square", "body": "hello"}), "committed")
	if len(got.Chronicle) != 1 || !slices.Contains(got.Can("post_message")["channel_id"], "den") {
		t.Errorf("%s", got.Raw)
	}
	heard := r.want(cat.Call("wait_for_turn", args{"since_step": 0}), "ready")
	has(t, "cat", heard.Raw, "hello")
	if p := r.page(cat, args{"channel_id": "square"}); len(p.Messages) != 1 || p.Messages[0].Body != "hello" {
		t.Errorf("%+v", p)
	}
	before, _ := cat.Tools()
	r.want(r.http("ref").Act("k", 1, "kill", args{"who": "cat"}), "committed")
	after, _ := cat.Tools()
	if before != after { // a ghost has the same verbs here
		t.Errorf("the tools of a ghost differ:\n%s\n%s", before, after)
	}
	if p := r.page(cat, args{"channel_id": "lounge"}); len(p.Messages) != 0 {
		t.Errorf("%+v", p)
	}
	r.verify()
}
