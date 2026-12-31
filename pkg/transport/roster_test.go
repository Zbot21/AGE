package transport_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/host"
	"github.com/Zbot21/AGE/pkg/transport/mcp"
)

// office has a boss who hires and fires.
const office = `
def check_gate(world, pending, controls):
    awaited = {a.actor_id: ["hire", "fire", "swap"] if a.role == "boss" else ["work", "quit"] for a in world.actors() if a.active}
    ready = [r for r in pending if r.role == "boss" or r.verb == "quit"]
    if ready:
        return gate.run("turn", 1, requests = ready, awaited = awaited)
    return gate.wait(awaited)

def hire(ctx, world, args):
    return [mut.spawn_actor(args["who"], args["role"]), evt.public("hired", {"who": args["who"]})]
def fire(ctx, world, args):
    return mut.retire_actor(args["who"])
def swap(ctx, world, args):
    return [mut.retire_actor(args["who"]), mut.spawn_actor(args["who"], args["role"])]
def quit(ctx, world, args):
    return mut.retire_actor(ctx.actor_id)
def view(ctx, world):
    return lens.view(entities = [lens.entity("office", "office", {"connected": world.connected_actors()})])

who = param.string("who")
role = param.enum("role", ["clerk", "cook"])
cartridge(name = "office", version = "1", check_gate = check_gate, project_view = view, verbs = [
    verb("hire", hire, roles = ["boss"], params = [who, role]),
    verb("fire", fire, roles = ["boss"], params = [who]),
    verb("swap", swap, roles = ["boss"], params = [who, role]),
    verb("work", quit, roles = ["clerk", "cook"]),
    verb("quit", quit, roles = ["clerk", "cook"]),
    verb("boil", quit, roles = ["cook"]),
])
`

func openOffice(t *testing.T) engine.Cartridge {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cartridge.star"), []byte(office), 0o600); err != nil {
		t.Fatal(err)
	}
	return load(t, dir, nil)
}

func next(t *testing.T, tokens <-chan host.Credential) host.Credential {
	t.Helper()
	select {
	case c := <-tokens:
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("no token came")
		return host.Credential{}
	}
}

// eventually waits for something that Run does soon after a step.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not so after 10s: %s", what)
		}
	}
}

