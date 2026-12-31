package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

const monbattle = "../../cartridges/monbattle"

// age runs a command and wants its exit code; it returns all output.
func age(t *testing.T, code int, in string, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if got := run(args, strings.NewReader(in), &out, &errOut); got != code {
		t.Fatalf("age %s: exit %d, want %d\n%s%s", strings.Join(args, " "), got, code, out.String(), errOut.String())
	}
	return out.String() + errOut.String()
}

func wantText(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("no %q in:\n%s", p, text)
		}
	}
}

func hashes(out string) string {
	return strings.Join(regexp.MustCompile(`(state|events)_hash +[0-9a-f]{64}`).FindAllString(out, -1), "\n")
}

var bots = []string{"--actor", "p1:player=bot:greedy", "--actor", "p2:player=bot:greedy"}

func runArgs(more ...string) []string { return append([]string{"run", monbattle}, more...) }

func TestRunReplayInspectFork(t *testing.T) {
	db := filepath.Join(t.TempDir(), "new", "a.db")
	out := age(t, 0, "", append(runArgs("--seed", "42", "--db", db, "--checkpoint-every", "3"), bots...)...)
	wantText(t, out, "ended: p", "saved in "+db)
	if mem := age(t, 0, "", append(runArgs("--memory-only", "--seed=42"), bots...)...); hashes(mem) != hashes(out) || hashes(out) == "" {
		t.Errorf("in memory:\n%s\non disk:\n%s", mem, out)
	}
	if lazy := age(t, 0, "", append(runArgs("--seed=42", "--db", db+"2", "--flush-every", "50"), bots...)...); hashes(lazy) != hashes(out) {
		t.Errorf("flushing rarely:\n%s", lazy)
	}
	wantText(t, age(t, 1, "", append(runArgs("--seed", "1", "--db", db), bots...)...), "exist") // never overwritten

	before, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, age(t, 0, "", "replay", "--verify", db), "verified steps 0 to", "every state_hash and events_hash matches")
	wantText(t, age(t, 0, "", "replay", db, "--from-checkpoint", "--verify"), "verified steps 13 to 13 (1 steps")
	every := db + "3" // a checkpoint at the very last step proves nothing by itself
	age(t, 0, "", append(runArgs("--seed", "42", "--db", every, "--checkpoint-every", "1"), bots...)...)
	wantText(t, age(t, 0, "", "replay", every, "--from-checkpoint", "--verify"), "verified steps 13 to 13 (1 steps")
	info := age(t, 0, "", "inspect", db)
	wantText(t, info, "run_id", "step", "time", "hash_version   AGE_MERKLE16_V1", "world_seed     42", "from step 0: monbattle 1.0.0, hash ", "engine "+engine.EngineVersion,
		"starlark "+starlark.Version, "p1: player, driver bot:greedy", "entities       9", "relations      8", "events", "(0 pending actions)")
	for _, h := range strings.Split(hashes(out), "\n") {
		wantText(t, info, strings.Fields(h)[1])
	}
	if strings.Contains(info, "parent_run_id") {
		t.Error("a first run has a parent")
	}
	after, err := os.ReadFile(db)
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("reading commands changed the save file: %v", err)
	}

	fork := filepath.Join(t.TempDir(), "forks", "f.db")
	age(t, 0, "", "fork", db, "--step", "4", "--out", fork, "--note", "what if\x1b[2J")
	info = age(t, 0, "", "inspect", fork)
	wantText(t, info, "parent_run_id", "fork_step      4", `fork_note      "what if\x1b[2J"`, "step           4 ")
	if out2 := age(t, 0, "", "resume", fork); hashes(out2) != hashes(out) { // same choices, same end
		t.Errorf("the fork ended as\n%s", out2)
	}
	age(t, 0, "", "replay", "--verify", fork)
	wantText(t, age(t, 1, "", "fork", db, "--step", "999", "--out", fork+"2"), "999")
	if _, err := os.Stat(fork + "2"); err == nil {
		t.Error("a failed fork left a file")
	}
	wantText(t, age(t, 1, "", "fork", db, "--step", "1", "--out", fork), "exist")
}

