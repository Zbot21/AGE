package studio

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
	httpapi "github.com/Zbot21/AGE/pkg/transport/http"
)

// site is a Studio that listens.
type site struct {
	t   testing.TB
	s   *Server
	url string
}

func serve(t testing.TB, opts Options) *site {
	t.Helper()
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		s.Close()
	})
	return &site{t, s, srv.URL}
}

// get asks for path, a query with it, and returns the status and the body.
func (s *site) get(path string) (int, string) {
	s.t.Helper()
	res, err := http.Get(s.url + "/api/studio/" + path)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return res.StatusCode, string(b)
}

// into decodes an answer into v, and returns its text.
func (s *site) into(path string, v any) string {
	s.t.Helper()
	code, body := s.get(path)
	if code != 200 {
		s.t.Fatalf("%s: %d %s", path, code, body)
	}
	if err := json.Unmarshal([]byte(body), v); err != nil {
		s.t.Fatalf("%s: %v in %s", path, err, body)
	}
	return body
}

func (s *site) frame(query string) (f frameAnswer) {
	s.t.Helper()
	s.into("frame?"+query, &f)
	return f
}

type eventsAnswer struct {
	AtStep uint64  `json:"at_step"`
	Role   string  `json:"role"`
	Events []event `json:"events"`
	Next   *int    `json:"next_offset"`
}

func (s *site) events(query string) (e eventsAnswer) {
	s.t.Helper()
	s.into("events?"+query, &e)
	return e
}

func (s *site) refused(path string, want int, code string) {
	s.t.Helper()
	got, body := s.get(path)
	var f struct{ Error, Message string }
	if err := json.Unmarshal([]byte(body), &f); err != nil || got != want || f.Error != code || f.Message == "" {
		s.t.Errorf("%s: %d %s, want %d %s", path, got, body, want, code)
	}
}

// wake plays the wake of a hero who dies in step 40, with what the dead say in steps
// 30 to 38. There is no dm.
func wake(t testing.TB, to uint64, opts engine.Options) *playtest.Run {
	t.Helper()
	actors := []abi.ActorRecord{{ActorID: "ghost", Role: "dead", EntityID: "body:ghost"}, {ActorID: "hero", Role: "player", EntityID: "body:hero"},
		{ActorID: "peer", Role: "player", EntityID: "body:peer"}}
	run := playtest.Record(t, 1<<63+5, playtest.Cartridge(t, "pkg/studio/testdata/wake", nil), actors, opts)
	goOnWake(run, to)
	return run
}

func goOnWake(run *playtest.Run, to uint64) {
	run.T.Helper()
	say := func(actor, channel, body, as string) {
		if actor == "peer" { // the others act without looking
			run.Look(actor)
		}
		args := obj{"channel_id": abi.Str(channel), "body": abi.Str(body)}
		if as != "" {
			args["claimed_sender_id"] = abi.Str(as)
		}
		if got := run.Do(actor, fmt.Sprintf("%s-%d", actor, run.E.Last().Step+1), "post_message", args); got != store.StatusPending {
			run.T.Fatal(got)
		}
	}
	for run.E.Last().Step < to {
		step := run.E.Last().Step + 1
		if step >= 30 && step <= 38 {
			say("ghost", "chan:dead_lounge", fmt.Sprintf("LOUNGE word %d", step), "")
		}
		if step%5 == 0 {
			say("peer", "chan:square", fmt.Sprintf("square %d", step), "")
			say("hero", "chan:square", fmt.Sprintf("answer %d", step), "")
		}
		if step == 12 {
			say("peer", "chan:square", "it was me all along", "hero")
		}
		if _, err := run.E.Step(); err != nil {
			run.T.Fatal(err)
		}
	}
}

func lounge(evs []event) (n int) {
	for _, ev := range evs {
		if ev.Payload["channel_id"].String == "chan:dead_lounge" {
			n++
		}
	}
	return n
}

// What an actor could see is told by the role it had at the step looked at, not by the
// one it came to have.
func TestHistoricalRole(t *testing.T) {
	run := wake(t, 50, engine.Options{CheckpointEvery: 10})
	run.Close()
	s := serve(t, Options{Save: run.Path})

	var m metaAnswer
	s.into("meta", &m)
	var hero actor
	for _, a := range m.Actors {
		if a.Role == "dm" || a.Role == "observer" {
			t.Fatalf("the run has a %s", a.Role)
		}
		if a.ActorID == "hero" {
			hero = a
		}
	}
	if hero.Role != "dead" || len(hero.Changes) == 0 {
		t.Fatalf("the hero is %+v", hero)
	}

	// Before the death nothing of the lounge can be seen, however it is asked for.
	for _, step := range []int{5, 29, 35, 39} {
		f := s.frame(fmt.Sprintf("step=%d&lens=actor:hero", step))
		if f.Role != "player" || len(f.Channels) != 1 || f.Channels[0].ID != "chan:square" {
			t.Errorf("step %d: role %s, channels %+v", step, f.Role, f.Channels)
		}
		for _, q := range []string{"at_step=%[1]d&from=0&to=%[1]d", "at_step=%[1]d&from=0&to=50", "at_step=%[1]d&types=message_posted", "to=%[1]d&order=desc"} {
			_, body := s.get("events?lens=actor:hero&" + fmt.Sprintf(q, step))
			if strings.Contains(body, "LOUNGE") || strings.Contains(body, "lounge") || !strings.Contains(body, `"role":"player"`) {
				t.Errorf("step %d, %s: %s", step, q, body)
			}
		}
		if _, body := s.get(fmt.Sprintf("frame?step=%d&lens=actor:hero", step)); strings.Contains(body, "LOUNGE") || strings.Contains(body, "lounge") {
			t.Errorf("step %d: %s", step, body)
		}
	}
	// After it all of it, also what was said before.
	f := s.frame("step=45&lens=actor:hero")
	i := slices.IndexFunc(f.Channels, func(c channel) bool { return c.ID == "chan:dead_lounge" })
	if f.Role != "dead" || i < 0 || len(f.Channels[i].Messages) != 9 || f.Channels[i].Messages[0].Body != "LOUNGE word 30" {
		t.Errorf("role %s, channels %+v", f.Role, f.Channels)
	}
	if e := s.events("at_step=45&from=0&to=45&lens=actor:hero"); lounge(e.Events) != 9 || e.Role != "dead" || e.AtStep != 45 {
		t.Errorf("%d words of the lounge, role %s at %d", lounge(e.Events), e.Role, e.AtStep)
	}
	// The peer never sees it.
	if e := s.events("at_step=50&lens=actor:peer"); lounge(e.Events) != 0 {
		t.Error("the living read the lounge")
	}
	// The hero cannot follow causes out of the lounge either.
	id := ""
	for _, ev := range s.events("lens=raw").Events {
		if ev.Payload["channel_id"].String == "chan:dead_lounge" {
			id = ev.EventID
		}
	}
	s.refused("causal?event_id="+id+"&lens=actor:hero&at_step=39", 404, "no_such_event")
	s.refused("causal?event_id=no_such&lens=actor:hero&at_step=39", 404, "no_such_event")
	if code, _ := s.get("causal?event_id=" + id + "&lens=actor:hero&at_step=45"); code != 200 {
		t.Error(code)
	}
}

