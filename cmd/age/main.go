// Command age runs, resumes, verifies, forks and inspects simulations.
package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
	"github.com/Zbot21/AGE/pkg/transport/cli"
)

const usage = `age runs deterministic simulations from cartridges.

  age run <cartridge_dir> --seed N [--db path | --memory-only] [--flush-every N]
          [--checkpoint-every N] [--audit-mode zstd|full|off]
          [--config <path.json> | --config-json <json>]
          --actor <id>:<role>=<driver> ... [network flags]
  age run <world.yaml> [--validate [--skip-probe]] [--resume <save.sqlite>]
          [--override-player-runners bot:<name>] [--keep-workdirs] [--memory-only]
  age resume <db> [--cartridge <dir>] [--actor <id>:<role>=<driver> ...]
          [--flush-every N] [--checkpoint-every N] [--audit-mode zstd|full|off]
          [network flags]
  age replay --verify <db> [--from-checkpoint]
  age fork <db> --step N --out <new_db> [--note "..."]
  age inspect <db>
  age story export <db> [--format md|jsonl] [--from N] [--to N] [--min-salience N]
          [--include-rationales] [--include-channels] [--causal-depth N]
          [--verify-views] [--reconstruct-views] [--strict-verify] [--out <file>]
  age story diff <db> <forked_db> [--format md|jsonl] [--min-salience N] [--out <file>]
  age studio <db> [--addr <addr>] [--cache-budget 512M] [--follow] [--compare <forked_db>]
          [--viewports-dir <dir>] [--dm-http <url> --dm-token <bearer_token>]

Drivers: cli (a person at this terminal), bot:<name> (a bot of the cartridge),
mcp-stdio (one MCP client, over standard input and output) and
token:<bearer_token> (a client that sends this token over MCP or HTTP). The last
two take ",model=<model_id>", which is noted in the save file.

Network flags of run and resume:
  --mcp-http <addr>        serve MCP (Streamable HTTP) to token actors
  --http <addr>            serve the HTTP and SSE API to token actors
  --action-timeout <dur>   how long a call waits for the others (30s)
  --mcp-dynamic-enums      put the legal choices of the moment in the tool schemas
  --require-rationale      refuse actions that do not say why
  --record-views           save every view an actor is shown

--audit-mode says how the save file keeps the changes of each step: compressed
(zstd, the default), as plain JSON (full) or not at all (off). The smaller file of
off makes fork replay the inputs from the checkpoint before the step.

story export writes what happened, hidden roles and rationales included, as Markdown
to read (md) or one JSON record per line (jsonl). Events below --min-salience (50)
are left out. --verify-views compares the hash of what each actor saw with the views
that --record-views kept, --reconstruct-views with the views rebuilt from the rules,
and --strict-verify fails if a kept view contradicts its own hash. story diff compares
a run with a fork of it. Both keep an index in <db>.ageidx, which may be deleted;
story, studio, inspect, fork and replay never change a save file.

studio serves a page at --addr (127.0.0.1:8090) to look through a run step by step, as
the raw world or through the eyes of one actor. --follow keeps up with a run that is
still going on, and --compare puts a fork beside it. --cache-budget bounds the memory
for rebuilt worlds. --viewports-dir holds <cartridge>/hints.js and
<cartridge>/viewport.js, which run in a sandbox. --dm-http and --dm-token, the --http
address of a live run and the token of a dm in it, let the page act as that dm.

--config and --config-json give the cartridge its options, as a JSON object
without fractions. They are saved with the run; what they may say is up to the
cartridge.

run without --db saves to <cartridge>-<seed>.sqlite in the current directory.
resume seats every actor as before, except those named by --actor. Tokens are not
saved: an actor who played with one gets a new token, which resume prints. With
--mcp-http or --http, so does an actor whom the rules spawn while the run goes on.
`

const defaultCheckpointEvery = 100

// errUsage marks mistakes in the command line.
var errUsage = errors.New("usage")

func usagef(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errUsage, fmt.Sprintf(format, a...))
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

// command gets the arguments after its name. errOut is for what must not mix
// with the results.
type command func(args []string, in io.Reader, out, errOut io.Writer) error