func TestAuditModes(t *testing.T) {
	dir := t.TempDir()
	var want, wantFork string
	for _, mode := range []string{"", "zstd", "full", "off", "off, without checkpoints"} {
		db := filepath.Join(dir, "m"+mode+".db")
		args := runArgs("--seed", "42", "--db", db, "--checkpoint-every", "3")
		name, _, none := strings.Cut(mode, ",")
		if none {
			args[len(args)-1] = "0"
		}
		if name != "" {
			args = append(args, "--audit-mode="+name)
		}
		out := hashes(age(t, 0, "", append(args, bots...)...))
		wantText(t, age(t, 0, "", "replay", "--verify", db), "every state_hash")
		fork := db + ".fork"
		age(t, 0, "", "fork", db, "--step", "5", "--out", fork)
		at := hashes(age(t, 0, "", "inspect", fork))
		age(t, 0, "", "replay", "--verify", fork)
		if end := hashes(age(t, 0, "", "resume", fork, "--audit-mode", "off")); end != out {
			t.Errorf("%q: the fork ended as\n%s\nnot\n%s", mode, end, out)
		}
		age(t, 0, "", "replay", "--verify", fork)
		age(t, 0, "", "fork", fork, "--step", "7", "--out", fork+"2") // half with deltas, half without
		if want == "" {
			want, wantFork = out, at
		}
		if out != want || at != wantFork || out == "" || at == "" {
			t.Errorf("%q: hashes\n%s\n%s\nnot\n%s\n%s", mode, out, at, want, wantFork)
		}
		s, err := sql.Open("sqlite", db)
		if err != nil {
			t.Fatal(err)
		}
		var typ string
		var size int
		err = s.QueryRow(`SELECT typeof(mutations), SUM(length(mutations)) FROM engine_audit_log WHERE mutations IS NOT NULL`).Scan(&typ, &size)
		if s.Close(); err != nil || (typ == "blob") != (name == "" || name == "zstd") || (size == 0) != (name == "off") {
			t.Errorf("%q: %d bytes of %s, %v", mode, size, typ, err)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "age run <cartridge_dir>"},
		{[]string{"fly"}, "age run <cartridge_dir>"},
		{runArgs("--memory-only", "--actor", "p1:player=cli"), "--seed is required"},
		{runArgs("--seed", "1", "--memory-only", "--db", "x"), "exclude each other"},
		{runArgs("--seed", "1"), "at least one --actor"},
		{runArgs("--seed", "1", "--actor", "p1=cli"), "<id>:<role>=<driver>"},
		{runArgs("--seed", "1", "--actor", "p1:player=llm"), "unknown driver"},
		{runArgs("--seed", "-1", "--actor", "p1:player=cli"), "invalid value"},
		{runArgs("--seed", "1", "--flush-every", "0", "--actor", "p1:player=cli"), "at least 1"},
		{runArgs("--seed", "1", "--audit-mode", "gzip", "--actor", "p1:player=cli"), "zstd, full or off"},
		{runArgs("--seed", "1", "--actor", "p1:player=cli", "--config", "x", "--config-json", "{}"), "exclude each other"},
		{runArgs("--seed", "1", "--actor", "p1:player=cli", "--config-json", `{"n": 1.5}`), "float"},
		{runArgs("--seed", "1", "--actor", "p1:player=cli", "--config-json", `[1]`), "JSON object"},
		{runArgs("more", "--seed", "1", "--actor", "p1:player=cli"), "exactly one"},
		{[]string{"replay", "x.db"}, "needs --verify"},
		{[]string{"fork", "x.db", "--out", "y"}, "needs --step and --out"},
		{[]string{"inspect"}, "exactly one"},
	} {
		wantText(t, age(t, 2, "", tc.args...), tc.want)
	}
	wantText(t, age(t, 0, "", "help"), "age inspect <db>")
	wantText(t, age(t, 0, "", "run", "--help"), "age inspect <db>")

	missing := filepath.Join(t.TempDir(), "none.db")
	for _, args := range [][]string{{"inspect", missing}, {"replay", "--verify", missing}, {"resume", missing}, {"fork", missing, "--step", "0", "--out", missing + "2"}} {
		age(t, 1, "", args...)
		if _, err := os.Stat(missing); err == nil {
			t.Fatalf("%v created a save file", args)
		}
	}
	bad := filepath.Join(t.TempDir(), "bad.db")
	wantText(t, age(t, 1, "", runArgs("--seed", "1", "--db", bad, "--actor", "p1:player=bot:greedy")...), "exactly two") // fails in init
	if left, _ := filepath.Glob(bad + "*"); len(left) != 0 {
		t.Errorf("a run that could not start left %v", left)
	}
	wantText(t, age(t, 1, "", append(runArgs("--seed", "1", "--db", bad), "--actor", "p1:player=bot:genius", "--actor", "p2:player=cli")...), `no bot "genius"`)
	if _, err := os.Stat(bad); err == nil {
		t.Error("a run that could not start left a save file")
	}
}