// The lens of an actor shows what that actor did and why, and nobody else's reasons.
func TestPeersAreStripped(t *testing.T) {
	run := wake(t, 20, engine.Options{CheckpointEvery: 10, RecordViews: true})
	run.Close()
	s := serve(t, Options{Save: run.Path})
	raw := s.frame("step=10")
	if len(raw.Actions) != 2 || raw.Actions[0].ModelID != "model-of-peer" || raw.Actions[1].Rationale != "HERO-10 because of hero" || raw.Actions[0].BasisStep != 9 {
		t.Fatalf("%+v", raw.Actions)
	}
	if raw.Actions[0].Telemetry != nil || raw.View != nil || raw.Lens != "raw" {
		t.Errorf("%+v", raw)
	}
	for _, q := range []string{"frame?step=10&lens=actor:hero", "frame?step=10&lens=actor:hero&diff_against=raw", "events?at_step=10&lens=actor:hero"} {
		code, body := s.get(q)
		if code != 200 || strings.Contains(body, "model-of-peer") || strings.Contains(body, "because of peer") || strings.Contains(body, "PEER-") {
			t.Errorf("%s: %d %s", q, code, body)
		}
	}
	mine := s.frame("step=10&lens=actor:hero")
	if len(mine.Actions) != 1 || mine.Actions[0].ActorID != "hero" || mine.Actions[0].ModelID != "model-of-hero" || mine.Actions[0].Rationale == "" {
		t.Errorf("%+v", mine.Actions)
	}
	if len(mine.Kinds) != 2 || mine.Kinds["scenery"] != 0 || len(mine.Actors) != 0 {
		t.Errorf("kinds %v, actors %v", mine.Kinds, mine.Actors)
	}
	if ghost := s.frame("step=10&lens=actor:ghost"); len(ghost.Actions) != 0 {
		t.Errorf("%+v", ghost.Actions)
	}
	// Nor is it told who else has yet to act, or has.
	if g := s.frame("step=9&gate=1").Gate; g.Total != 3 || !g.Awaited[2].Submitted {
		t.Errorf("%+v", g)
	}
	if g := s.frame("step=9&gate=1&lens=actor:ghost").Gate; g.Total != 1 || len(g.Awaited) != 1 || g.Awaited[0].ActorID != "ghost" {
		t.Errorf("%+v", g)
	}
	// Whom else an event was shown to is no news to an actor.
	for _, ev := range s.events("at_step=20&lens=actor:hero").Events {
		if ev.Visibility != nil || ev.TrueSender != nil || ev.Forged || ev.Type == "message_forged" {
			t.Errorf("%+v", ev)
		}
	}

	// What the raw world has and the view has not.
	d := s.frame("step=10&lens=actor:hero&diff_against=raw").Diff
	if d == nil || d.HiddenTotal == 0 || !slices.ContainsFunc(d.Hidden, func(e *abi.Entity) bool { return e.ID == "stone" }) {
		t.Fatalf("%+v", d)
	}
	if i := slices.IndexFunc(d.Masked, func(m masked) bool { return m.ID == "body:peer" }); i < 0 || d.Masked[i].Omitted["secret"].String != "secret of peer" {
		t.Errorf("%+v", d.Masked)
	}
	if i := slices.IndexFunc(d.Masked, func(m masked) bool { return m.ID == "body:hero" }); i >= 0 && d.Masked[i].Omitted["secret"].Kind != abi.ValNull {
		t.Errorf("the hero's own secret counts as hidden")
	}

}

// The badge tells whether it is known what an actor saw when it chose to act.
func TestVerification(t *testing.T) {
	for _, record := range []bool{true, false} {
		run := wake(t, 12, engine.Options{RecordViews: record})
		run.Close()
		s := serve(t, Options{Save: run.Path})
		badges := func(query string) string {
			var out []string
			for _, a := range s.frame("step=10&" + query).Actions {
				out = append(out, fmt.Sprint(a.ActorID, ":", a.Verification))
			}
			return strings.Join(out, " ")
		}
		asked, plain := "peer:verified_recorded hero:unverifiable", "peer:verified_recorded hero:unverifiable"
		if !record {
			asked, plain = "peer:verified_reconstructed hero:unverifiable", "peer:unverifiable hero:unverifiable"
		}
		if got := badges("verify=reconstruct"); got != asked {
			t.Errorf("recorded %v: %s", record, got)
		}
		if got := badges(""); got != plain {
			t.Errorf("recorded %v, only what is there: %s", record, got)
		}
		if v := s.frame("step=9&lens=actor:peer").View; !v.Proven || (v.Source == "verified_recorded") != record {
			t.Errorf("recorded %v: the view is %+v", record, v)
		}
		if v := s.frame("step=9&lens=actor:hero").View; v.Proven {
			t.Errorf("recorded %v: the hero never looked, but the view is %+v", record, v)
		}
	}
}

