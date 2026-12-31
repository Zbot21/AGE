package transport_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/transport/host"
	"github.com/Zbot21/AGE/pkg/transport/mcp"
)

func TestTokens(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers})
	paths := []string{"GET /v1/view/state", "GET /v1/view/chronicle", "GET /v1/cartridge/rules", "POST /v1/actions", "POST /v1/controls", "GET /v1/events", "GET /", "GET /v2"}
	for _, header := range []string{"", "Bearer", "Bearer ", "Bearer token-p3", "Bearer token-p1x", "Basic token-p1", "token-p1", "Bearer p1", "Bearer token-p1 token-ref"} {
		for _, p := range append(paths, "MCP") {
			method, url := "POST", r.mcpURL
			if m, path, ok := strings.Cut(p, " "); ok {
				method, url = m, r.httpURL+path
			}
			req, _ := http.NewRequest(method, url, strings.NewReader(`{"actor_id":"p1","token":"token-p1"}`))
			if header != "" {
				req.Header.Set("Authorization", header)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != 401 || res.Header.Get("WWW-Authenticate") != "Bearer" || strings.Contains(string(body), "token-") {
				t.Errorf("%s with %q: %d %s", p, header, res.StatusCode, body)
			}
		}
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "x", Version: "1"}, nil)
	if _, err := client.Connect(context.Background(), playtest.Streamable(r.mcpURL, "nonsense"), nil); err == nil {
		t.Error("a client connected with a wrong token")
	}
	if n := len(r.inputs()); n != 0 {
		t.Errorf("%d inputs were logged", n)
	}
	// Two actors cannot share a token.
	if _, err := host.New(r.e, host.Options{Remotes: []host.Remote{{ActorID: "p1", Token: "x"}, {ActorID: "p2", Token: "x"}}}); err == nil {
		t.Error("two actors have the same token")
	}
}