func TestSpawnedAndRetired(t *testing.T) {
	tokens := make(chan host.Credential, 10)
	r := serve(t, setup{cart: openOffice(t), actors: []abi.ActorRecord{{ActorID: "boss", Role: "boss"}, {ActorID: "robot", Role: "clerk"}},
		bots: map[string]string{"robot": ""}, host: host.Options{OnToken: func(c host.Credential) { tokens <- c }}})
	boss := r.http("boss")
	n := 0
	do := func(verb string, a args) {
		t.Helper()
		n++
		r.want(boss.Act("b"+string(rune('0'+n)), r.e.Last().Step, verb, a), "committed")
	}
	status := func(token string) int {
		code, _ := (&playtest.HTTP{T: t, URL: r.httpURL, Token: token}).Do("GET", "/v1/view/state", nil)
		return code
	}

	do("hire", args{"who": "ann", "role": "clerk"})
	first := next(t, tokens)
	if first.ActorID != "ann" || first.Role != "clerk" {
		t.Fatalf("got a token for %+v", first)
	}
	if on := r.e.Connected(); len(on) != 0 {
		t.Errorf("connected before anybody came: %v", on)
	}
	annMCP := playtest.Connect(t, playtest.Streamable(r.mcpURL, first.Token), false)
	annHTTP := &playtest.HTTP{T: t, URL: r.httpURL, Token: first.Token}
	stream := annHTTP.Events()
	annHTTP.State()
	if on := r.e.Connected(); !slices.Equal(on, []string{"ann"}) {
		t.Errorf("connected: %v", on)
	}
	if _, tools := annMCP.Tools(); tools["quit"] == nil || tools["boil"] != nil {
		t.Errorf("a clerk has the tools %v", tools)
	}

	// A call that waits, and an action that nobody has run yet, end at once.
	since := r.e.Last().Step
	waiting, working := make(chan reply, 1), make(chan reply, 1)
	go func() { waiting <- annMCP.Call("wait_for_turn", args{"since_step": since}) }()
	go func() { working <- annHTTP.Act("w1", since, "work", nil) }()
	eventually(t, "ann's action is pending", func() bool {
		res, ok, _ := r.e.Lookup("ann", "w1")
		return ok && res.Status == store.StatusPending
	})
	do("fire", args{"who": "ann"})
	for _, ch := range []chan reply{waiting, working} {
		select {
		case got := <-ch:
			if got.Error != "unknown_actor" && got.Status != "ready" && got.Code != "actor_retired" {
				t.Errorf("a call that was open when the actor was retired got %s", got.Raw)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a call of a retired actor goes on")
		}
	}
	for open, end := true, time.After(5*time.Second); open; {
		select {
		case _, open = <-stream:
		case <-end:
			t.Fatal("the event stream of a retired actor goes on")
		}
	}
	if res, _, _ := r.e.Lookup("ann", "w1"); res.Status != store.StatusDropped || res.Code != "actor_retired" {
		t.Errorf("the pending action of a retired actor is %+v", res)
	}
	if got := status(first.Token); got != 401 {
		t.Errorf("a retired actor got status %d", got)
	}
	if _, err := annMCP.Read(host.URIState); err == nil {
		t.Error("a retired actor can read over MCP")
	}
	eventually(t, "ann is disconnected", func() bool { return len(r.e.Connected()) == 0 })

	// Coming back takes a new token, and the role decides the tools.
	do("hire", args{"who": "ann", "role": "cook"})
	second := next(t, tokens)
	if second.Token == first.Token || second.Role != "cook" || status(first.Token) != 401 || status(second.Token) != 200 {
		t.Errorf("first %+v, second %+v", first, second)
	}
	if _, tools := playtest.Connect(t, playtest.Streamable(r.mcpURL, second.Token), false).Tools(); tools["boil"] == nil {
		t.Errorf("a cook has the tools %v", tools)
	}

	// Retired and spawned in one step, an actor stays, but what it wanted is off.
	go func() {
		working <- (&playtest.HTTP{T: t, URL: r.httpURL, Token: second.Token}).Act("w2", r.e.Last().Step, "work", nil)
	}()
	eventually(t, "ann's second action is pending", func() bool {
		res, ok, _ := r.e.Lookup("ann", "w2")
		return ok && res.Status == store.StatusPending
	})
	do("swap", args{"who": "ann", "role": "clerk"})
	if got := <-working; got.Code != "actor_retired" {
		t.Errorf("the action from before got %s", got.Raw)
	}
	if status(second.Token) != 200 {
		t.Error("an actor lost its access in a step that let it in again")
	}

	// An actor who retires by its own hand hears how that went.
	r.want((&playtest.HTTP{T: t, URL: r.httpURL, Token: second.Token}).Act("q1", r.e.Last().Step, "quit", nil), "committed")
	if status(second.Token) != 401 {
		t.Error("whoever has quit still has access")
	}

	// The bot's seat stays the bot's. The first actors get no new token as long as they stay.
	do("fire", args{"who": "robot"})
	do("hire", args{"who": "robot", "role": "clerk"})
	do("fire", args{"who": "boss"})
	if status("token-boss") != 401 {
		t.Error("the boss, retired, still has access")
	}
	select {
	case c := <-tokens:
		t.Errorf("a token too many: %+v", c)
	default:
	}
	eventually(t, "everybody is disconnected", func() bool { return len(r.e.Connected()) == 0 })
	r.verify()
	var seen []string
	rows, _ := r.b.ConnectionInputs()
	for _, row := range rows {
		seen = append(seen, row.Verb+" "+row.ActorID)
	}
	if got := strings.Join(seen, ", "); got != "connect ann, disconnect ann, connect ann, disconnect ann" {
		t.Errorf("connections: %s", got)
	}
	if text := r.log.String(); strings.Contains(text, first.Token) || strings.Contains(text, second.Token) {
		t.Errorf("a token was logged:\n%s", text)
	}
}

// Without OnToken there are no tokens; and an actor whom nobody plays when a host
// opens, as after a resume, gets one.
func TestTokensForTheVacant(t *testing.T) {
	b := store.NewMem(store.Meta{})
	e, err := engine.New(b, openOffice(t), []abi.ActorRecord{{ActorID: "boss", Role: "boss"}}, engine.Options{FlushEvery: 100})
	if err != nil {
		t.Fatal(err)
	}
	hire := func(id, who string) {
		t.Helper()
		res, err := e.SubmitAndRun(abi.ActionRequest{RequestID: id, ActorID: "boss", Role: "boss", BasisStep: e.Last().Step, Verb: "hire",
			Args: obj{"who": abi.Str(who), "role": abi.Str("cook")}})
		if err != nil || res[0].Status != store.StatusCommitted {
			t.Fatal(res, err)
		}
	}
	hire("1", "ann")
	if e, err = resumed(e, b); err != nil {
		t.Fatal(err)
	}
	mute, err := host.New(e, host.Options{Remotes: []host.Remote{{ActorID: "boss", Token: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	hire("2", "bob")
	if got := mute.Actors(); !slices.Equal(got, []string{"boss"}) {
		t.Errorf("remote are %v", got)
	}
	mute.Close()

	tokens := make(chan host.Credential, 10)
	h, err := host.New(e, host.Options{Bots: map[string]string{"boss": ""}, OnToken: func(c host.Credential) { tokens <- c }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.Run(ctx) }()
	for _, want := range []string{"ann", "bob"} {
		if got := next(t, tokens); got.ActorID != want {
			t.Errorf("token for %s, want %s", got.ActorID, want)
		}
	}
	h.Close()
	hire("3", "cid") // nobody is served any more
	stop()
	<-done
	if got := h.Actors(); !slices.Equal(got, []string{"ann", "bob"}) {
		t.Errorf("remote are %v", got)
	}

	fired := abi.ActionRequest{RequestID: "4", ActorID: "boss", Role: "boss", BasisStep: e.Last().Step, Verb: "fire", Args: obj{"who": abi.Str("ann")}}
	if _, err := e.SubmitAndRun(fired); err != nil {
		t.Fatal(err)
	}
	if _, err := host.New(e, host.Options{Remotes: []host.Remote{{ActorID: "ann", Token: "x"}}}); err == nil || !strings.Contains(err.Error(), "retired") {
		t.Errorf("a retired actor was let in: %v", err)
	}
}

func resumed(e *engine.Engine, b store.Backend) (*engine.Engine, error) {
	if err := e.Close(); err != nil {
		return nil, err
	}
	return engine.Resume(b, starlark.Load, nil, engine.Options{})
}

// The client on standard input stays where it is: it may act whenever its actor is there.
func TestRetiredOverStdio(t *testing.T) {
	e, err := engine.New(store.NewMem(store.Meta{}), openOffice(t), []abi.ActorRecord{{ActorID: "ann", Role: "clerk"}, {ActorID: "boss", Role: "boss"}}, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	h, err := host.New(e, host.Options{Remotes: []host.Remote{{ActorID: "ann"}}, Bots: map[string]string{"boss": ""}, Log: &log,
		OnToken: func(c host.Credential) { t.Errorf("token for %s", c.ActorID) }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	m, err := mcp.New(h, mcp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go h.Run(ctx)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go m.ServeStdio(ctx, "ann", inR, outW)
	ann := playtest.Connect(t, &sdk.IOTransport{Reader: outR, Writer: inW}, true)
	order := func(id, verb string, a obj) {
		t.Helper()
		a["who"] = abi.Str("ann")
		if res, err := e.SubmitAndRun(abi.ActionRequest{RequestID: id, ActorID: "boss", Role: "boss", BasisStep: e.Last().Step, Verb: verb, Args: a}); err != nil || res[0].Status != store.StatusCommitted {
			t.Fatal(res, err)
		}
	}
	ann.State()
	order("1", "fire", obj{})
	if _, err := ann.Read(host.URIState); err == nil {
		t.Error("a retired actor can still look")
	}
	if got := ann.Call("wait_for_turn", args{"since_step": 0}); got.Error != "unknown_actor" {
		t.Errorf("a retired actor got %s", got.Raw)
	}
	playtest.Quiet(ann.Changes)
	before := e.Last().Step
	order("2", "hire", obj{"role": abi.Str("cook")})
	select { // its new tools, although it asks for nothing
	case <-ann.Changes:
	case <-time.After(5 * time.Second):
		t.Error("the client did not hear that its actor has other tools now")
	}
	if got := ann.Call("wait_for_turn", args{"since_step": before}); got.Status != "ready" {
		t.Errorf("the step that brought the actor back does not wake it: %s", got.Raw)
	}
	ann.State()
	if got := ann.Act("q", e.Last().Step, "quit", nil); got.Status != "committed" {
		t.Errorf("after coming back: %s", got.Raw)
	}
}