// run executes one command: 0 is success, 1 a failure, 2 a usage error.
func run(args []string, in io.Reader, out, errOut io.Writer) int {
	commands := map[string]command{
		"run": runCmd, "resume": resumeCmd, "replay": replayCmd, "fork": forkCmd, "inspect": inspectCmd, "story": storyCmd,
		"studio": studioCmd,
	}
	if len(args) == 0 || commands[args[0]] == nil {
		if len(args) > 0 && slices.Contains([]string{"help", "-h", "-help", "--help"}, args[0]) {
			fmt.Fprint(out, usage)
			return 0
		}
		fmt.Fprint(errOut, usage)
		return 2
	}
	out, errOut = &shared{w: out}, &shared{w: errOut}
	err := commands[args[0]](args[1:], in, out, errOut)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(out, usage)
		return 0
	case errors.Is(err, errUsage):
		fmt.Fprintf(errOut, "age %s: %v\n\n%s", args[0], err, usage)
		return 2
	}
	fmt.Fprintf(errOut, "age %s: %v\n", args[0], err)
	return 1
}

// secret finds a bearer token in an error of package flag: up to the end of the
// value where that is quoted, or else to the end of the text.
var secret = regexp.MustCompile(`(?s)^(invalid [a-z ]*value "(?:\\.|[^"\\])*?=token:)(?:\\.|[^"\\])*(" for )|=token:.*`)

func redact(message string) string {
	return secret.ReplaceAllStringFunc(message, func(found string) string {
		if m := secret.FindStringSubmatch(found); m[1] != "" {
			return m[1] + "..." + m[2]
		}
		return "=token:..."
	})
}

// parse reads flags placed before or after the one positional argument.
func parse(fs *flag.FlagSet, args []string, what string) (string, error) {
	pos, err := parseAll(fs, args)
	if err != nil {
		return "", err
	}
	if len(pos) != 1 {
		return "", usagef("want exactly one %s, got %d arguments", what, len(pos))
	}
	return pos[0], nil
}