// What is hidden comes in pages too, and one entity is found without a look at the others.
func TestHiddenPages(t *testing.T) {
	run := wake(t, 12, engine.Options{})
	run.Close()
	s := serve(t, Options{Save: run.Path})
	all := s.frame("lens=actor:hero&diff_against=raw").Diff
	if all.HiddenTotal < 5 || len(all.Hidden) != all.HiddenTotal || all.Next != nil {
		t.Fatalf("%+v", all)
	}
	var got []string
	for cursor := ""; ; {
		d := s.frame("lens=actor:hero&diff_against=raw&entity_limit=2&diff_cursor=" + url.QueryEscape(cursor)).Diff
		for _, e := range d.Hidden {
			got = append(got, e.ID)
		}
		if d.HiddenTotal != all.HiddenTotal || len(d.Hidden) > 2 {
			t.Fatalf("%+v", d)
		}
		if d.Next == nil {
			break
		}
		cursor = *d.Next
	}
	if len(got) != len(all.Hidden) || !slices.IsSorted(got) {
		t.Errorf("%v", got)
	}
	// The last step is kept for as long as nobody writes to the save.
	if kept := s.s.runs[0].views.list; len(kept) != 1 || kept[0].step != 12 {
		t.Errorf("%d views are kept", len(kept))
	}
	one := func(id string) frameAnswer { return s.frame("lens=actor:hero&diff_against=raw&entity_id=" + id) }
	if f := one("stone"); len(f.Entities) != 0 || f.Diff.HiddenTotal != 1 || f.Diff.Hidden[0].ID != "stone" {
		t.Errorf("%+v", f.Diff)
	}
	if f := one("body:peer"); len(f.Entities) != 1 || f.Diff.HiddenTotal != 0 || len(f.Diff.Masked) != 1 {
		t.Errorf("%+v", f.Diff)
	}
	if f := one("nothing"); len(f.Entities) != 0 || f.Diff.HiddenTotal != 0 {
		t.Errorf("%+v", f.Diff)
	}
}

// A view of the last step is read anew once the run has gone on, with or without Follow.
func TestLastViewMovesOn(t *testing.T) {
	run := wake(t, 4, engine.Options{})
	defer run.Close()
	s := serve(t, Options{Save: run.Path})
	if v := s.frame("lens=actor:peer&step=4").View; v.Proven {
		t.Fatalf("peer has not looked yet, but the view is %+v", v)
	}
	goOnWake(run, 7)
	if v := s.frame("lens=actor:peer&step=4").View; !v.Proven {
		t.Errorf("the view is still %+v", v)
	}
}

func TestForgedSender(t *testing.T) {
	run := wake(t, 15, engine.Options{})
	run.Close()
	s := serve(t, Options{Save: run.Path})
	find := func(evs []event) event {
		i := slices.IndexFunc(evs, func(ev event) bool { return ev.Payload["body"].String == "it was me all along" })
		if i < 0 {
			t.Fatal("the forged message is missing")
		}
		return evs[i]
	}
	if ev := find(s.events("types=message_posted").Events); !ev.Forged || ev.TrueSender == nil || *ev.TrueSender != "peer" {
		t.Errorf("%+v", ev)
	}
	if ev := find(s.events("types=message_posted&lens=actor:hero").Events); ev.Forged || ev.TrueSender != nil {
		t.Errorf("%+v", ev)
	}
	last := func(f frameAnswer) message {
		for _, c := range f.Channels {
			for _, m := range c.Messages {
				if m.Step == 12 {
					return m
				}
			}
		}
		t.Fatal("no message of step 12")
		return message{}
	}
	if m := last(s.frame("step=12")); !m.Forged || m.TrueSender != "peer" || m.Sender != "hero" {
		t.Errorf("%+v", m)
	}
	for _, c := range s.frame("step=12").Channels {
		if c.ID == "chan:wall" && (len(c.Messages) != 1 || c.Messages[0].Sender != "nobody" || c.Messages[0].Forged || c.Messages[0].InTransit) {
			t.Errorf("%+v", c.Messages)
		}
	}
	if m := last(s.frame("step=12&lens=actor:hero")); m.Forged || m.TrueSender != "" || m.Sender != "hero" {
		t.Errorf("%+v", m)
	}
}

