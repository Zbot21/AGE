package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/internal/playtest"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/store"
)

// viewsOf exports the story and returns how the views of all actions were verified,
// by "actor status" and with the actions that were made for an actor left out.
func viewsOf(t *testing.T, db string, flags ...string) map[string]int {
	t.Helper()
	out := age(t, 0, "", append([]string{"story", "export", db, "--format", "jsonl"}, flags...)...)
	got := map[string]int{}
	for line := range strings.Lines(out) {
		var a struct {
			Type    string `json:"record_type"`
			Actor   string `json:"actor_id"`
			Model   string `json:"model_id"`
			Status  string `json:"view_verification"`
			Request string `json:"request_id"`
		}
		if !strings.HasPrefix(line, "{") { // the summary on the standard error output
			continue
		}
		if err := json.Unmarshal([]byte(line), &a); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		if a.Type == "action" && a.Model != engine.ModelDefault {
			got[a.Actor+" "+a.Status]++
			if a.Status != "verified_reconstructed" && a.Status != "verified_recorded" {
				t.Logf("%s of %s: %s", a.Request, a.Actor, a.Status)
			}
		}
	}
	return got
}

// wantViews wants the views of every actor's actions to have one status.
func wantViews(t *testing.T, got map[string]int, status string, actors ...string) {
	t.Helper()
	if len(got) != len(actors) {
		t.Errorf("got %v, want only %s of %v", got, status, actors)
	}
	for _, a := range actors {
		if got[a+" "+status] == 0 {
			t.Errorf("got %v, want %s of %s", got, status, a)
		}
	}
}

func sums(t *testing.T, db string) (out [2][32]byte) {
	t.Helper()
	for i, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(db + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) == 0 {
			t.Fatalf("%s is empty", db+suffix)
		}
		out[i] = sha256.Sum256(b)
	}
	return out
}