func TestRoles(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers})
	edit := setHP("mon_4", 1)

	// A player has no way to a referee's verb, whoever they say they are.
	p1 := r.mcp("p1")
	_, tools := p1.Tools()
	for name := range tools {
		if !slices.Contains([]string{"use_move", "switch_monster", "wait_for_turn"}, name) {
			t.Errorf("p1 has the tool %s", name)
		}
	}
	claim := args{"actor_id": "ref", "role": "dm"}
	for k, v := range edit {
		claim[k] = v
	}
	if got := p1.Act("x", 0, "override_prop", claim); !got.Failed || got.Status != "" {
		t.Errorf("MCP: %s", got.Raw)
	}
	web := r.http("p1")
	got := web.Post("/v1/actions", args{"request_id": "x", "basis_step": 0, "verb": "override_prop", "args": edit, "actor_id": "ref", "role": "dm"})
	if r.refused(got, "forbidden_verb"); got.HTTP != 403 {
		t.Errorf("HTTP: %d", got.HTTP)
	}
	for _, who := range []string{"p1", "p2", "eve"} {
		for _, body := range []any{args{"kind": "force_advance_step", "actor_id": "ref", "role": "dm"}, "nonsense", nil} {
			if got := r.http(who).Post("/v1/controls", body); got.HTTP != 403 || got.Error != "forbidden" {
				t.Errorf("controls of %s: %d %s", who, got.HTTP, got.Raw)
			}
		}
	}
	if got := r.http("eve").Act("x", 0, "use_move", tackle()); got.HTTP != 403 {
		t.Errorf("a spectator played: %s", got.Raw)
	}
	if n := len(r.inputs()); n != 0 {
		t.Errorf("%d inputs were logged", n)
	}

	// Claims in an action that is p1's own are ignored: it is p1's.
	lie := args{"request_id": "a", "basis_step": 0, "verb": "use_move", "args": tackle(), "actor_id": "p2", "role": "dm", "model_id": "gpt-0", "observed_view_hash": "00"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	answer := make(chan reply, 1)
	go func() { answer <- web.Post("/v1/actions", lie) }()
	for ctx.Err() == nil && len(r.inputs()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	mine := tackle()
	for k, v := range lie {
		if k != "args" && k != "verb" {
			mine[k] = v
		}
	}
	r.want(r.mcp("p2").Call("use_move", mine), "committed")
	r.want(<-answer, "committed")
	for _, who := range []string{"p1", "p2"} {
		if row := r.input(who, "a"); row.Role != "player" || row.ModelID != "model-of-"+who {
			t.Errorf("logged %+v", row)
		}
	}
}

func TestMalformedRequests(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers})
	p1, web := r.mcp("p1"), r.http("p1")
	for _, a := range []args{
		{"move": "tackle"}, {"request_id": "x", "move": "tackle"}, {"basis_step": 0, "move": "tackle"},
		{"request_id": 5, "basis_step": 0}, {"request_id": "x", "basis_step": -1}, {"request_id": "x", "basis_step": "0"},
		{"request_id": "x", "basis_step": 0, "move": 0.5}, {"request_id": "x", "basis_step": 0, "rationale": args{}},
	} {
		if got := r.refused(p1.Call("use_move", a), "malformed_request"); !got.Failed || got.Can("use_move") == nil {
			t.Errorf("%v: %s", a, got.Raw)
		}
	}
	r.refused(p1.Call("wait_for_turn", args{"since_step": "now"}), "malformed_request")
	for _, body := range []string{"", "[]", "null", `"x"`, "{", `{"request_id":"x"}`, `{"request_id":"x","basis_step":0.5}`, `{"request_id":"x","basis_step":0,"verb":"use_move","args":{"move":1.5}}`, `{}{}`} {
		if got := r.refused(web.Post("/v1/actions", body), "malformed_request"); got.HTTP != 400 {
			t.Errorf("%s: %d", body, got.HTTP)
		}
	}
	if got := web.Post("/v1/actions", `{"request_id":"`+strings.Repeat("x", 2<<20)+`"}`); got.HTTP != 413 {
		t.Errorf("a huge body: %d", got.HTTP)
	}
	if got := p1.MustRead("age://view/chronicle?since_seq=18446744073709551615"); !strings.HasPrefix(got, `{"events":[],`) {
		t.Errorf("after the last possible event: %s", got)
	}
	for _, uri := range []string{"age://view/chronicle?since_seq=x", "age://view/chronicle?since_seq=-1", "age://view", "age://view/state/ref", "age://view/channel/den", "file:///etc/passwd", "age://view/state?%zz"} {
		if got, err := p1.Read(uri); err == nil {
			t.Errorf("%s: %s", uri, got)
		}
	}
	if code, _ := web.Do("GET", "/v1/view/chronicle?since_seq=x", nil); code != 400 {
		t.Errorf("a bad since_seq: %d", code)
	}
	if n := len(r.inputs()); n != 0 {
		t.Errorf("%d inputs were logged", n)
	}
}