// parseAll reads flags placed anywhere, and returns the other arguments.
func parseAll(fs *flag.FlagSet, args []string) (pos []string, err error) {
	fs.SetOutput(io.Discard)
	for {
		if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
			return nil, err
		} else if err != nil {
			return nil, usagef("%s", redact(err.Error()))
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos, args = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
}

func given(fs *flag.FlagSet, name string) (found bool) {
	fs.Visit(func(f *flag.Flag) { found = found || f.Name == name })
	return found
}

type seatsFlag []cli.Seat

func (s *seatsFlag) String() string { return "" }
func (s *seatsFlag) Set(v string) error {
	seat, err := cli.ParseSeat(v)
	if err == nil {
		*s = append(*s, seat)
	}
	return err
}

// parseConfig reads the options of a cartridge: one JSON object of abi values.
func parseConfig(text []byte) (map[string]abi.Value, error) {
	var v abi.Value
	if err := json.Unmarshal(text, &v); err != nil {
		return nil, err
	}
	if v.Kind != abi.ValMap {
		return nil, errors.New("want a JSON object")
	}
	return v.Map, nil
}

func runCmd(args []string, in io.Reader, out, errOut io.Writer) (err error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	seed := fs.Uint64("seed", 0, "")
	db := fs.String("db", "", "")
	memory := fs.Bool("memory-only", false, "")
	flush := fs.Int("flush-every", 1, "")
	checkpoint := fs.Uint64("checkpoint-every", defaultCheckpointEvery, "")
	audit := fs.String("audit-mode", string(store.AuditZstd), "")
	configPath := fs.String("config", "", "")
	configJSON := fs.String("config-json", "", "")
	validate := fs.Bool("validate", false, "")
	skipProbe := fs.Bool("skip-probe", false, "")
	resume := fs.String("resume", "", "")
	overrideRunners := fs.String("override-player-runners", "", "")
	keepWorkDirs := fs.Bool("keep-workdirs", false, "")
	var seats seatsFlag
	fs.Var(&seats, "actor", "")
	net := networkFlags(fs)
	dir, err := parse(fs, args, "cartridge directory or world YAML")
	if err != nil {
		return err
	}
	yf := yamlRunFlags{
		validate:              *validate,
		skipProbe:             *skipProbe,
		resume:                *resume,
		overridePlayerRunners: *overrideRunners,
		keepWorkDirs:          *keepWorkDirs,
		memoryOnly:            *memory,
	}
	if isYAMLTarget(dir, yf) {
		return runYAML(dir, yf, out, errOut)
	}
	switch {
	case !given(fs, "seed"):
		return usagef("--seed is required")
	case *memory && *db != "":
		return usagef("--db and --memory-only exclude each other")
	case len(seats) == 0:
		return usagef("at least one --actor is required")
	case *flush < 1:
		return usagef("--flush-every must be at least 1")
	case !store.AuditMode(*audit).Valid():
		return usagef("--audit-mode must be zstd, full or off")
	case given(fs, "config") && given(fs, "config-json"):
		return usagef("--config and --config-json exclude each other")
	}
	if err := net.check(seats); err != nil {
		return err
	}
	var config map[string]abi.Value
	if given(fs, "config") || given(fs, "config-json") {
		text := []byte(*configJSON)
		if given(fs, "config") {
			if text, err = os.ReadFile(*configPath); err != nil {
				return err
			}
		}
		if config, err = parseConfig(text); err != nil {
			return usagef("the config of the cartridge: %v", err)
		}
	}
	cart, err := starlark.LoadDir(dir, config)
	if err != nil {
		return err
	}
	actors := make([]abi.ActorRecord, len(seats))
	for i, s := range seats {
		actors[i] = abi.ActorRecord{ActorID: s.ActorID, Role: s.Role}
	}
	if err := cli.CheckDrivers(cart.Runtime.Manifest(), seats); err != nil {
		return err
	}

	if err := net.listen(); err != nil { // before there is a save file
		return err
	}
	defer net.close()
	opts := engine.Options{FlushEvery: *flush, CheckpointEvery: *checkpoint, AuditMode: store.AuditMode(*audit), RecordViews: net.recordViews && !*memory}
	meta := store.Meta{WorldSeed: *seed}
	var b store.Backend
	if *memory {
		if !given(fs, "checkpoint-every") {
			opts.CheckpointEvery = 0
		}
		b = store.NewMem(meta)
	} else {
		if *db == "" {
			*db = filepath.Base(cart.Runtime.Manifest().Name) + "-" + strconv.FormatUint(*seed, 10) + ".sqlite"
		}
		if err := os.MkdirAll(filepath.Dir(*db), 0o755); err != nil {
			return err
		}
		file, err := store.CreateSQLite(*db, meta, store.SQLiteOptions{})
		if err != nil {
			return err
		}
		b = file
	}
	e, err := engine.New(b, cart, actors, opts)
	if err == nil {
		err = net.open(e, seats, errOut)
	}
	if err != nil {
		err = errors.Join(err, b.Close())
		if !*memory { // nothing in it can be resumed
			for _, suffix := range []string{"", "-wal", "-shm"} {
				os.Remove(*db + suffix)
			}
		}
		return err
	}
	defer func() { err = errors.Join(err, b.Close()) }()
	return play(e, seats, *db, net, in, out, errOut)
}

// play connects the seats, runs the engine and reports how it stopped.
func play(e *engine.Engine, seats []cli.Seat, db string, net *network, in io.Reader, out, errOut io.Writer) (err error) {
	defer func() { err = errors.Join(err, e.Close()) }()
	if err := cli.CheckSeats(e.Manifest(), e.Actors(), seats); err != nil {
		return err
	}
	if len(seats) > 0 { // nobody connects to a run that has ended
		v, err := e.Peek(seats[0].ActorID)
		if err != nil {
			return err
		}
		if v.Status != abi.GateEnded {
			if err := cli.Connect(e, seats); err != nil {
				return err
			}
		}
	}
	human := out
	if net.stdio != "" { // standard output belongs to the protocol
		human = errOut
	}
	var rep engine.StepReport
	term := cli.NewTerminal(in, human)
	if net.host == nil {
		term.NeedRationale = net.requireRationale
		rep, err = cli.Play(e, seats, term)
	} else {
		defer net.host.Close()
		rep, term, err = net.serve(e, seats, in, out, human)
		defer net.linger(human)
	}
	if e.Err() == nil && rep.Status != abi.GateEnded {
		if net.host != nil {
			for _, id := range net.host.Attached() {
				seats = append(seats, cli.Seat{ActorID: id, Driver: cli.DriverToken})
			}
		}
		if derr := cli.Disconnect(e, seats); derr != nil {
			return errors.Join(err, derr)
		}
	}
	last := e.Last()
	switch {
	case errors.Is(err, cli.ErrQuit):
		text := fmt.Sprintf("stopped at step %d, time %d", last.Step, last.Time)
		if db != "" {
			text += "; continue with: age resume " + db
		}
		fmt.Fprintln(human, text)
		return nil
	case err != nil:
		return err
	}
	if err := term.Finish(e, seats); err != nil {
		return err
	}
	fmt.Fprintf(human, "ended: %s\nstep %d, time %d\nstate_hash  %s\nevents_hash %s\n", rep.EndReason, last.Step, last.Time, last.StateHash, last.EventsHash)
	if db != "" {
		fmt.Fprintf(human, "saved in %s\n", db)
	}
	return nil
}

func resumeCmd(args []string, in io.Reader, out, errOut io.Writer) (err error) {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	dir := fs.String("cartridge", "", "")
	flush := fs.Int("flush-every", 1, "")
	checkpoint := fs.Uint64("checkpoint-every", defaultCheckpointEvery, "")
	audit := fs.String("audit-mode", string(store.AuditZstd), "")
	var seats seatsFlag
	fs.Var(&seats, "actor", "")
	net := networkFlags(fs)
	db, err := parse(fs, args, "save file")
	if err != nil {
		return err
	}
	if *flush < 1 {
		return usagef("--flush-every must be at least 1")
	}
	if !store.AuditMode(*audit).Valid() {
		return usagef("--audit-mode must be zstd, full or off")
	}
	b, err := store.OpenSQLite(db, store.SQLiteOptions{})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, b.Close()) }()

	var upgrade *engine.Cartridge
	if *dir != "" {
		versions, err := b.Versions()
		if err != nil {
			return err
		}
		if len(versions) == 0 {
			return store.ErrNoSteps
		}
		config, err := starlark.Config(versions[len(versions)-1].Bundle)
		if err != nil {
			return err
		}
		cart, err := starlark.LoadDir(*dir, config)
		if err != nil {
			return err
		}
		upgrade = &cart
	}
	drivers, err := cli.Drivers(b)
	if err != nil {
		return err
	}
	// seated adds the actors not named by --actor, where they sat before.
	fresh := map[string]string{} // new tokens by actor
	seated := func(actors []abi.ActorRecord) []cli.Seat {
		all := slices.Clone([]cli.Seat(seats))
		for _, a := range actors {
			named := slices.ContainsFunc(seats, func(s cli.Seat) bool { return s.ActorID == a.ActorID })
			s := drivers[a.ActorID]
			if s.Driver == "" || !a.Active || named {
				continue
			}
			if s.Driver == cli.DriverToken {
				if fresh[a.ActorID] == "" {
					fresh[a.ActorID] = rand.Text()
				}
				s.Token = fresh[a.ActorID]
			}
			s.Role = a.Role
			all = append(all, s)
		}
		return all
	}
	actors, err := b.Actors()
	if err != nil {
		return err
	}
	if upgrade != nil { // the upgrade is written at once, so find mistakes before it
		m := upgrade.Runtime.Manifest()
		if m.MigrateHook == "" {
			err = cli.CheckSeats(m, actors, seated(actors))
		} else { // on_migrate may still change who plays
			err = cli.CheckDrivers(m, seated(actors))
		}
		if err != nil {
			return err
		}
	}
	if err := net.check(seated(actors)); err != nil {
		return err
	}
	if err := net.listen(); err != nil {
		return err
	}
	defer net.close()
	e, err := engine.Resume(b, starlark.Load, upgrade, engine.Options{FlushEvery: *flush, CheckpointEvery: *checkpoint, AuditMode: store.AuditMode(*audit), RecordViews: net.recordViews})
	if err != nil {
		return err
	}
	seats = seated(e.Actors())
	if err := errors.Join(net.check(seats), cli.CheckSeats(e.Manifest(), e.Actors(), seats)); err != nil {
		return errors.Join(err, e.Close())
	}
	if err := net.open(e, seats, errOut); err != nil {
		return errors.Join(err, e.Close())
	}
	human := out
	if net.stdio != "" {
		human = errOut
	}
	last := e.Last()
	fmt.Fprintf(human, "resumed at step %d, time %d\n", last.Step, last.Time)
	for _, s := range seats {
		if s.Token != "" && s.Token == fresh[s.ActorID] {
			fmt.Fprintf(human, "new token of %s: %s\n", s.ActorID, s.Token)
		}
	}
	return play(e, seats, db, net, in, out, errOut)
}