func TestInteractive(t *testing.T) {
	db := filepath.Join(t.TempDir(), "i.db")
	seats := []string{"--actor", "p1:player=cli", "--actor", "p2:player=bot:greedy", "--actor", "ref:dm=cli"}
	script := strings.Join([]string{
		"dance", "7", "use_move", "nonsense", "1", "to test it", // p1, with two typos and one bad argument
		"override_prop", "mon_4", "hp", "x", "-3", "999", "", // too much hp: refused by the rules
		"override_prop", "mon_4", "2", "1", "make it burn", // a monster by name, a property by number
		"", // the referee is done and the turn runs
		"quit",
	}, "\n") + "\n"
	out := age(t, 0, script, append(runArgs("--seed", "1", "--db", db), seats...)...)
	wantText(t, out, "there is no choice dance", "there is no choice 7", "choose a number or a name from the list", "want a whole number in range", "rejected: hp must be 1 to",
		"=== p1 (player) | step 0, time 0 ===", "=== p1 (player) | step 3, time 1 ===", "#1 [t0]", "used_move", "continue with: age resume "+db, "  committed")

	// Hot seat: what is shown to p1 has nothing from the referee's screen.
	for _, part := range strings.Split(out, "\n=== ")[1:] {
		if who, _, _ := strings.Cut(part, " "); who == "p1" && (strings.Contains(part, "mon_5") || strings.Contains(part, "overridden")) {
			t.Errorf("p1 was shown:\n%s", part)
		}
	}
	info := age(t, 0, "", "inspect", db)
	wantText(t, info, "p1: player, driver cli", "ref: dm, driver cli")
	age(t, 0, "", "replay", "--verify", db)

	b, err := store.OpenSQLite(db, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := b.InputsAfter(0, 100)
	b.Close()
	if err != nil {
		t.Fatal(err)
	}
	notes := map[string]bool{}
	for _, r := range rows {
		if r.ModelID == "human:cli" {
			notes[r.ActorID+" "+r.Rationale] = r.ObservedViewHash != nil
		}
	}
	if !notes["p1 to test it"] || !notes["ref make it burn"] {
		t.Errorf("logged %v", notes)
	}

	// The referee forces a turn while p1 decides nothing; then bots finish it.
	out = age(t, 0, "\nforce\n", "resume", db)
	wantText(t, out, "resumed at step 3, time 1", "step 4, time 2", "stopped at step 4, time 2")
	age(t, 0, "", "replay", "--verify", db)
	out = age(t, 0, "", "resume", db, "--actor", "p1:player=bot:greedy", "--actor", "ref:dm=cli")
	wantText(t, out, "stopped at step 4") // the referee is still asked, and the input has ended
	out = age(t, 0, strings.Repeat("\n", 100), "resume", db, "--actor", "p1:player=bot:greedy")
	wantText(t, out, "ended: ", "=== ref (dm) | the end ===", "match_over")
	age(t, 0, "", "replay", "--verify", db)
	before := age(t, 0, "", "inspect", db)
	wantText(t, age(t, 0, "", "resume", db), "ended: ")
	if after := age(t, 0, "", "inspect", db); after != before {
		t.Errorf("looking at a finished run changed it:\n%s\n%s", before, after)
	}
	wantText(t, age(t, 1, "", "resume", db, "--actor", "p1:player=bot:genius"), `no bot "genius"`)
}

func copyCartridge(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cart")
	if err := os.CopyFS(dir, os.DirFS(monbattle)); err != nil {
		t.Fatal(err)
	}
	return dir
}

func edit(t *testing.T, dir, file, old, new string) {
	t.Helper()
	p := filepath.Join(dir, file)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), old) != 1 {
		t.Fatalf("%s does not have exactly one %q", file, old)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResumeAndUpgrade(t *testing.T) {
	// p1 moves, p2 decides later and the referee adds a hazard: a move is pending
	// and an event queued.
	db := filepath.Join(t.TempDir(), "m.db")
	age(t, 0, "1\n1\n\n\ninject_hazard\nlava\n2\n\nquit\n", runArgs("--seed", "3", "--db", db, "--actor", "p1:player=cli", "--actor", "p2:player=cli", "--actor", "ref:dm=cli")...)
	wantText(t, age(t, 0, "", "inspect", db), "(1 pending actions)", "scheduled      1", "step           1 (dm)")

	// Without the hook that a queued event names, the upgrade is refused.
	broken := copyCartridge(t)
	edit(t, broken, "cartridge.star", `, hook("hazard_expires", hazard_expires)`, "")
	wantText(t, age(t, 1, "", "resume", db, "--cartridge", broken), "hazard_expires")
	info := age(t, 0, "", "inspect", db)
	if strings.Count(info, "from step") != 1 || !strings.Contains(info, "(1 pending actions)") {
		t.Errorf("the refused upgrade left:\n%s", info)
	}

	// Neither does a mistake in the seats let half an upgrade through.
	botless := copyCartridge(t)
	edit(t, botless, "cartridge.star", `bots = {"greedy": greedy},`, "")
	for want, args := range map[string][]string{
		"no actor":        {"--cartridge", monbattle, "--actor", "p9:player=cli"},
		"has the role":    {"--cartridge", monbattle, "--actor", "p1:dm=cli"},
		"seated twice":    {"--cartridge", monbattle, "--actor", "p1:player=cli", "--actor", "p1:player=cli"},
		`no bot "greedy"`: append([]string{"--cartridge", botless}, bots...),
	} {
		wantText(t, age(t, 1, "", append([]string{"resume", db}, args...)...), want)
	}
	if now := age(t, 0, "", "inspect", db); now != info {
		t.Errorf("refused upgrades changed\n%s\nto\n%s", info, now)
	}

	next := copyCartridge(t)
	edit(t, next, "cartridge.star", `version = "1.0.0",`, "version = \"1.1.0\",\n    on_migrate = on_migrate,")
	edit(t, next, "cartridge.star", "\ncartridge(\n", `
def on_migrate(ctx, world):
    return [mut.set_prop(ARENA, "weather", "storm"), evt.public("rules_changed", {"version": "1.1.0"})]

cartridge(
`)
	out := age(t, 0, "", "resume", db, "--cartridge", next) // everybody leaves at once
	wantText(t, out, "weather=storm", "rules_changed")
	info = age(t, 0, "", "inspect", db)
	wantText(t, info, "from step 0: monbattle 1.0.0", "monbattle 1.1.0", "(1 pending actions)", "scheduled      1")
	age(t, 0, "", "replay", "--verify", db)
	age(t, 0, "", "replay", "--verify", "--from-checkpoint", db)

	// Without --cartridge it goes on under the new rules, with the pending move.
	out = age(t, 0, strings.Repeat("\n", 100), append([]string{"resume", db}, bots...)...)
	wantText(t, out, "ended: ", "by=storm", "hazard_gone")
	age(t, 0, "", "replay", "--verify", db)
}

func TestReplayRefusesOtherVersions(t *testing.T) {
	db := filepath.Join(t.TempDir(), "v.db")
	age(t, 0, "", append(runArgs("--seed", "5", "--db", db), bots...)...)
	tamper := func(column, value string) (old string) {
		t.Helper()
		raw, err := sql.Open("sqlite", db)
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		if err := raw.QueryRow("SELECT " + column + " FROM cartridge_versions").Scan(&old); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec("UPDATE cartridge_versions SET "+column+" = ?", value); err != nil {
			t.Fatal(err)
		}
		return old
	}
	for _, column := range []string{"engine_version", "starlark_version"} {
		old := tamper(column, "0.0.1-other")
		out := age(t, 1, "", "replay", "--verify", db)
		wantText(t, out, "0.0.1-other")
		if strings.Contains(out, "verified") {
			t.Errorf("%s: %s", column, out)
		}
		age(t, 0, "", "inspect", db) // looking is always allowed
		tamper(column, old)
		age(t, 0, "", "replay", "--verify", db)
	}

	raw, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("UPDATE steps SET events_hash = ? WHERE step = 3", bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	wantText(t, age(t, 1, "", "replay", "--verify", db), "step 3")
}

func TestReplayOfFirstStepOnly(t *testing.T) {
	db := filepath.Join(t.TempDir(), "z.db")
	age(t, 0, "", runArgs("--seed", "1", "--db", db, "--actor", "p1:player=cli", "--actor", "p2:player=cli")...)
	wantText(t, age(t, 0, "", "replay", "--verify", "--from-checkpoint", db), "verified steps 0 to 0 (1 steps")
}

// Text written by other players cannot act on the terminal.
func TestTerminalEscapes(t *testing.T) {
	dir := t.TempDir()
	src := `
def g(world, pending, controls):
    return gate.wait({"a": ["shout"]}) if not pending else gate.run("talk", 0, requests = pending)
def shout(ctx, world, args):
    return [evt.public("shouted", args), mut.set_prop("e_a", "said", args["text"])]
def v(ctx, world):
    return lens.view(entities = world.entities_by_kind("person"))
cartridge(name = "shout", version = "1", check_gate = g, project_view = v, init = lambda ctx, world: mut.create("e_a", "person"),
    verbs = [verb("shout", shout, roles = ["p"], params = [param.string("text"), param.bool("loud", required = False), param.int("n", min = 1, max = 3, required = False)])])
`
	if err := os.WriteFile(filepath.Join(dir, "cartridge.star"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	out := age(t, 0, "1\n\nhi \x1b[2J\nperhaps\ny\n5\n\n\n", "run", dir, "--seed", "1", "--memory-only", "--actor", "a:p=cli")
	wantText(t, out, "a value is required", "want yes or no", "want a whole number", `text="hi \x1b[2J"`, `said="hi \x1b[2J"`, "loud=true")
	out = age(t, 0, "1\nhi loud=true said=no\n\n\n\n", "run", dir, "--seed", "1", "--memory-only", "--actor", "a:p=cli")
	wantText(t, out, `text="hi loud=true said=no"`)
	if strings.ContainsRune(out, '\x1b') {
		t.Error("an escape reached the terminal")
	}
}

// TestConfig gives a cartridge its options in both ways, and finds them in the
// save file again.
func TestConfig(t *testing.T) {
	const options = `{"max_rounds": 2, "enable_framer": true, "detective_sanity": "insane", "fixed_roles":
		{"p1": "mafia", "p2": "framer", "p3": "doctor", "p4": "detective", "p5": "villager", "p6": "villager", "p7": "villager"}}`
	dir := t.TempDir()
	file, db := filepath.Join(dir, "options.json"), filepath.Join(dir, "a.db")
	if err := os.WriteFile(file, []byte(options), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "../../cartridges/mafia", "--seed", "3"}
	for i := range 7 {
		args = append(args, "--actor", fmt.Sprintf("p%d:player=bot:heuristic", i+1))
	}
	out := age(t, 0, "", append(args, "--db", db, "--config", file)...)
	if same := age(t, 0, "", append(args, "--memory-only", "--config-json", options)...); hashes(same) != hashes(out) {
		t.Errorf("from a file:\n%s\nfrom the command line:\n%s", out, same)
	}
	if other := age(t, 0, "", append(args, "--memory-only")...); hashes(other) == hashes(out) {
		t.Error("the options change nothing")
	}
	wantText(t, age(t, 0, "", "replay", "--verify", db), "every state_hash and events_hash matches")
	stored(t, db, func(b *store.SQLite) {
		versions, err := b.Versions()
		if err != nil {
			t.Fatal(err)
		}
		got, err := starlark.Config(versions[0].Bundle)
		if err != nil {
			t.Fatal(err)
		}
		if got["max_rounds"].Int64 != 2 || !got["enable_framer"].Bool || got["fixed_roles"].Map["p2"].String != "framer" {
			t.Errorf("the save file has the options %v", got)
		}
	})
	wantText(t, age(t, 1, "", append(args, "--db", db+"2", "--config-json", `{"max_round": 2}`)...), "unknown config max_round")
	if _, err := os.Stat(db + "2"); err == nil {
		t.Error("a run that could not start left a save file")
	}
}
