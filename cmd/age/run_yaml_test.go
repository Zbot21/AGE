package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Zbot21/AGE/pkg/store"
)

const scarredWorld = "../../cartridges/scarred_world"

func TestFlagConfigAndConfigJSON(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "low_ore.json")
	if err := os.WriteFile(cfgFile, []byte(`{"ore": 200}`), 0o600); err != nil {
		t.Fatal(err)
	}

	db1 := filepath.Join(dir, "c1.sqlite")
	db2 := filepath.Join(dir, "c2.sqlite")
	// Use scarred_world with ore: 200 via --config and --config-json; verify identical state hashes!
	// Both polities use bot:digger, run until heir_2 spawns (with no driver for heir_2 -> wait/error?
	// Wait: without network, cli.Play stops with "who has no driver" once heir_2 spawns — which is AFTER
	// all rise steps! Even simpler: run monbattle with --config-json '{"weather": "sandstorm"}'!).
	out1 := age(t, 0, "", "run", monbattle, "--seed", "42", "--db", db1, "--config-json", `{"weather":"storm"}`,
		"--actor", "p1:player=bot:greedy", "--actor", "p2:player=bot:greedy")
	wantText(t, out1, "ended: ")
	age(t, 0, "", "replay", "--verify", db1)

	cfgWeather := filepath.Join(dir, "weather.json")
	if err := os.WriteFile(cfgWeather, []byte(`{"weather":"storm"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out2 := age(t, 0, "", "run", monbattle, "--seed", "42", "--db", db2, "--config", cfgWeather,
		"--actor", "p1:player=bot:greedy", "--actor", "p2:player=bot:greedy")
	if hashes(out1) != hashes(out2) {
		t.Errorf("--config and --config-json diverged:\n%s\nvs\n%s", out1, out2)
	}
	// Compare against default clear weather to prove config actually took effect!
	outDefault := age(t, 0, "", "run", monbattle, "--seed", "42", "--memory-only",
		"--actor", "p1:player=bot:greedy", "--actor", "p2:player=bot:greedy")
	if hashes(out1) == hashes(outDefault) {
		t.Errorf("expected weather=storm config to change state hashes vs default clear weather")
	}

	// Reject floats strictly in --config-json!
	wantText(t, age(t, 2, "", "run", scarredWorld, "--seed", "42", "--memory-only", "--config-json", `{"ore": 200.5}`,
		"--actor", "asher:polity=bot:digger", "--actor", "brin:polity=bot:digger"), "floating-point")
	// Reject using both --config and --config-json.
	wantText(t, age(t, 2, "", "run", monbattle, "--seed", "42", "--memory-only", "--config", cfgWeather, "--config-json", `{}`,
		"--actor", "p1:player=bot:greedy", "--actor", "p2:player=bot:greedy"), "exclude each other")

	// Also verify scarred_world with --config {"ore": 200} via declarative YAML passes replay --verify.
	db3 := filepath.Join(dir, "scarred_200.sqlite")
	yamlPath := filepath.Join(dir, "scarred.yaml")
	absScarred, _ := filepath.Abs(scarredWorld)
	relScarred, _ := filepath.Rel(dir, absScarred)
	yamlContent := fmt.Sprintf(`
version: 1
cartridge: %s
save: ./scarred_200.sqlite
seed: 42
config:
  ore: 200
stop:
  max_steps: 4
seats:
  asher: { role: polity, backend: bot:digger }
  brin:  { role: polity, backend: bot:digger }
`, relScarred)
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatal(err)
	}
	out3 := age(t, 0, "", "run", yamlPath)
	wantText(t, out3, "paused at step 4")
	age(t, 0, "", "replay", "--verify", db3)
	// Verify deposit still has ore > 0 at step 4 (since initial ore was 200, not 120!).
	b, err := store.OpenSQLite(db3, store.SQLiteOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	st, err := b.LoadState()
	b.Close()
	if err != nil {
		t.Fatal(err)
	}
	dep, ok := store.NewOverlay(st.Graph).GetEntity("deposit")
	if !ok || dep.Props["ore"].Int64 <= 100 {
		t.Errorf("expected ore > 100 after 4 steps from ore=200, got %+v", dep)
	}
}

func TestCLIValidateSkipProbeAndOverridePlayerRunners(t *testing.T) {
	dir := t.TempDir()
	absMon, _ := filepath.Abs(monbattle)
	relMon, _ := filepath.Rel(dir, absMon)

	// Start a dummy local endpoint that responds to GET /models with 200 (0 tokens burned).
	var probes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes++
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()

	yamlPath := filepath.Join(dir, "match.yaml")
	yamlContent := fmt.Sprintf(`
version: 1
cartridge: %s
save: ./match.sqlite
seed: 42
backends:
  local:
    kind: openai-compat
    base_url: %s/v1
seats:
  p1: { role: player, backend: local, model: qwen3:32b }
  p2: { role: player, backend: local, model: qwen3:32b }
  ref: { role: dm, backend: external, act_when: manual }
`, relMon, srv.URL)
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. --validate probes endpoint and succeeds.
	out := age(t, 0, "", "run", "--validate", yamlPath)
	wantText(t, out, "valid: cartridge monbattle 1.0.0", "1 endpoints probed")
	if probes != 1 {
		t.Errorf("expected 1 reachability probe, got %d", probes)
	}

	// 2. --validate with dead endpoint fails unless --skip-probe is passed.
	deadYAML := filepath.Join(dir, "dead.yaml")
	deadContent := strings.Replace(yamlContent, srv.URL, "http://127.0.0.1:1", 1)
	if err := os.WriteFile(deadYAML, []byte(deadContent), 0o600); err != nil {
		t.Fatal(err)
	}
	wantText(t, age(t, 1, "", "run", "--validate", deadYAML), "unreachable")
	wantText(t, age(t, 0, "", "run", "--validate", "--skip-probe", deadYAML), "valid: cartridge monbattle")

	// 2b. Plain `age run <world.yaml>` (without --validate) MUST also fail fast on an
	// unreachable provider or missing api_key_env instead of silently playing default moves!
	wantText(t, age(t, 1, "", "run", deadYAML, "--memory-only"), "unreachable")
	missingKeyYAML := filepath.Join(dir, "missing_key.yaml")
	missingKeyContent := strings.Replace(yamlContent, "base_url:", "api_key_env: MISSING_KEY_FOR_AGE_TEST\n    base_url:", 1)
	if err := os.WriteFile(missingKeyYAML, []byte(missingKeyContent), 0o600); err != nil {
		t.Fatal(err)
	}
	wantText(t, age(t, 1, "", "run", missingKeyYAML, "--memory-only"), "MISSING_KEY_FOR_AGE_TEST")
	// 2c. Bot-only override MUST succeed even when the YAML defines providers whose api_key_env is unset!
	wantText(t, age(t, 0, "", "run", missingKeyYAML, "--override-player-runners", "bot:greedy", "--memory-only"), "ended: ")

	// 3. --override-player-runners bot:greedy replaces ONLY non-external player seats,
	// NEVER clobbering external DM seat (token is minted & printed), and completes match!
	outOverride := age(t, 0, "", "run", yamlPath, "--override-player-runners", "bot:greedy")
	wantText(t, outOverride, "token of ref (role dm):", "ended: ", "saved in ")
	dbPath := filepath.Join(dir, "match.sqlite")
	age(t, 0, "", "replay", "--verify", dbPath)

	// 4. --override-player-runners with nonexistent bot fails cleanly.
	wantText(t, age(t, 1, "", "run", yamlPath, "--override-player-runners", "bot:nonexistent", "--memory-only"), `no bot "nonexistent"`)

	// 5. Resume mismatch checks (seed & config).
	mismatchSeed := filepath.Join(dir, "mismatch_seed.yaml")
	if err := os.WriteFile(mismatchSeed, []byte(strings.Replace(yamlContent, "seed: 42", "seed: 99", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	wantText(t, age(t, 1, "", "run", "--resume", dbPath, mismatchSeed), "resume seed mismatch")

	mismatchCfg := filepath.Join(dir, "mismatch_cfg.yaml")
	if err := os.WriteFile(mismatchCfg, []byte(strings.Replace(yamlContent, "seed: 42", "seed: 42\nconfig:\n  weather: storm", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	wantText(t, age(t, 1, "", "run", "--resume", dbPath, mismatchCfg), "resume config mismatch")
}