// A save file whose run was killed stays as it is, byte for byte, with its -wal.
func TestCrashedSave(t *testing.T) {
	run := wake(t, 45, engine.Options{CheckpointEvery: 10})
	path := filepath.Join(t.TempDir(), "crashed.sqlite")
	sums := func() (out [2][32]byte) {
		for i, suffix := range []string{"", "-wal"} {
			b, err := os.ReadFile(path + suffix)
			if err != nil || len(b) == 0 {
				t.Fatalf("%q: %d bytes, %v", suffix, len(b), err)
			}
			out[i] = sha256.Sum256(b)
		}
		return out
	}
	for _, suffix := range []string{"", "-wal"} { // what a crash leaves behind
		b, err := os.ReadFile(run.Path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := sums()
	s, err := New(Options{Save: path, Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	at := &site{t, s, srv.URL}
	var m metaAnswer
	at.into("meta?outcome=1", &m)
	if m.LastStep != 45 {
		t.Errorf("the last step is %d", m.LastStep)
	}
	for _, q := range []string{"timeline/buckets", "events?order=desc", "frame?bounds=1&gate=1&verify=reconstruct", "frame?step=20&lens=actor:hero&diff_against=raw", "causal?event_id=" + at.events("").Events[0].EventID} {
		if code, body := at.get(q); code != 200 {
			t.Errorf("%s: %d %s", q, code, body)
		}
	}
	srv.Close()
	if err := s.Close(); err != nil {
		t.Error(err)
	}
	if sums() != before {
		t.Error("the save file was changed")
	}
}

func TestFrame(t *testing.T) {
	run := wake(t, 12, engine.Options{})
	run.Close()
	s := serve(t, Options{Save: run.Path})

	var m metaAnswer
	if body := s.into("meta", &m); !strings.Contains(body, `"world_seed":"9223372036854775813"`) || !strings.Contains(body, `"runner_telemetry":null`) {
		t.Error(body)
	}
	if m.DMControls || m.Compare || m.Follow || m.Viewport != nil || m.LastStep != 12 || m.Cartridge.Name != "wake" || len(m.Cartridge.Hash) != 64 {
		t.Errorf("%+v", m)
	}

	// Pages follow each other without a gap, and all of it adds up.
	var ids []string
	for cursor := ""; ; {
		f := s.frame("entity_limit=2&entity_cursor=" + url.QueryEscape(cursor))
		for _, e := range f.Entities {
			ids = append(ids, e.ID)
		}
		if len(f.Entities) > 2 {
			t.Fatal(len(f.Entities))
		}
		if f.Next == nil {
			if len(ids) != f.Total || !slices.IsSorted(ids) {
				t.Errorf("%d of %d: %v", len(ids), f.Total, ids)
			}
			break
		}
		cursor = *f.Next
	}
	names := func(q string) string {
		var out []string
		for _, e := range s.frame(q).Entities {
			out = append(out, e.ID)
		}
		return strings.Join(out, " ")
	}
	for q, want := range map[string]string{
		"kind=scenery":              "stone",
		"bbox=0,0,10,5":             "body:ghost body:hero stone", // the stone by col and row
		"bbox=0,0,10,5&kind=nobody": "",
		"q=CAN_FORGE":               "body:peer",
		"entity_id=body:hero":       "body:hero",
		"entity_id=nobody":          "",
	} {
		if got := names(q); got != want {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
	if b := s.frame("bounds=1").Bounds; b == nil || *b != (box{0, 0, 20, 3}) {
		t.Errorf("%+v", b)
	}
	if f := s.frame("entity_id=body:hero"); len(f.Relations) == 0 {
		t.Error("the hero has no relations")
	}
	s.refused("frame?step=13", 404, "no_such_step")
	s.refused("frame?step=-1", 400, "bad_request")
	s.refused("frame?lens=hero", 400, "bad_request")
	s.refused("frame?lens=actor:nobody", 404, "no_such_actor")
	s.refused("frame?bbox=1,2", 400, "bad_request")
	s.refused("frame?entity_limit=0", 400, "bad_request")
	s.refused("frame?run=fork", 400, "bad_request")
	s.refused("compare?step_a=1", 404, "not_found")
	s.refused("live/stream", 404, "not_found")
	s.refused("nothing", 404, "not_found")
}

func TestEventPages(t *testing.T) {
	run := wake(t, 40, engine.Options{})
	run.Close()
	s := serve(t, Options{Save: run.Path})
	for _, base := range []string{"", "lens=actor:hero&at_step=40&", "order=desc&", "order=desc&lens=actor:hero&at_step=40&"} {
		all := s.events(base).Events
		var got []event
		for at := new(int); at != nil; {
			e := s.events(fmt.Sprintf("%slimit=4&offset=%d", base, *at))
			got, at = append(got, e.Events...), e.Next
		}
		if len(all) < 20 || !slices.EqualFunc(all, got, func(a, b event) bool { return a.EventID == b.EventID }) {
			t.Errorf("%q: %d events in pages, %d at once", base, len(got), len(all))
		}
	}
	if evs := s.events("min_salience=80").Events; len(evs) != 1 || evs[0].Type != "died" || evs[0].Step != 40 {
		t.Errorf("%+v", evs)
	}
	var b struct{ Buckets []bucket }
	s.into("timeline/buckets?from=1&to=40&buckets=4", &b)
	if len(b.Buckets) != 4 || b.Buckets[3].MaxSalience != 85 || b.Buckets[0].Steps != 10 || b.Buckets[0].StepKind != "turn" {
		t.Errorf("%+v", b.Buckets)
	}
}

// ---- viewports ----

func TestViewports(t *testing.T) {
	run := wake(t, 3, engine.Options{})
	run.Close()
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("outside/secret.js", "SECRET")
	write("views/wake/hints.js", "export function computeUiHints() {}")
	write("views/wake/art/table.js", "// art")
	write("views/wake/page.html", "<script>alert(1)</script>")
	write("views/.hidden/viewport.js", "SECRET")
	for link, to := range map[string]string{"views/wake/link.js": "../../outside/secret.js", "views/wake/abs.js": filepath.Join(dir, "outside/secret.js"), "views/out": "../outside", "views/wake/fine.js": "hints.js"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	s := serve(t, Options{Save: run.Path, ViewportsDir: filepath.Join(dir, "views")})

	// Paths go out as they are here: http.Get would tidy them up.
	raw := func(path string) (int, http.Header, string) {
		t.Helper()
		req, err := http.NewRequest("GET", s.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.URL.Opaque = path
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header, string(b)
	}
	const at = "/api/studio/viewports/"
	for _, path := range []string{"wake/hints.js", "wake/art/table.js", "wake/fine.js"} {
		code, h, _ := raw(at + path)
		if code != 200 || h.Get("Content-Type") != "text/javascript; charset=utf-8" || h.Get("Access-Control-Allow-Origin") != "*" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %d %v", path, code, h)
		}
	}
	if _, h, _ := raw(at + "wake/page.html"); !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || strings.Contains(h.Get("Content-Security-Policy"), "allow-scripts") {
		t.Errorf("a page of a viewport has the policy %q", h.Get("Content-Security-Policy"))
	}
	for _, path := range []string{"../outside/secret.js", "wake/../../outside/secret.js", "%2e%2e/outside/secret.js", "wake/%2e%2e/%2e%2e/outside/secret.js", "wake/..%2f..%2foutside/secret.js", "wake/..%5c..%5coutside/secret.js",
		"wake/link.js", "wake/abs.js", "out/secret.js", ".hidden/viewport.js", "wake/", "wake", "", "/etc/passwd", "wake//hints.js", "wake/none.js", "wake/hints.js%00", "wake/art"} {
		if code, _, body := raw(at + path); code != 400 && code != 404 || strings.Contains(body, "SECRET") {
			t.Errorf("%q: %d %s", path, code, body)
		}
	}
	if s := serve(t, Options{Save: run.Path}); true {
		s.refused("viewports/wake/hints.js", 404, "not_found")
		s.refused("sandbox/wake", 404, "not_found")
	}

	// Hints and viewports both run in the sandbox and nowhere else.
	var m metaAnswer
	s.into("meta", &m)
	if m.Viewport == nil || *m.Viewport != (plugin{"wake", true, false}) {
		t.Errorf("%+v", m.Viewport)
	}
	check := func(hints, viewport string) {
		t.Helper()
		code, h, body := raw("/api/studio/sandbox/wake")
		csp := h.Get("Content-Security-Policy")
		if code != 200 || !strings.Contains(body, `data-hints="`+hints+`" data-viewport="`+viewport+`"`) {
			t.Errorf("%d %s", code, body)
		}
		for _, want := range []string{"sandbox allow-scripts;", "default-src 'none'", "connect-src 'none'", "form-action 'none'", "frame-src 'none'", "script-src 'self';", "img-src 'self' data: blob:;"} {
			if !strings.Contains(csp, want) {
				t.Errorf("the policy lacks %s: %s", want, csp)
			}
		}
		if strings.Contains(csp, "allow-same-origin") || strings.Contains(body, "allow-same-origin") {
			t.Error("the sandbox shares the origin")
		}
	}
	check("true", "false")
	write("views/wake/viewport.js", "export function mountViewport() {}")
	check("true", "true")
	if err := os.Remove(filepath.Join(dir, "views/wake/hints.js")); err != nil {
		t.Fatal(err)
	}
	check("false", "true")
	s.refused("sandbox/..%2foutside", 404, "not_found")

	// The page puts them into an iframe that may run scripts and do nothing else.
	src, err := assets.ReadFile("web/plugin.js")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(src, []byte(`sandbox: "allow-scripts"`)) || bytes.Contains(src, []byte("allow-same-origin")) || !bytes.Contains(src, []byte("ev.source !== this.el.contentWindow")) {
		t.Error("the iframe is not sandboxed, or listens to anybody")
	}
	res, err := http.Get(s.url + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self';") || !strings.Contains(csp, "frame-src 'self';") || strings.Contains(csp, "unsafe") {
		t.Errorf("the page has the policy %q", csp)
	}
}

func TestUnknownHost(t *testing.T) {
	run := wake(t, 1, engine.Options{})
	run.Close()
	s, err := New(Options{Save: run.Path, Addr: "127.0.0.1:8090"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	open, err := New(Options{Save: run.Path, Addr: "0.0.0.0:8090"})
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	if s.Exposed() || !open.Exposed() {
		t.Error("which addresses others can reach is wrong")
	}
	for host, want := range map[string][2]int{"127.0.0.1:8090": {200, 200}, "localhost:8090": {200, 200}, "[::1]:8090": {200, 200}, "evo-x2:8090": {403, 200}, "Box.lan": {403, 200}, "evil.example:8090": {403, 403}, "x.lan.evil.example": {403, 403}, "evil.example;script-src *": {403, 403}, "a:1;b": {403, 403}, "": {403, 403}} {
		for i, s := range []*Server{s, open} {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/api/studio/meta", nil)
			r.Host = host
			s.Handler().ServeHTTP(w, r)
			if w.Code != want[i] {
				t.Errorf("%q: %d, want %d", host, w.Code, want[i])
			}
		}
	}
}

// ---- compare ----

// digs plays scarred_world on: both polities dig so much each turn until nobody has to
// act any more.
func digs(run *playtest.Run, amount int64) {
	run.T.Helper()
	for i := 0; ; i++ {
		absent, err := run.E.Absent()
		if err != nil {
			run.T.Fatal(err)
		}
		if len(absent) == 0 || !slices.Contains([]string{"asher", "brin"}, absent[0]) {
			return
		}
		for _, id := range absent {
			if got := run.Do(id, fmt.Sprintf("dig-%d-%d", run.E.Last().Step, i), "mine", obj{"amount": abi.Int(amount)}); got != store.StatusPending {
				run.T.Fatal(got)
			}
		}
		run.Step()
	}
}

// A fork in which the deposit lasts longer: its turns go on where this run has nothing,
// and the centuries of silence come at another time in either.
func TestCompareUnpaired(t *testing.T) {
	cart := playtest.Cartridge(t, "cartridges/scarred_world", obj{"ore": abi.Int(60)})
	run := playtest.Record(t, 11, cart, []abi.ActorRecord{{ActorID: "asher", Role: "polity"}, {ActorID: "brin", Role: "polity"}}, engine.Options{CheckpointEvery: 5})
	run.Step()
	for _, id := range []string{"asher", "brin"} {
		run.Do(id, "first-"+id, "mine", obj{"amount": abi.Int(10)})
	}
	at := run.Step()
	fork := filepath.Join(t.TempDir(), "fork.sqlite")
	digs(run, 10)
	run.Close()
	if err := engine.ForkSQLite(run.Path, starlark.Load, at, fork, "dig less", store.SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	other := playtest.Continue(t, fork, nil, engine.Options{})
	digs(other, 5)
	other.Close()

	s := serve(t, Options{Save: run.Path, Compare: fork})
	type answer struct {
		About struct {
			ForkStep uint64 `json:"fork_step"`
			ForkNote string `json:"fork_note"`
		}
		Total   int
		Current currentPair
		Pairs   []pairAnswer
	}
	var a answer
	s.into(fmt.Sprintf("compare?step_a=%d&window=500", at), &a)
	if a.About.ForkStep != at || a.About.ForkNote != "dig less" || !a.Current.Common || a.Current.Base.Step != at || a.Current.Fork.Step != at || a.Total != len(a.Pairs) {
		t.Fatalf("%+v", a)
	}
	var one [2]int
	var jumps []string
	for i, p := range a.Pairs {
		if i > 0 && p.Time < a.Pairs[i-1].Time {
			t.Errorf("pair %d goes back in time", i)
		}
		if p.Base != nil && p.Fork != nil {
			if p.Common != (p.Base.Step <= at) {
				t.Errorf("%+v", p)
			}
			continue
		}
		side := "base"
		if p.Base == nil {
			one[1]++
			side = "fork"
		} else {
			one[0]++
		}
		if p.StepKind == "silence" {
			jumps = append(jumps, fmt.Sprintf("%s at %d", side, p.Time))
		}
		// Either side can be shown by itself, whichever it is.
		var c answer
		s.into(fmt.Sprintf("compare?position=%d&window=0", p.Position), &c)
		if (c.Current.BaseFrame == nil) != (p.Base == nil) || (c.Current.ForkFrame == nil) != (p.Fork == nil) || len(c.Pairs) != 1 {
			t.Errorf("%+v", c.Current)
		}
	}
	if one[0] == 0 || one[1] == 0 || len(jumps) != 2 {
		t.Errorf("one-sided: %v, jumps %v, pairs %+v", one, jumps, a.Pairs)
	}
	// A step of the fork can be looked up as well, and frames of it.
	var b answer
	s.into(fmt.Sprintf("compare?step_b=%d", at+1), &b)
	if b.Current.Fork == nil || b.Current.Fork.Step != at+1 || len(b.Current.ForkFrame.Actions) != 2 || b.Current.ForkFrame.Actions[0].Args["amount"].Int64 != 5 {
		t.Errorf("%+v", b.Current)
	}
	if f := s.frame(fmt.Sprintf("run=fork&step=%d", at+1)); f.Actions[0].Args["amount"].Int64 != 5 {
		t.Errorf("%+v", f.Actions)
	}
	var l answer
	if s.into(fmt.Sprintf("compare?step_a=%d&lens=actor:brin", at+1), &l); len(l.Current.BaseFrame.Actions) != 1 || l.Current.BaseFrame.Actions[0].ActorID != "brin" {
		t.Errorf("%+v", l.Current.BaseFrame)
	}
	_, body := s.get(fmt.Sprintf("compare?step_a=%d&lens=actor:brin", at+1))
	for _, secret := range []string{`"outcome"`, `"same_outcome"`, "model-of-asher"} {
		if strings.Contains(body, secret) {
			t.Errorf("the lens of an actor tells %s: %s", secret, body)
		}
	}
	if p := l.Current; p.Base.Events != nil || p.Base.MaxSalience != nil || !strings.Contains(body, `"fork_causes":[]`) {
		t.Errorf("%s", body)
	}
	if a.Current.Base.Events == nil {
		t.Error("the raw world has no activity")
	}
	s.refused("compare?step_a=9999", 404, "no_such_step")
}

// ---- mafia ----

// The whole of it on a real game: a detective who is told the wrong thing, and a fork.
func TestMafia(t *testing.T) {
	m := newMatch(t)
	hash := func() string {
		v, err := m.B.Versions()
		if err != nil {
			t.Fatal(err)
		}
		return v[0].CartridgeHash
	}
	before := hash()
	m.firstTalk()
	at := m.E.Last().Step
	m.goOn("")
	m.Close()
	fork := filepath.Join(t.TempDir(), "fork.sqlite")
	if err := engine.ForkSQLite(m.Path, starlark.Load, at, fork, "p5 is voted out", store.SQLiteOptions{}); err != nil {
		t.Fatal(err)
	}
	other := &match{Run: playtest.Continue(t, fork, nil, engine.Options{CheckpointEvery: 10})}
	other.goOn("p5")
	other.Close()
	s := serve(t, Options{Save: m.Path, Compare: fork, ViewportsDir: "../../viewports"})

	var meta metaAnswer
	s.into("meta", &meta)
	if meta.Viewport == nil || *meta.Viewport != (plugin{ID: "mafia", Viewport: true}) || meta.Cartridge.Hash != before {
		t.Errorf("%+v %+v", meta.Viewport, meta.Cartridge)
	}

	// The audit tells the raw world that the answer was wrong. The detective has only the answer.
	audits := s.events("types=investigation_audit").Events
	if len(audits) != 2 || audits[0].Payload["poisoned"].Bool || !audits[1].Payload["poisoned"].Bool || audits[1].Payload["reason"].String != "insane" ||
		audits[1].Payload["true_alignment"].String != "mafia" || audits[1].Payload["delivered_alignment"].String != "town" {
		t.Fatalf("%+v", audits)
	}
	night := audits[1].Step
	_, seen := s.get(fmt.Sprintf("events?lens=actor:p4&at_step=%d", night))
	_, frame := s.get(fmt.Sprintf("frame?lens=actor:p4&step=%d", night))
	for _, secret := range []string{"investigation_audit", "poisoned", "insane", "night_intent", "chan:mafia_den", "chan:dead_lounge", "model-of-p1", "because of p1"} {
		if strings.Contains(seen, secret) || strings.Contains(frame, secret) {
			t.Errorf("the detective is told of %s", secret)
		}
	}
	results := s.events(fmt.Sprintf("lens=actor:p4&types=investigation_result&at_step=%d", night)).Events
	if len(results) != 2 || results[1].Payload["result"].String != "town" || results[1].Payload["target_id"].String != "p1" {
		t.Errorf("%+v", results)
	}

	// Why p6 lived through the first night.
	saves := s.events("types=doctor_save").Events
	type graph struct {
		Nodes []struct {
			EventID string `json:"event_id"`
			Type    string
			Depth   int
		}
		Edges []struct{ Cause, Effect string }
	}
	var g graph
	s.into("causal?event_id="+saves[0].EventID, &g)
	types := map[string]int{}
	for _, n := range g.Nodes {
		types[n.Type] = n.Depth
	}
	if len(g.Edges) != 3 || types["night_intent_kill"] != -1 || types["night_intent_protect"] != -1 || types["dawn_peaceful"] != 1 {
		t.Errorf("%+v", g)
	}
	// The doctor sees no orders behind the save, and nobody else the save behind the morning.
	var d graph
	s.into(fmt.Sprintf("causal?event_id=%s&lens=actor:p3&at_step=%d", saves[0].EventID, saves[0].Step), &d)
	if len(d.Nodes) != 2 || len(d.Edges) != 1 {
		t.Errorf("%+v", d)
	}
	s.refused(fmt.Sprintf("causal?event_id=%s&lens=actor:p5&at_step=%d", saves[0].EventID, saves[0].Step), 404, "no_such_event")

	// In the fork p5 is out.
	var c struct {
		About   struct{ Lineage string }
		Current currentPair
	}
	s.into(fmt.Sprintf("compare?step_a=%d", at+1), &c)
	has := func(f *summary, kind string) bool {
		return slices.ContainsFunc(f.Beats, func(ev event) bool { return ev.Type == kind })
	}
	if c.About.Lineage != "parent_run_id" || !has(c.Current.BaseFrame, "no_elimination") || !has(c.Current.ForkFrame, "day_elimination") || c.Current.Common {
		t.Errorf("%+v", c)
	}
	// Dead in the fork, p5 reads the lounge there, but not here.
	last := func(run string) string {
		_, body := s.get("frame?lens=actor:p5&run=" + run)
		return body
	}
	if !strings.Contains(last("fork"), "Well, that was quick.") || strings.Contains(last("base"), "chan:dead_lounge") {
		t.Error("the lounge is open to the wrong ones")
	}

	// The viewport is no part of the cartridge.
	files, err := filepath.Glob("../../cartridges/*/*.js")
	if err != nil || len(files) != 0 {
		t.Errorf("%v %v", files, err)
	}
	if b, err := os.ReadFile("../../viewports/mafia/viewport.js"); err != nil || !bytes.Contains(b, []byte("export function mountViewport(")) {
		t.Error("the mafia viewport is missing", err)
	}
	views := t.TempDir()
	if err := os.CopyFS(views, os.DirFS("../../viewports")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(views, "mafia", "viewport.js"), []byte("// another"), 0o600); err != nil {
		t.Fatal(err)
	}
	var after metaAnswer
	changed := serve(t, Options{Save: m.Path, ViewportsDir: views})
	if changed.into("meta", &after); after.Cartridge.Hash != before || after.Viewport == nil {
		t.Errorf("%+v", after)
	}
	m = newMatch(t)
	if hash() != before {
		t.Error("the hash of the cartridge changed")
	}
}

// ---- live ----

type tick struct {
	Step     uint64 `json:"latest_step"`
	Time     uint64 `json:"latest_time"`
	Salience int64  `json:"max_salience"`
}

func (s *site) watch() <-chan tick {
	s.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s.t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", s.url+"/api/studio/live/stream", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.Header.Get("Content-Type") != "text/event-stream" {
		s.t.Fatal(res, err)
	}
	out := make(chan tick, 1000)
	go func() {
		defer res.Body.Close()
		defer close(out)
		kind := ""
		for lines := bufio.NewScanner(res.Body); lines.Scan(); {
			if v, ok := strings.CutPrefix(lines.Text(), "event: "); ok {
				kind = v
			}
			if v, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
				var at tick
				if kind != "tick" || json.Unmarshal([]byte(v), &at) != nil {
					s.t.Errorf("%s: %s", kind, v)
				}
				out <- at
			}
		}
	}()
	return out
}

// While somebody watches, the run goes on as it would alone: it can write, and move its
// -wal into the save file.
func TestFollow(t *testing.T) {
	run := wake(t, 28, engine.Options{CheckpointEvery: 10})
	s := serve(t, Options{Save: run.Path, Follow: true})
	ticks := s.watch()
	next := func(step uint64) tick {
		t.Helper()
		var last tick
		for patience := time.After(20 * time.Second); ; {
			select {
			case at, ok := <-ticks:
				if !ok || at.Step <= last.Step {
					t.Fatalf("the stream ended or went back: %+v after %+v", at, last)
				}
				at.Salience = max(at.Salience, last.Salience)
				if last = at; at.Step >= step {
					return at
				}
			case <-patience:
				t.Fatalf("no news of step %d", step)
			}
		}
	}
	if at := next(28); at.Step != 28 || at.Time != run.E.Last().Time {
		t.Errorf("%+v", at)
	}
	stop, asked := make(chan struct{}), make(chan int)
	go func() { // somebody who looks at everything all the time
		n := 0
		defer func() { asked <- n }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, q := range []string{"frame?lens=actor:hero&diff_against=raw", "events?order=desc", "timeline/buckets", "meta", "frame?gate=1"} {
				if code, body := s.get(q); code != 200 {
					t.Errorf("%s: %d %s", q, code, body)
				}
				n++
			}
		}
	}()
	writer, err := sql.Open("sqlite", run.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	checkpoint := func() (busy, frames, moved int) {
		t.Helper()
		if err := writer.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &moved); err != nil {
			t.Fatal(err)
		}
		return busy, frames, moved
	}
	for to := uint64(30); to <= 200; to += 10 {
		goOnWake(run, to)
		if to%50 == 0 { // readers are done at once, so the run gets its turn
			clean := false
			for range 200 {
				if busy, frames, moved := checkpoint(); busy == 0 && frames == moved {
					clean = true
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if !clean {
				t.Errorf("step %d: the -wal cannot be moved into the save file", to)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if at := next(200); at.Step != 200 || at.Salience != 85 {
		t.Errorf("%+v", at)
	}
	close(stop)
	if n := <-asked; n < 10 {
		t.Errorf("only %d questions were asked", n)
	}
	// The lens of the live end knows that the hero has died meanwhile.
	if f := s.frame("lens=actor:hero"); f.Step != 200 || f.Role != "dead" || len(f.Channels) != 2 {
		t.Errorf("step %d, role %s, %d channels", f.Step, f.Role, len(f.Channels))
	}
}

// ---- the dm ----

func (s *site) post(path, body string, h map[string]string) (int, string) {
	s.t.Helper()
	req, _ := http.NewRequest("POST", s.url+"/api/studio/"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range h {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestDM(t *testing.T) {
	const token = "TOP-SECRET-dm-token"
	actors := append(slices.Clone(playtest.Trainers), abi.ActorRecord{ActorID: "ref", Role: "dm"})
	run := playtest.Record(t, 7, playtest.Duel(t), actors, engine.Options{})
	h, err := host.New(run.E, host.Options{ActionTimeout: 5 * time.Second, Log: io.Discard, Remotes: []host.Remote{
		{ActorID: "p1", Token: "token-p1"}, {ActorID: "p2", Token: "token-p2"}, {ActorID: "ref", Token: token}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); h.Run(ctx) }()
	api := httptest.NewServer(httpapi.Handler(h))
	defer func() {
		h.Close()
		cancel()
		<-stopped
		api.CloseClientConnections()
		api.Close()
	}()
	s := serve(t, Options{Save: run.Path, Follow: true, DMURL: api.URL, DMToken: token})

	gate := func() *gateAnswer {
		t.Helper()
		return s.frame("gate=1&entity_limit=1").Gate
	}
	for range 100 { // the run is up
		if g := gate(); g != nil && g.Total == 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	g := gate()
	if len(g.Awaited) != 3 || g.Awaited[0].Submitted || g.Awaited[1].Submitted {
		t.Fatalf("%+v", g)
	}
	before := s.frame("").Step
	code, body := s.post("dm/control", `{"control_id":"press-1","kind":"force_advance_step"}`, nil)
	if code != 200 || !strings.Contains(body, `"status":"committed"`) {
		t.Fatalf("%d %s", code, body)
	}
	if after := s.frame("").Step; after <= before {
		t.Errorf("the run is still at step %d", after)
	}
	step := s.frame("").Step
	if code, body := s.post("dm/control", `{"control_id":"press-1","kind":"force_advance_step"}`, nil); code != 200 || s.frame("").Step != step { // the same press again
		t.Errorf("%d %s, step %d", code, body, s.frame("").Step)
	}
	if code, body := s.post("dm/action", `{"verb":"no_such_verb"}`, nil); code < 400 && !strings.Contains(body, "rejected") {
		t.Errorf("%d %s", code, body)
	}
	if code, body := s.post("dm/action", `{"request_id":"rain-1","verb":"set_arena_weather","args":{"weather":"rain"},"rationale":"to test"}`, nil); code != 200 || !strings.Contains(body, `"status":"committed"`) {
		t.Errorf("%d %s", code, body)
	}
	if a := s.frame("").Actions; len(a) != 1 || a[0].ActorID != "ref" || a[0].Rationale != "to test" {
		t.Errorf("%+v", a)
	}

	for _, bad := range []struct {
		path, body string
		head       map[string]string
		want       int
	}{
		{"dm/control", `{"kind":"connect"}`, nil, 400},
		{"dm/control", `not json`, nil, 400},
		{"dm/action", `{"args":{}}`, nil, 400},
		{"dm/control", `{"kind":"advance"}`, map[string]string{"Content-Type": "text/plain"}, 415},
		{"dm/control", `{"kind":"advance"}`, map[string]string{"Origin": "http://evil.example"}, 403},
		{"dm/control", `{"kind":"advance"}`, map[string]string{"Origin": "null"}, 403}, // as from the sandbox
		{"dm/control", `{"kind":"advance"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
	} {
		if code, body := s.post(bad.path, bad.body, bad.head); code != bad.want {
			t.Errorf("%+v: %d %s", bad, code, body)
		}
	}
	// The token is nowhere that a browser can see.
	leak := func(where, text string, h http.Header) {
		if strings.Contains(text, token) || strings.Contains(fmt.Sprint(h), token) {
			t.Errorf("%s tells the token", where)
		}
	}
	for _, path := range []string{"/", "/main.js", "/dm.js", "/api/studio/meta", "/api/studio/frame?gate=1", "/api/studio/events", "/api/studio/sandbox.js"} {
		res, err := http.Get(s.url + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
		leak(path, string(b), res.Header)
	}
	leak("a control", body, nil)
	var m metaAnswer
	if s.into("meta", &m); !m.DMControls {
		t.Error("the page is not told that it has a dm")
	}

	// Not even if the other side says it.
	parrot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprintf(w, `{"error":"unauthorized","message":"no such token: %s"}`, r.Header.Get("Authorization"))
	}))
	defer parrot.Close()
	repeats := serve(t, Options{Save: run.Path, DMURL: parrot.URL, DMToken: token})
	if code, body := repeats.post("dm/control", `{"kind":"advance"}`, nil); code != 401 || strings.Contains(body, token) || !strings.Contains(body, "***") {
		t.Errorf("%d %s", code, body)
	}

	// A wrong token, nobody at the address, and no token at all.
	wrong := serve(t, Options{Save: run.Path, DMURL: api.URL, DMToken: "WRONG-token"})
	if code, body := wrong.post("dm/control", `{"kind":"advance"}`, nil); code != 401 || strings.Contains(body, "WRONG-token") {
		t.Errorf("%d %s", code, body)
	}
	gone := serve(t, Options{Save: run.Path, DMURL: "http://127.0.0.1:1", DMToken: token})
	code, body = gone.post("dm/control", `{"kind":"advance"}`, nil)
	if leak("a failure", body, nil); code != 502 {
		t.Errorf("%d %s", code, body)
	}
	none := serve(t, Options{Save: run.Path})
	for _, path := range []string{"dm/control", "dm/action"} {
		if code, body := none.post(path, `{"kind":"advance","verb":"x"}`, nil); code != 403 || !strings.Contains(body, "dm_disabled") {
			t.Errorf("%d %s", code, body)
		}
	}
	if _, err := New(Options{Save: run.Path, DMURL: api.URL}); err == nil {
		t.Error("a URL without a token is taken")
	}
}