func replayCmd(args []string, _ io.Reader, out, _ io.Writer) (err error) {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	verify := fs.Bool("verify", false, "")
	fromCheckpoint := fs.Bool("from-checkpoint", false, "")
	db, err := parse(fs, args, "save file")
	if err != nil {
		return err
	}
	if !*verify {
		return usagef("replay needs --verify")
	}
	b, err := store.OpenReadOnly(db)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, b.Close()) }()
	opts := engine.VerifyOptions{StarlarkVersion: starlark.Version}
	if *fromCheckpoint { // the latest one with steps after it, if there are any
		last, err := b.LastStep()
		if err != nil {
			return err
		}
		if last.Step > 0 {
			before := last.Step - 1
			opts.FromCheckpoint = &before
		}
	}
	rep, err := engine.Verify(b, starlark.Load, opts)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "verified steps %d to %d (%d steps, %d inputs): every state_hash and events_hash matches\n", rep.FirstStep, rep.LastStep, rep.Steps, rep.Inputs)
	return nil
}

func forkCmd(args []string, _ io.Reader, out, _ io.Writer) error {
	fs := flag.NewFlagSet("fork", flag.ContinueOnError)
	step := fs.Uint64("step", 0, "")
	to := fs.String("out", "", "")
	note := fs.String("note", "", "")
	db, err := parse(fs, args, "save file")
	if err != nil {
		return err
	}
	if !given(fs, "step") || *to == "" {
		return usagef("fork needs --step and --out")
	}
	if err := os.MkdirAll(filepath.Dir(*to), 0o755); err != nil {
		return err
	}
	if err := engine.ForkSQLite(db, starlark.Load, *step, *to, *note, store.SQLiteOptions{}); err != nil {
		return err
	}
	fmt.Fprintf(out, "forked %s at step %d into %s\n", db, *step, *to)
	return nil
}