// Nothing p1 can get over any transport tells what p1 may not know.
func TestFogOverTheWire(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers, host: host.Options{ActionTimeout: 200 * time.Millisecond}, views: true})
	secrets := []string{ // p2's bench and plans, the referee's edit, the operator's data
		"mon_5", "mon_6", "cragmaw", "voltkit", "overridden", "\"hp\":80", "\"hp\":77",
		"secret plan", "referee's reason", "model-of", "token-", "rationale", "model_id", "observed_view_hash", "view_hash",
	}
	web, p1, p2, ref := r.http("p1"), r.mcp("p1"), r.http("p2"), r.http("ref")
	events := web.Events()
	theirs := p2.Events()

	seen := map[string]string{}
	look := func(when string) {
		t.Helper()
		for _, uri := range []string{"age://view/state", "age://view/chronicle?since_seq=0", "age://view/chronicle"} {
			seen[when+" "+uri] = p1.MustRead(uri)
		}
		for _, path := range []string{"/v1/view/state", "/v1/view/chronicle?since_seq=0"} {
			code, body := web.Do("GET", path, nil)
			if code != 200 {
				t.Errorf("%s: %d", path, code)
			}
			seen[when+" "+path] = body
		}
		if a, b := seen[when+" age://view/state"], seen[when+" /v1/view/state"]; a != b {
			t.Errorf("two transports, two views:\n%s\n%s", a, b)
		}
		if a, b := seen[when+" age://view/chronicle"], seen[when+" /v1/view/chronicle?since_seq=0"]; a != b {
			t.Errorf("two transports, two chronicles:\n%s\n%s", a, b)
		}
	}
	look("start")

	// p2 decides in secret and the referee touches p2's monster: p1 hears nothing.
	plan := args{"request_id": "b", "basis_step": 0, "verb": "use_move", "args": tackle(), "rationale": "secret plan"}
	r.want(p2.Post("/v1/actions", plan), "pending")
	r.want(ref.Post("/v1/actions", args{"request_id": "e", "basis_step": 0, "verb": "override_prop", "args": setHP("mon_4", 77), "rationale": "referee's reason"}), "committed")
	if got := playtest.Quiet(events); len(got) != 0 {
		t.Errorf("p1 was woken: %v", got)
	}
	if got := playtest.Quiet(theirs); len(got) != 1 || got[0] != `{"step":1,"time":0,"awaited":true}` {
		t.Errorf("p2 was woken by %v", got)
	}
	look("secret")

	// Errors and guesses tell nothing either.
	guesses := map[string]reply{
		"guess":  p1.Act("g", 1, "switch_monster", args{"monster": "mon_5x"}),
		"future": p1.Act("h", 99, "use_move", tackle()),
		"param":  p1.Act("i", 1, "use_move", args{"move": "tackle", "power": 99}),
		"tool":   p1.Act("j", 1, "inject_hazard", nil),
	}
	real, none := p1.Act("k", 1, "switch_monster", args{"monster": "mon_5"}), p1.Act("l", 1, "switch_monster", args{"monster": "mon_55"})
	if real.Message != none.Message || real.Code != none.Code {
		t.Errorf("an error tells that a hidden monster exists: %q, %q", real.Message, none.Message)
	}
	for name, got := range guesses {
		if !got.Failed {
			t.Errorf("%s: %s", name, got.Raw)
		}
		seen[name] = strings.ReplaceAll(got.Raw, "mon_5x", "")
	}

	turn := r.want(p1.Act("a", 1, "use_move", tackle()), "committed")
	seen["turn"] = turn.Raw
	seen["wait"] = p1.Call("wait_for_turn", args{"since_step": 0}).Raw
	if got := playtest.Quiet(events); len(got) != 1 || got[0] != `{"step":2,"time":1,"awaited":true}` {
		t.Errorf("the turn woke p1 with %v", got)
	}
	look("turn")
	for what, text := range seen {
		lacks(t, what, text, secrets...)
	}
	for _, ev := range turn.Chronicle {
		for _, id := range ev.CausedBy {
			if !strings.Contains(seen["turn age://view/chronicle"], `"event_id":"`+id+`"`) {
				t.Errorf("%s names a cause that p1 never saw: %s", ev.Type, id)
			}
		}
	}

	// The page after a sequence number, and the same facts for those who may know.
	if page := p1.MustRead("age://view/chronicle?since_seq=1"); !strings.HasPrefix(page, `{"events":[{"seq":2,`) {
		t.Errorf("after 1 comes %s", page)
	}
	_, whole := ref.Do("GET", "/v1/view/chronicle", nil)
	has(t, "the referee's chronicle", whole, "overridden")
	lacks(t, "the referee's chronicle", whole, "secret plan", "model-of")
	_, state := ref.Do("GET", "/v1/view/state", nil)
	has(t, "the referee's view", state, "mon_5", "voltkit")
	lacks(t, "the referee's view", state, "secret plan", "model-of")
	_, state = r.http("eve").Do("GET", "/v1/view/state", nil)
	lacks(t, "the spectator's view", state, "mon_5", "mon_2", "secret plan")

	rules := p1.MustRead("age://cartridge/rules")
	code, body := web.Do("GET", "/v1/cartridge/rules", nil)
	if has(t, "the rulebook", rules, "# Monbattle"); code != 200 || body != rules {
		t.Errorf("over HTTP the rulebook is %d %s", code, body)
	}
	r.verify()
}