// Whatever reads the save file of a run that crashed sees what is only in its -wal,
// and leaves every byte as it was, so that it stays evidence.
func TestReadingACrashedRun(t *testing.T) {
	run := playtest.Record(t, 7, playtest.Duel(t), playtest.Trainers, engine.Options{})
	for i := range 60 { // each is a commit of its own
		run.Look("p1")
		run.Do("p1", fmt.Sprint("typo", i), "use_move", nil)
	}
	last := run.Bots("greedy", 5)
	dead := filepath.Join(t.TempDir(), "dead.db")
	for _, suffix := range []string{"", "-wal"} { // while the run has them open
		b, err := os.ReadFile(run.Path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dead+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run.Close()
	before := sums(t, dead)

	read := func() {
		t.Helper()
		r, err := store.OpenReadOnly(dead)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := r.InputsAfter(0, 1000)
		if err = errors.Join(err, r.Close()); err != nil || len(rows) < 60 {
			t.Errorf("%d inputs, %v", len(rows), err)
		}
		wantText(t, age(t, 0, "", "inspect", dead), fmt.Sprintf("step           %d", last))
		wantText(t, age(t, 0, "", "replay", "--verify", dead), fmt.Sprintf("verified steps 0 to %d", last))
		out := age(t, 0, "", "story", "export", dead, "--format=jsonl", "--reconstruct-views")
		wantText(t, out, `"typo59"`, fmt.Sprintf(`"to_step":%d`, last))
		age(t, 0, "", "story", "export", dead, "--strict-verify", "--include-rationales", "--include-channels")
		age(t, 0, "", "story", "diff", dead, dead)
		if after := sums(t, dead); after != before {
			t.Error("reading changed the save file")
		}
	}
	read()
	if os.Getuid() == 0 {
		return // may write anywhere
	}
	for _, f := range []string{dead + "-shm", dead + ".ageidx"} {
		os.Remove(f)
	}
	dir := filepath.Dir(dead)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	read()
	if left, _ := filepath.Glob(dead + "*"); len(left) != 2 {
		t.Errorf("found %v", left)
	}
}

func change(t *testing.T, db, query string) {
	t.Helper()
	b, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.Exec(query)
	if err = errors.Join(err, b.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestStoryExport(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "a.db")
	age(t, 0, "", append(runArgs("--seed", "42", "--db", db, "--record-views"), bots...)...)
	wantViews(t, viewsOf(t, db, "--reconstruct-views"), "verified_reconstructed", "p1", "p2")
	wantViews(t, viewsOf(t, db, "--verify-views"), "verified_recorded", "p1", "p2")
	wantViews(t, viewsOf(t, db), "", "p1", "p2")

	// The file is what the terminal gets.
	md := filepath.Join(dir, "new", "story.md")
	wantText(t, age(t, 0, "", "story", "export", db, "--from=2", "--to=5", "--out", md), "saved in "+md)
	if b, err := os.ReadFile(md); err != nil || string(b) != age(t, 0, "", "story", "export", db, "--from=2", "--to=5") {
		t.Errorf("%v\n%s", err, b)
	}
	if left, _ := os.ReadDir(filepath.Dir(md)); len(left) != 1 {
		t.Errorf("found %v", left)
	}

	for want, args := range map[string][]string{
		"story needs export or diff":  {"story"},
		"--format must be":            {"story", "export", db, "--format", "html"},
		"--min-salience must be":      {"story", "export", db, "--min-salience", "101"},
		"--from is after --to":        {"story", "export", db, "--from", "5", "--to", "4"},
		"--causal-depth must be":      {"story", "export", db, "--causal-depth", "-1"},
		"save file":                   {"story", "export"},
		"want exactly two save files": {"story", "diff", db},
	} {
		wantText(t, age(t, 2, "", args...), want)
	}
	before, _ := os.ReadFile(db)
	if err := os.Symlink(db, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{db, db + "-wal", db + "-shm", db + ".ageidx", filepath.Join(dir, "new", "..", "a.db"), filepath.Join(dir, "link")} {
		wantText(t, age(t, 2, "", "story", "export", db, "--out", out), "--out would overwrite")
		wantText(t, age(t, 2, "", "story", "diff", db, db, "--out", out), "--out would overwrite")
	}
	if after, _ := os.ReadFile(db); !bytes.Equal(before, after) {
		t.Error("the save file changed")
	}
	age(t, 1, "", "story", "export", filepath.Join(dir, "none.db"))
	if _, err := os.Stat(filepath.Join(dir, "none.db")); err == nil {
		t.Error("a save file appeared")
	}

	// A view that cannot be made again is no proof of anything. One that contradicts
	// its own hash is, but only --strict-verify fails for it.
	change(t, db, `UPDATE input_log SET observed_view_hash = zeroblob(32) WHERE observed_view_hash IS NOT NULL AND actor_id = 'p1'`)
	if got := viewsOf(t, db, "--reconstruct-views", "--strict-verify"); len(got) != 2 || got["p1 not_reproduced"] == 0 || got["p2 verified_reconstructed"] == 0 {
		t.Errorf("got %v", got)
	}
	change(t, db, `UPDATE actor_views SET snapshot_zstd = (SELECT snapshot_zstd FROM actor_views WHERE step = 1 AND actor_id = 'p2') WHERE step = 0 AND actor_id = 'p2'`)
	if got := viewsOf(t, db, "--verify-views"); got["p2 mismatch"] != 1 {
		t.Errorf("got %v", got)
	}
	for _, format := range []string{"md", "jsonl"} {
		wantText(t, age(t, 1, "", "story", "export", db, "--strict-verify", "--format", format), "1 stored views contradict")
	}
}

func TestStoryDiff(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	age(t, 0, "", append(runArgs("--seed", "42", "--db", a), bots...)...)
	age(t, 0, "", "fork", a, "--step", "3", "--out", b, "--note", "what if ember were hotter")
	next := copyCartridge(t)
	edit(t, next, "data.star", `"power": 16, "burn_chance"`, `"power": 60, "burn_chance"`)
	age(t, 0, "", "resume", b, "--cartridge", next)
	wantText(t, age(t, 0, "", "story", "diff", a, b), "what if ember were hotter", "- Rules: monbattle 1.0.0")
	out := filepath.Join(dir, "diff.jsonl")
	age(t, 0, "", "story", "diff", a, b, "--format", "jsonl", "--out", out)
	if text, err := os.ReadFile(out); err != nil || !strings.HasPrefix(string(text), `{"record_type":"diff_meta"`) {
		t.Errorf("%v\n%s", err, text)
	}
	other := filepath.Join(dir, "c.db")
	age(t, 0, "", append(runArgs("--seed", "43", "--db", other), bots...)...)
	age(t, 1, "", "story", "diff", a, other)
}

// Mafia closes with game_end, changes roles as players die, and has hooks and votes
// between what people do and what comes of it.
func TestStoryOfMafia(t *testing.T) {
	db := filepath.Join(t.TempDir(), "m.db")
	args := []string{"run", "../../cartridges/mafia", "--seed", "7", "--db", db}
	var players []string
	for i := range 7 {
		p := fmt.Sprint("p", i+1)
		players = append(players, p)
		args = append(args, "--actor", p+":player=bot:heuristic")
	}
	age(t, 0, "", args...)
	wantViews(t, viewsOf(t, db, "--reconstruct-views", "--strict-verify"), "verified_reconstructed", players...)

	deaths, traced := 0, 0
	for line := range strings.Lines(age(t, 0, "", "story", "export", db, "--format=jsonl", "--min-salience=0", "--include-channels")) {
		var rec struct {
			Type    string `json:"record_type"`
			Outcome struct{ Source, Outcome, Reason string }
			Changes []struct{ Role string } `json:"role_transitions"`
			Beat    string                  `json:"type"`
			By      []any                   `json:"triggered_by"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		switch {
		case rec.Type == "meta" && (rec.Outcome.Source != "game_end" || rec.Outcome.Outcome == "" || rec.Outcome.Reason == ""):
			t.Errorf("the outcome is %+v", rec.Outcome)
		case rec.Type == "actor" && len(rec.Changes) > 0:
			deaths++
		case rec.Beat == "game_end":
			traced = len(rec.By)
		}
	}
	if deaths < 2 || traced == 0 {
		t.Errorf("%d players changed role, and the end goes back to %d actions", deaths, traced)
	}
	wantText(t, age(t, 0, "", "story", "export", db), "# mafia", "- caused by\n", "**game\\_end**")
}
