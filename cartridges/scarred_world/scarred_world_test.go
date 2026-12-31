// Package scarred_world_test plays the whole story of the scarred_world
// cartridge, with its last actor joining over the network.
package scarred_world_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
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
	"github.com/Zbot21/AGE/pkg/transport/mcp"
)

type obj = map[string]abi.Value

var founders = []abi.ActorRecord{{ActorID: "asher", Role: "polity"}, {ActorID: "brin", Role: "polity"}}

func start(t *testing.T, db string, ore int64) (*engine.Engine, *store.SQLite) {
	t.Helper()
	cart, err := starlark.LoadDir(".", obj{"ore": abi.Int(ore)})
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.CreateSQLite(db, store.Meta{WorldSeed: 11}, store.SQLiteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	e, err := engine.New(b, cart, founders, engine.Options{CheckpointEvery: 3})
	if err != nil {
		t.Fatal(err)
	}
	return e, b
}

func verify(t *testing.T, b store.Backend) {
	t.Helper()
	if _, err := engine.Verify(b, starlark.Load, engine.VerifyOptions{StarlarkVersion: starlark.Version}); err != nil {
		t.Error(err)
	}
}

// chronicle returns every event of the run by type, oldest first.
func chronicle(t *testing.T, b *store.SQLite) map[string][]store.EventRow {
	t.Helper()
	last, err := b.LastStep()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]store.EventRow{}
	for s := range last.Step + 1 {
		rows, err := b.Events(s, s)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			out[r.Event.Type] = append(out[r.Event.Type], r)
		}
	}
	return out
}

func entity(v abi.StateSnapshot, id string) obj {
	i := slices.IndexFunc(v.Entities, func(e abi.Entity) bool { return e.ID == id })
	if i < 0 {
		return nil
	}
	return v.Entities[i].Props
}