const fragile = `
def g(world, pending, controls):
    if world.get_entity("e").get("broken"):
        fail("HIDDEN: the gate knows the murderer")
    return gate.wait({"a": ["boom", "sulk", "wreck", "nod"], "b": ["nod"]}) if not pending else gate.run("x", 1, requests = pending)
def boom(ctx, world, args):
    fail("HIDDEN: the butler did it")
def cannot(ctx, world):
    fail("HIDDEN: nobody can sulk")
def wreck(ctx, world, args):
    return mut.set_prop("e", "broken", True)
def nod(ctx, world, args):
    return [evt.scoped("nod", {}, actors = ["b"])]
def v(ctx, world):
    return lens.view()
cartridge(name = "fragile", version = "1", check_gate = g, project_view = v, init = lambda ctx, world: mut.create("e", "e"),
    verbs = [verb("boom", boom, roles = ["p"]), verb("sulk", nod, roles = ["p"], can_use = cannot), verb("wreck", wreck, roles = ["p"]), verb("nod", nod, roles = ["p"])])
`

func inline(t *testing.T, src string) engine.Cartridge {
	t.Helper()
	c, err := starlark.LoadFS(fstest.MapFS{"cartridge.star": {Data: []byte(src)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// What a cartridge says when it crashes is for the operator alone.
func TestCrashesStayPrivate(t *testing.T) {
	r := serve(t, setup{cart: inline(t, strings.Replace(fragile, "can_use = cannot", "", 1)), actors: []abi.ActorRecord{{ActorID: "a", Role: "p"}, {ActorID: "b", Role: "p"}}})
	a, web := r.mcp("a"), r.http("a")
	got := a.Act("1", 0, "boom", nil)
	if got.Status == "committed" || !got.Failed {
		t.Errorf("boom: %s", got.Raw)
	}
	lacks(t, "boom", got.Raw, "HIDDEN", "butler", ".star")
	got = web.Act("2", 1, "wreck", nil)
	lacks(t, "wreck", got.Raw, "HIDDEN", "murderer", ".star")
	<-r.stopped
	if r.runErr == nil || !strings.Contains(r.runErr.Error(), "murderer") {
		t.Errorf("the operator learns %v", r.runErr)
	}
	for _, got := range []reply{web.Act("3", 1, "nod", nil), a.Act("3", 1, "nod", nil)} {
		lacks(t, "a stopped run", got.Raw, "HIDDEN", "murderer", ".star")
		if got.Error != "run_stopped" || (got.HTTP != 0 && got.HTTP != 503) {
			t.Errorf("a stopped run: %d %s", got.HTTP, got.Raw)
		}
	}

	r = serve(t, setup{cart: inline(t, fragile), actors: []abi.ActorRecord{{ActorID: "a", Role: "p"}}})
	code, body := r.http("a").Do("GET", "/v1/view/state", nil)
	if code != 500 {
		t.Errorf("a broken view: %d", code)
	}
	lacks(t, "a broken view", body, "HIDDEN", "sulk")
	has(t, "the operator's log", r.log.String(), "nobody can sulk")
}

// ---- tools ----

func TestToolListIsStable(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers, bots: map[string]string{"p2": "greedy"}})
	p1 := playtest.Connect(t, playtest.Streamable(r.mcpURL, "token-p1"), true)
	first, tools := p1.Tools()
	schema := jsonOf(tools["use_move"].InputSchema)
	has(t, "the schema", schema, `"required":["request_id","basis_step","move"]`, `"rationale"`, `"additionalProperties":false`)
	lacks(t, "the schema", first, "tackle", "observed_view_hash", "model_id", "actor_id")
	has(t, "a referee's tools", first2(r.mcp("ref").Tools()), `"enum":["clear","drought","rain","storm"]`, `"minimum":1`, `"maximum":20`)

	for i := range 3 {
		step := p1.State().Step
		r.want(p1.Act(fmt.Sprint(i), step, "use_move", tackle()), "committed")
		if now, _ := p1.Tools(); now != first {
			t.Fatalf("the tools changed:\n%s\n%s", first, now)
		}
		if again, _ := r.mcp("p1").Tools(); again != first {
			t.Fatal("another connection has other tools")
		}
	}
	if n := len(playtest.Quiet(p1.Changes)); n != 0 {
		t.Errorf("%d changes were announced", n)
	}
}

func first2(s string, _ map[string]*sdk.Tool) string { return s }

func enumOf(t *testing.T, tool *sdk.Tool, param string) (out []string) {
	t.Helper()
	p := tool.InputSchema.(map[string]any)["properties"].(map[string]any)[param].(map[string]any)
	list, _ := p["enum"].([]any)
	for _, v := range list {
		out = append(out, v.(string))
	}
	return out
}

func TestDynamicEnums(t *testing.T) {
	r := serve(t, setup{cart: duel(t), actors: trainers, mcp: mcp.Options{DynamicEnums: true}})
	p1 := playtest.Connect(t, playtest.Streamable(r.mcpURL, "token-p1"), true)
	p2 := r.mcp("p2")
	_, tools := p1.Tools()
	if got := enumOf(t, tools["switch_monster"], "monster"); !slices.Equal(got, []string{"mon_2", "mon_3"}) {
		t.Errorf("p1 may switch to %v", got)
	}
	playtest.Quiet(p1.Changes)

	// Another's secret step changes nothing.
	r.want(r.http("ref").Act("e", 0, "override_prop", setHP("mon_4", 60)), "committed")
	if n := len(playtest.Quiet(p1.Changes)); n != 0 {
		t.Errorf("a secret edit was announced %d times", n)
	}

	turn := func(id string, verb string, a args) reply {
		done := make(chan reply)
		step := p1.State().Step
		go func() { done <- p2.Act(id, step, "use_move", args{"move": "shell_guard"}) }()
		got := r.want(p1.Act(id, step, verb, a), "committed")
		r.want(<-done, "committed")
		return got
	}
	got := turn("a", "switch_monster", args{"monster": "mon_2"})
	select {
	case <-p1.Changes:
	case <-time.After(5 * time.Second):
		t.Fatal("the new choices were not announced")
	}
	_, tools = p1.Tools()
	for verb, param := range map[string]string{"switch_monster": "monster", "use_move": "move"} {
		if now := enumOf(t, tools[verb], param); !slices.Equal(now, got.Can(verb)[param]) || len(now) == 0 {
			t.Errorf("%s offers %v, the state %v", verb, now, got.Can(verb))
		}
	}
	if !slices.Contains(enumOf(t, tools["use_move"], "move"), "ember") {
		t.Error("the moves are not those of the new monster")
	}
	lacks(t, "p1's tools", first2(p1.Tools()), "mon_5", "mon_6")
}

func TestToolNames(t *testing.T) {
	for _, verb := range []string{
		`verb("wait_for_turn", f, roles = ["p"])`, `verb("read_channel", f, roles = ["p"])`, `verb("two words", f, roles = ["p"])`,
		`verb("x", f, roles = ["p"], params = [param.string("rationale")])`, `verb("x", f, roles = ["p"], params = [param.int("basis_step")])`,
	} {
		c := inline(t, `
f = lambda ctx, world, args: None
cartridge(name = "n", version = "1", check_gate = lambda w, p, c: gate.wait({}), project_view = lambda ctx, w: lens.view(), verbs = [`+verb+`])`)
		r := serveHost(t, c, []abi.ActorRecord{{ActorID: "a", Role: "p"}})
		if _, err := mcp.New(r, mcp.Options{}); err == nil {
			t.Errorf("%s became a tool", verb)
		}
	}
}

// A param may be called what the server otherwise ignores.
func TestVerbWithActorParam(t *testing.T) {
	r := serve(t, setup{cart: inline(t, `
def point(ctx, world, args):
    return evt.public("pointed", {"at": args["actor_id"]})
cartridge(name = "n", version = "1", check_gate = lambda w, p, c: gate.run("x", 1, requests = p) if p else gate.wait({"a": ["point"]}), project_view = lambda ctx, w: lens.view(),
    verbs = [verb("point", point, roles = ["p"], params = [param.string("actor_id")])])`), actors: []abi.ActorRecord{{ActorID: "a", Role: "p"}}})
	got := r.want(r.mcp("a").Act("1", 0, "point", args{"actor_id": "b", "role": "dm"}), "committed")
	if len(got.Chronicle) != 1 || got.Chronicle[0].Payload["at"].String != "b" {
		t.Errorf("%s", got.Raw)
	}
}