func inspectCmd(args []string, _ io.Reader, out, _ io.Writer) (err error) {
	db, err := parse(flag.NewFlagSet("inspect", flag.ContinueOnError), args, "save file")
	if err != nil {
		return err
	}
	b, err := store.OpenReadOnly(db)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, b.Close()) }()
	meta, err := b.Meta()
	if err != nil {
		return err
	}
	last, err := b.LastStep()
	if err != nil {
		return err
	}
	versions, err := b.Versions()
	if err != nil {
		return err
	}
	actors, err := b.Actors()
	if err != nil {
		return err
	}
	counts, err := b.Counts()
	if err != nil {
		return err
	}
	drivers, err := cli.Drivers(b)
	if err != nil {
		return err
	}

	line := func(name, format string, a ...any) { fmt.Fprintf(out, "%-14s %s\n", name, fmt.Sprintf(format, a...)) }
	line("run_id", "%s", meta.RunID)
	if meta.ParentRunID != "" {
		line("parent_run_id", "%s", meta.ParentRunID)
	}
	if meta.ForkStep != nil {
		line("fork_step", "%d", *meta.ForkStep)
	}
	if meta.ForkNote != "" {
		line("fork_note", "%s", strconv.Quote(meta.ForkNote))
	}
	line("created_at", "%s", meta.CreatedAt)
	line("world_seed", "%d", meta.WorldSeed)
	line("hash_version", "%s", meta.HashVersion)
	line("step", "%d (%s)", last.Step, last.StepKind)
	line("time", "%d", last.Time)
	line("state_hash", "%s", last.StateHash)
	line("events_hash", "%s", last.EventsHash)
	line("entities", "%d", counts.Entities)
	line("relations", "%d", counts.Relations)
	line("scheduled", "%d", counts.Scheduled)
	line("events", "%d", counts.Events)
	line("inputs", "%d (%d pending actions)", counts.Inputs, counts.Pending)
	line("checkpoints", "%d", counts.Checkpoints)
	fmt.Fprintln(out, "cartridge_versions")
	for _, v := range versions {
		name := "?" // a bundle this binary cannot load still has a version row
		if c, err := starlark.Load(v.Bundle); err == nil {
			m := c.Runtime.Manifest()
			name = strings.TrimSpace(m.Name + " " + m.Version)
		}
		fmt.Fprintf(out, "  from step %d: %s, hash %s, engine %s, starlark %s\n", v.FromStep, name, v.CartridgeHash, v.EngineVersion, v.StarlarkVersion)
	}
	fmt.Fprintln(out, "actors")
	for _, a := range actors {
		fmt.Fprintf(out, "  %s: %s", a.ActorID, a.Role)
		if a.EntityID != "" {
			fmt.Fprintf(out, ", entity %s", a.EntityID)
		}
		if d := drivers[a.ActorID]; d.Driver != "" {
			fmt.Fprintf(out, ", driver %s", d.Driver)
			if d.Model != "" {
				fmt.Fprintf(out, ", model %s", strconv.Quote(d.Model))
			}
		}
		if !a.Active {
			fmt.Fprint(out, ", retired")
		}
		fmt.Fprintln(out)
	}
	return nil
}
