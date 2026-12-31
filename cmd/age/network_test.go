package main

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/store"
)

type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

// process is an age command that runs while the test plays.
type process struct {
	t           *testing.T
	out, errOut output
	code        chan int
}

func launch(t *testing.T, in io.Reader, args ...string) *process {
	p := &process{t: t, code: make(chan int, 1)}
	go func() { p.code <- run(args, in, &p.out, &p.errOut) }()
	return p
}

func (p *process) all() string { return p.out.String() + p.errOut.String() }

// find waits for output that matches and returns the first group.
func (p *process) find(re string) string {
	p.t.Helper()
	for range 1000 {
		if m := regexp.MustCompile(re).FindStringSubmatch(p.all()); m != nil {
			return m[1]
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.t.Fatalf("no %s in\n%s", re, p.all())
	return ""
}

func (p *process) wait(want int) string {
	p.t.Helper()
	select {
	case code := <-p.code:
		if code != want {
			p.t.Fatalf("exit %d, want %d\n%s", code, want, p.all())
		}
	case <-time.After(30 * time.Second):
		p.t.Fatalf("still running\n%s", p.all())
	}
	return p.all()
}

func stored(t *testing.T, db string, read func(*store.SQLite)) {
	t.Helper()
	b, err := store.OpenSQLite(db, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	read(b)
}

func logged(t *testing.T, db string) (rows []store.InputRow) {
	t.Helper()
	stored(t, db, func(b *store.SQLite) {
		var err error
		if rows, err = b.InputsAfter(0, 100_000); err != nil {
			t.Fatal(err)
		}
	})
	return rows
}

// choose is a player who takes the first legal choice.
func choose(as []abi.Affordance) (verb string, args map[string]any) {
	if can := playtest.Can(as, "use_move"); can != nil {
		return "use_move", map[string]any{"move": can["move"][0]}
	}
	if can := playtest.Can(as, "switch_monster"); can != nil {
		return "switch_monster", map[string]any{"monster": can["monster"][0]}
	}
	return "", nil
}

// playOut plays until the run ends and returns the last reply.
func playOut(t *testing.T, c *playtest.MCP, name string) playtest.Reply {
	t.Helper()
	r := c.Call("wait_for_turn", nil)
	for n := 0; r.Status != "ended" && r.State.Status != abi.GateEnded; n++ {
		if n > 300 || r.Failed {
			t.Errorf("%s is stuck: %s", name, r.Raw)
			return r
		}
		step := r.State.Step
		if verb, args := choose(r.Affordances); verb != "" {
			r = c.Act(fmt.Sprint(name, n), step, verb, args)
		} else {
			r = c.Call("wait_for_turn", map[string]any{"since_step": step})
		}
	}
	return r
}

func TestMixedTransportMatch(t *testing.T) {
	db := filepath.Join(t.TempDir(), "mixed.db")
	p := launch(t, strings.NewReader(""), runArgs("--seed", "42", "--db", db, "--mcp-http", "127.0.0.1:0", "--http", "127.0.0.1:0", "--action-timeout", "2s", "--record-views",
		"--actor", "p1:player=token:sesame,model=some/model-1", "--actor", "p2:player=bot:greedy", "--actor", "ref:dm=token:whistle")...)
	p1 := playtest.Connect(t, playtest.Streamable(p.find(`MCP at (\S+)`), "sesame"), false)
	ref := &playtest.HTTP{T: t, URL: p.find(`HTTP at (\S+)`), Token: "whistle"}

	v := p1.State()
	verb, args := choose(v.Affordances)
	if got := p1.Act("first", v.Step, verb, args); got.Status != "committed" || got.State.Time != 1 {
		t.Fatalf("the first turn: %s", got.Raw)
	}
	s := ref.State()
	edit := ref.Act("edit", s.Step, "override_prop", map[string]any{"monster": "mon_4", "prop": "burned", "value": 1})
	if edit.Status != "committed" || edit.State.Time != s.Time || edit.Step != s.Step+1 {
		t.Fatalf("the edit: %s", edit.Raw)
	}
	forced := ref.Post("/v1/controls", map[string]any{"control_id": "now", "kind": "force_advance_step"})
	if forced.Status != "committed" || forced.State.Time != s.Time+1 {
		t.Fatalf("the forced step: %s", forced.Raw)
	}
	end := playOut(t, p1, "p1-")
	if end.State.Status != abi.GateEnded || end.Affordances == nil || len(end.Affordances) != 0 {
		t.Errorf("the end: %s", end.Raw)
	}
	if got := p1.Call("wait_for_turn", map[string]any{"since_step": 9999}); got.Status != "ended" { // served for a while yet
		t.Errorf("after the end: %s", got.Raw)
	}
	if got := ref.Post("/v1/controls", map[string]any{"kind": "advance"}); got.HTTP != 409 {
		t.Errorf("a control after the end: %s", got.Raw)
	}
	out := p.wait(0)
	wantText(t, out, "ended: ", "saved in "+db, "serving the end for 2s")
	if strings.Contains(out, "sesame") || strings.Contains(out, "whistle") {
		t.Errorf("a token was printed:\n%s", out)
	}
	wantText(t, age(t, 0, "", "replay", "--verify", db), "every state_hash and events_hash matches")
	age(t, 0, "", "replay", "--verify", "--from-checkpoint", db)
	wantText(t, age(t, 0, "", "inspect", db), `p1: player, driver token, model "some/model-1"`, "ref: dm, driver token\n")

	kinds := map[string]bool{}
	for _, r := range logged(t, db) {
		kinds[r.ActorID+" "+r.Verb+" "+r.ModelID] = true
		if strings.Contains(fmt.Sprintf("%+v", r), "sesame") {
			t.Error("a token is in the save file")
		}
	}
	for _, want := range []string{"p1 use_move some/model-1", "p1 use_move engine:default_action", "p2 use_move bot:greedy", "ref override_prop ", "ref force_advance_step "} {
		if !kinds[want] {
			t.Errorf("no input %q in %v", want, kinds)
		}
	}
	// The referee's control has no view, and the bot looked before or after p1 chose.
	wantViews(t, viewsOf(t, db, "--reconstruct-views", "--strict-verify"), "verified_reconstructed", "p1", "p2", "ref")
	wantViews(t, viewsOf(t, db, "--verify-views"), "verified_recorded", "p1", "p2", "ref")
	stored(t, db, func(b *store.SQLite) {
		if views, err := b.ActorViews(0, 1000); err != nil || len(views) < 10 {
			t.Errorf("%d views, %v", len(views), err)
		}
	})
}

func TestTwoModelsOverStreamableHTTP(t *testing.T) {
	db := filepath.Join(t.TempDir(), "two.db")
	p := launch(t, strings.NewReader(""), runArgs("--seed", "8", "--db", db, "--mcp-http", "127.0.0.1:0", "--action-timeout", "1s", "--mcp-dynamic-enums",
		"--actor", "p1:player=token:one,model=m1", "--actor", "p2:player=token:two,model=m2")...)
	url := p.find(`MCP at (\S+)`)
	ends := make(chan playtest.Reply)
	for _, c := range []struct{ name, token string }{{"p1", "one"}, {"p2", "two"}} {
		client := playtest.Connect(t, playtest.Streamable(url, c.token), true)
		if v := client.S.InitializeResult(); v == nil || v.ProtocolVersion != "2026-07-28" {
			t.Errorf("negotiated %+v", v)
		}
		go func() { ends <- playOut(t, client, c.name) }()
	}
	a, b := <-ends, <-ends
	if a.State.Status != abi.GateEnded || a.State.Step != b.State.Step {
		t.Errorf("ended at %d and %d", a.State.Step, b.State.Step)
	}
	wantText(t, p.wait(0), "ended: ")
	age(t, 0, "", "replay", "--verify", db)
	models := map[string]bool{}
	for _, r := range logged(t, db) {
		if r.Kind == store.KindAction {
			models[r.ActorID+" "+r.ModelID] = true
		}
	}
	// No views were recorded.
	wantViews(t, viewsOf(t, db, "--reconstruct-views"), "verified_reconstructed", "p1", "p2")
	wantViews(t, viewsOf(t, db, "--verify-views"), "unverifiable", "p1", "p2")
	if len(models) != 2 || !models["p1 m1"] || !models["p2 m2"] {
		t.Errorf("played by %v", models)
	}
}

// stdio starts a run with one actor on mcp-stdio and connects to it.
func stdio(t *testing.T, args ...string) (*process, *playtest.MCP) {
	t.Helper()
	in, toServer := io.Pipe()
	fromServer, w := io.Pipe()
	p := &process{t: t, code: make(chan int, 1)}
	go func() {
		p.code <- run(args, in, w, &p.errOut)
		w.Close()
	}()
	return p, playtest.Connect(t, &sdk.IOTransport{Reader: fromServer, Writer: toServer}, false)
}

func TestStdio(t *testing.T) {
	db := filepath.Join(t.TempDir(), "stdio.db")
	p, c := stdio(t, runArgs("--seed", "42", "--db", db, "--actor", "p1:player=mcp-stdio,model=solo", "--actor", "p2:player=bot:greedy")...)
	verb, args := choose(c.State().Affordances)
	if got := c.Act("1", 0, verb, args); got.Status != "committed" {
		t.Fatalf("%s", got.Raw)
	}
	c.S.Close() // the client leaves in the middle of the match
	wantText(t, p.wait(0), "stopped at step 1, time 1; continue with: age resume "+db)
	age(t, 0, "", "replay", "--verify", db)

	p, c = stdio(t, "resume", db)
	if v := c.State(); v.Step != 1 {
		t.Errorf("resumed at step %d", v.Step)
	}
	if got := c.Act("1", 0, verb, args); got.Status != "committed" || got.Step != 1 {
		t.Errorf("an old action: %s", got.Raw)
	}
	playOut(t, c, "again")
	if got := c.Call("wait_for_turn", nil); got.Status != "ended" {
		t.Errorf("after the end: %s", got.Raw)
	}
	c.S.Close()
	wantText(t, p.wait(0), "resumed at step 1", "ended: ")
	age(t, 0, "", "replay", "--verify", db)
	for _, r := range logged(t, db) {
		if r.ActorID == "p1" && r.Kind == store.KindAction && r.ModelID != "solo" {
			t.Errorf("the model of %+v was forgotten", r)
		}
	}
}

func TestResumeOverTheNetwork(t *testing.T) {
	db := filepath.Join(t.TempDir(), "again.db")
	seats := []string{"--actor", "p1:player=token:old,model=m1", "--actor", "p2:player=bot:greedy", "--actor", "ref:dm=cli"}
	typed, keyboard := io.Pipe()
	p := launch(t, typed, runArgs(append([]string{"--seed", "2", "--db", db, "--http", "127.0.0.1:0", "--action-timeout", "1s"}, seats...)...)...)
	p1 := &playtest.HTTP{T: t, URL: p.find(`HTTP at (\S+)`), Token: "old"}
	p.find(`(ref> verb)`) // the referee is asked while p1 thinks
	verb, args := choose(p1.State().Affordances)
	if got := p1.Act("1", 0, verb, args); got.Status != "committed" {
		t.Fatalf("%s", got.Raw)
	}
	io.WriteString(keyboard, "override_prop\nmon_1\nhp\n5\nto see\n\n") // over the terminal
	p.find(`(  committed)`)
	if got := p1.Act("2", 1, verb, args); got.Status == "" {
		t.Errorf("%s", got.Raw)
	}
	p.find(`(ref \(dm\) \| step 3)`) // asked again after the next turn
	io.WriteString(keyboard, "quit\n")
	wantText(t, p.wait(0), "stopped at step 3", "continue with: age resume "+db)
	age(t, 0, "", "replay", "--verify", db)

	wantText(t, age(t, 2, "", "resume", db, "--actor", "ref:dm=bot:greedy"), "neither --mcp-http nor --http")
	p = launch(t, strings.NewReader(""), "resume", db, "--mcp-http", "127.0.0.1:0", "--action-timeout", "1s", "--actor", "ref:dm=token:whistle")
	token := p.find(`new token of p1: (\S+)`)
	if len(token) < 20 || strings.Contains(p.all(), "whistle") {
		t.Errorf("printed\n%s", p.all())
	}
	playOut(t, playtest.Connect(t, playtest.Streamable(p.find(`MCP at (\S+)`), token), false), "r")
	wantText(t, p.wait(0), "ended: ")
	age(t, 0, "", "replay", "--verify", db)
	wantViews(t, viewsOf(t, db, "--reconstruct-views"), "verified_reconstructed", "p1", "p2", "ref")
	i := slices.IndexFunc(logged(t, db), func(r store.InputRow) bool { return strings.HasPrefix(r.RequestID, "r") && r.ModelID == "m1" })
	if i < 0 {
		t.Error("the resumed actor lost its model")
	}
}

// An actor that the rules create in a run without any network players gets a token,
// and another one after a resume.
func TestSpawnedActorOverTheNetwork(t *testing.T) {
	db := filepath.Join(t.TempDir(), "scarred.db")
	const heir = `token of heir_2, whom nobody plays yet \(role successor\): (\S+)`
	p := launch(t, strings.NewReader(""), "run", "../../cartridges/scarred_world", "--seed", "3", "--db", db, "--http", "127.0.0.1:0",
		"--actor", "asher:polity=bot:digger", "--actor", "brin:polity=bot:digger")
	first := p.find(heir)
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil { // the run listens for it
		t.Fatal(err)
	}
	wantText(t, p.wait(0), "stopped at step", "continue with: age resume "+db)
	age(t, 0, "", "replay", "--verify", db)

	p = launch(t, strings.NewReader(""), "resume", db, "--http", "127.0.0.1:0", "--action-timeout", "1s")
	c := &playtest.HTTP{T: t, URL: p.find(`HTTP at (\S+)`), Token: p.find(heir)}
	if c.Token == first {
		t.Error("the token outlived its run")
	}
	v := c.State() // attaches, and the world goes on
	for n := 0; len(v.Affordances) == 0 && n < 1000; n++ {
		time.Sleep(10 * time.Millisecond)
		v = c.State()
	}
	for i := range 3 {
		got := c.Act(fmt.Sprint(i), v.Step, "excavate", nil)
		if got.Status != "committed" {
			t.Fatal(got.Raw)
		}
		v = got.State
	}
	wantText(t, p.wait(0), "ended: the successors know what happened here")
	age(t, 0, "", "replay", "--verify", db)
	age(t, 0, "", "replay", "--verify", db, "--from-checkpoint")
	wantViews(t, viewsOf(t, db, "--reconstruct-views"), "verified_reconstructed", "asher", "brin", "heir_2")
	wantText(t, age(t, 0, "", "inspect", db), "asher: polity", "retired", "heir_2: successor", "driver token")
}

func TestNetworkUsage(t *testing.T) {
	bot := []string{"--actor", "p2:player=bot:greedy"}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--actor", "p1:player=mcp-stdio", "--actor", "p2:player=mcp-stdio"}, "only one actor can use mcp-stdio"},
		{[]string{"--actor", "p1:player=mcp-stdio", "--actor", "p2:player=cli"}, "needs the standard input"},
		{append([]string{"--actor", "p1:player=token:x"}, bot...), "neither --mcp-http nor --http"},
		{[]string{"--http", ":0", "--actor", "p1:player=token:same", "--actor", "p2:player=token:same"}, "have the same token"},
		{append([]string{"--actor", "p1:player=token:"}, bot...), "a token is made of"},
		{append([]string{"--actor", "p1:player=token:sec ret"}, bot...), "a token is made of"},
		{append([]string{"--actor", `p1:player=token:x"sec ret\"sec ret`}, bot...), "for flag -actor: actor \"p1:player\": a token is made of"},
		{append([]string{`---actor=p1:player=token:x" for sec ret`}, bot...), "bad flag syntax"},
		{append([]string{"--actor", "p1:player=http:localhost:1"}, bot...), "token:<bearer_token>"},
		{append([]string{"--actor", "p1:player=cli,model=x"}, bot...), "take a model"},
		{append([]string{"--actor", "p1:player=mcp-stdio,model="}, bot...), "needs a name"},
		{append([]string{"--action-timeout", "0s", "--actor", "p1:player=cli"}, bot...), "must be positive"},
		{append([]string{"--action-timeout", "soon", "--actor", "p1:player=cli"}, bot...), "invalid value"},
	} {
		db := filepath.Join(t.TempDir(), "u.db")
		out := age(t, 2, "", runArgs(append([]string{"--seed", "1", "--db", db}, tc.args...)...)...)
		wantText(t, out, tc.want)
		if strings.Contains(out, "sec ret") || strings.Contains(out, "same,") {
			t.Errorf("a token was printed:\n%s", out)
		}
		if left, _ := filepath.Glob(db + "*"); len(left) != 0 {
			t.Errorf("%v left %v", tc.args, left)
		}
	}
	// A port that is taken stops the run before it leaves a save file.
	db := filepath.Join(t.TempDir(), "p.db")
	wantText(t, age(t, 1, "", runArgs("--seed", "1", "--db", db, "--http", "256.0.0.1:1", "--actor", "p1:player=token:x", "--actor", "p2:player=bot:greedy")...), "256.0.0.1")
	if left, _ := filepath.Glob(db + "*"); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// People at the terminal must give reasons too when the run asks for them.
func TestRequireRationaleAtTheTerminal(t *testing.T) {
	db := filepath.Join(t.TempDir(), "w.db")
	out := age(t, 0, "1\n1\n\n\nit felt right\nquit\n", runArgs("--seed", "1", "--db", db, "--require-rationale", "--actor", "p1:player=cli", "--actor", "p2:player=bot:greedy")...)
	if n := strings.Count(out, "why (private)"); n != 3 {
		t.Errorf("asked %d times:\n%s", n, out)
	}
}

func TestRecordViewsInMemory(t *testing.T) {
	t.Chdir(t.TempDir())
	monbattle := filepath.Join(repository, "cartridges", "monbattle")
	args := append([]string{"run", monbattle, "--seed", "42", "--memory-only"}, bots...)
	if a, b := age(t, 0, "", args...), age(t, 0, "", append(args, "--record-views")...); hashes(a) != hashes(b) || hashes(a) == "" {
		t.Errorf("%s\n%s", a, b)
	}
	if left, _ := filepath.Glob("*"); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

var repository = func() string {
	dir, err := filepath.Abs("../..")
	if err != nil {
		panic(err)
	}
	return dir
}()