func TestRiseFallAndSuccession(t *testing.T) {
	e, b := start(t, filepath.Join(t.TempDir(), "world.db"), 47)
	tokens := make(chan host.Credential, 10)
	var log bytes.Buffer
	h, err := host.New(e, host.Options{ActionTimeout: 20 * time.Second, Log: &log, OnToken: func(c host.Credential) { tokens <- c },
		Remotes: []host.Remote{{ActorID: "asher", Token: "token-asher"}, {ActorID: "brin", Token: "token-brin"}}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := mcp.New(h, mcp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	web, tools := httptest.NewServer(httpapi.Handler(h)), httptest.NewServer(m.Handler())
	defer web.Close()
	defer tools.Close()
	defer h.Close()
	for _, a := range founders {
		if _, err := e.Connect(a.ActorID, "token", ""); err != nil {
			t.Fatal(err)
		}
	}
	type ending struct {
		rep engine.StepReport
		err error
	}
	ended := make(chan ending, 1)
	go func() {
		rep, err := h.Run(context.Background())
		ended <- ending{rep, err}
	}()
	asher := &playtest.HTTP{T: t, URL: web.URL, Token: "token-asher"}
	brin := playtest.Connect(t, playtest.Streamable(tools.URL, "token-brin"), false)
	streams := asher.Events()

	// The rise: both dig at once and neither is in the other's way.
	turn := func(id string, a, b func(id string, basis uint64) playtest.Reply) (playtest.Reply, playtest.Reply) {
		t.Helper()
		basis := e.Last().Step
		first := make(chan playtest.Reply, 1)
		go func() { first <- a(id, basis) }()
		second := b(id, basis)
		got := <-first
		if got.Status != "committed" || second.Status != "committed" {
			t.Fatalf("%s: %s\n%s", id, got.Raw, second.Raw)
		}
		return got, second
	}
	act := func(p playtest.Actor, verb string, args map[string]any) func(string, uint64) playtest.Reply {
		return func(id string, basis uint64) playtest.Reply { return p.Act(id, basis, verb, args) }
	}
	mine := func(p playtest.Actor, n int) func(string, uint64) playtest.Reply {
		return act(p, "mine", map[string]any{"amount": n})
	}
	turn("t1", mine(asher, 10), mine(brin, 8))
	turn("t2", mine(asher, 10), mine(brin, 1))
	turn("t3", act(asher, "grow", nil), mine(brin, 1))
	if got := entity(asher.State(), "deposit")["ore"].Int64; got != 17 {
		t.Fatalf("%d ore left, want 17", got)
	}
	if v := brin.State(); entity(v, "polity_asher")["size"].Int64 != 2 || entity(v, "polity_brin")["ore"].Int64 != 10 {
		t.Errorf("brin sees %+v", v.Entities)
	} else if _, leaked := entity(v, "polity_asher")["ore"]; leaked {
		t.Error("brin sees asher's ore")
	}
	if got := entity(asher.State(), "polity_asher")["ore"].Int64; got != 5 {
		t.Errorf("asher has %d ore after growing, want 5", got)
	}

	// 17 left, 27 asked: each gets the same share of what they asked for.
	turn("t4", mine(asher, 17), mine(brin, 10))

	// Nobody is left to act, so 200 years pass at once, and the successor gets a token.
	var heir host.Credential
	select {
	case heir = <-tokens:
	case <-time.After(20 * time.Second):
		t.Fatalf("no token for the successor; last step %+v, %v", e.Last(), e.Err())
	}
	if heir.ActorID != "heir_2" || heir.Role != "successor" || len(heir.Token) < 20 {
		t.Errorf("credential %+v", heir)
	}
	jump := e.Last()
	if jump.Time != 204 || jump.StepKind != "silence" {
		t.Errorf("the last step is %+v, want a jump to 204", jump)
	}
	if on := e.Connected(); slices.Contains(on, "heir_2") {
		t.Errorf("connected before the successor came: %v", on)
	}

	// The founders are gone, and with them their access.
	if status, _ := asher.Do("GET", "/v1/view/state", nil); status != 401 {
		t.Errorf("a retired actor got status %d", status)
	}
	if _, err := brin.Read(host.URIState); err == nil {
		t.Error("a retired actor can still read over MCP")
	}
	deadline := time.After(20 * time.Second)
	for open := true; open; {
		select {
		case _, open = <-streams:
		case <-deadline:
			t.Fatal("the event stream of a retired actor stays open")
		}
	}

	// The world waits for its successor to attach, over MCP and HTTP alike.
	if e.Last().Step != jump.Step {
		t.Errorf("the world went on to %+v without its successor", e.Last())
	}
	digger := playtest.Connect(t, playtest.Streamable(tools.URL, heir.Token), false)
	got := digger.Call("wait_for_turn", map[string]any{"since_step": jump.Step})
	if got.Status != "ready" || !strings.Contains(got.Raw, `"affordances":[{"verb":"excavate"}]`) || !slices.Contains(e.Connected(), "heir_2") {
		t.Fatalf("after attaching: %s", got.Raw)
	}
	page := &playtest.HTTP{T: t, URL: web.URL, Token: heir.Token}
	if v := page.State(); entity(v, "world")["era"].String != "after" || entity(v, "ruin_1") == nil {
		t.Errorf("the successor sees %+v", v.Entities)
	}
	for i, p := range []playtest.Actor{digger, page, digger} {
		if got := p.Act(string(rune('a'+i)), e.Last().Step, "excavate", nil); got.Status != "committed" {
			t.Fatal(got.Raw)
		}
	}
	select {
	case end := <-ended:
		if end.err != nil || end.rep.EndReason != "the successors know what happened here" {
			t.Fatalf("%+v, %v", end.rep, end.err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the run does not end")
	}
	if err := e.Flush(); err != nil {
		t.Fatal(err)
	}

	// Every link from the fight over the ore to the relics is in the chronicle.
	evs := chronicle(t, b)
	dug, rationed, collapse := evs["dug"], evs["rationed"], evs["collapse"]
	if len(rationed) != 1 || len(collapse) != 1 || len(evs["relic_found"]) != 3 {
		t.Fatalf("events %+v", evs)
	}
	if want := []string{dug[len(dug)-2].Event.EventID, dug[len(dug)-1].Event.EventID}; !slices.Equal(rationed[0].Event.CausedBy, want) {
		t.Errorf("rationed was caused by %v, want %v", rationed[0].Event.CausedBy, want)
	}
	// floor(17*17/27) = 10, floor(10*17/27) = 6, and the odd one to whoever was first
	shares := rationed[0].Event.Payload["shares"].Map
	if a, b := shares["polity_asher"].Int64, shares["polity_brin"].Int64; a+b != 17 || a < 10 || a > 11 {
		t.Errorf("shares %d and %d of 17", a, b)
	}
	if c := collapse[0].Event; c.Salience != 100 {
		t.Errorf("collapse %+v", c)
	}
	for _, kind := range []string{"ruin_formed", "successor_arose", "resettled", "relic_found"} {
		for _, r := range evs[kind] {
			if !slices.Equal(r.Event.CausedBy, []string{collapse[0].Event.EventID}) {
				t.Errorf("%s was caused by %v, want the collapse %s", kind, r.Event.CausedBy, collapse[0].Event.EventID)
			}
			if gap := r.Time - collapse[0].Time; gap < 200 {
				t.Errorf("%s came %d after the collapse", kind, gap)
			}
		}
	}

	rows, err := b.ConnectionInputs()
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, r := range rows {
		seen = append(seen, r.Verb+" "+r.ActorID)
		if blob, _ := json.Marshal(r); strings.Contains(string(blob), heir.Token) {
			t.Error("the token is in the save file")
		}
	}
	if got := strings.Join(seen, ", "); got != "connect asher, connect brin, disconnect asher, disconnect brin, connect heir_2" {
		t.Errorf("connections: %s", got)
	}
	verify(t, b)
	if log.Len() > 0 {
		t.Errorf("logged %s", log.String())
	}
}

// Without anybody at the network, bots play until the world waits for its heir,
// and no run is like another in how it is shared, only in that all is used up.
func TestBotsUseUpEverything(t *testing.T) {
	for _, ore := range []int64{1, 7, 120, 1000} {
		e, b := start(t, filepath.Join(t.TempDir(), "world.db"), ore)
		h, err := host.New(e, host.Options{Bots: map[string]string{"asher": "digger", "brin": "digger"}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
		go func() {
			for ctx.Err() == nil && e.Last().StepKind != "silence" && e.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			stop()
		}()
		if _, err := h.Run(ctx); err != context.Canceled {
			t.Fatal(err)
		}
		h.Close()
		evs := chronicle(t, b)
		dug := int64(0)
		rationed := map[uint64]bool{}
		for _, r := range evs["rationed"] {
			rationed[r.Step] = true
			for _, n := range r.Event.Payload["shares"].Map {
				dug += n.Int64
			}
		}
		for _, r := range evs["dug"] {
			if !rationed[r.Step] {
				dug += r.Event.Payload["asked"].Int64
			}
		}
		if dug != ore || len(evs["successor_arose"]) != 1 {
			t.Errorf("%d of %d ore was dug, then %+v", dug, ore, evs["successor_arose"])
		}
		verify(t, b)
	}
}
