package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
	"github.com/Zbot21/AGE/pkg/runner"
	_ "github.com/Zbot21/AGE/pkg/runner/api"
	_ "github.com/Zbot21/AGE/pkg/runner/harness"
	"github.com/Zbot21/AGE/pkg/runtime/starlark"
	"github.com/Zbot21/AGE/pkg/store"
)

type yamlRunFlags struct {
	validate              bool
	skipProbe             bool
	resume                string
	overridePlayerRunners string
	keepWorkDirs          bool
	memoryOnly            bool
}

func isYAMLTarget(target string, yf yamlRunFlags) bool {
	if yf.validate || yf.resume != "" || yf.overridePlayerRunners != "" {
		return true
	}
	lower := strings.ToLower(target)
	if strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") {
		return true
	}
	if info, err := os.Stat(target); err == nil && !info.IsDir() {
		return true
	}
	return false
}

func loadFlagConfig(configPath, configJSON string) (map[string]abi.Value, error) {
	if configPath != "" && configJSON != "" {
		return nil, usagef("--config and --config-json exclude each other")
	}
	if configPath != "" {
		raw, err := os.ReadFile(configPath)
		if err != nil {
			return nil, fmt.Errorf("reading --config %s: %w", configPath, err)
		}
		return runner.ParseConfigJSON(raw)
	}
	if configJSON != "" {
		return runner.ParseConfigJSON([]byte(configJSON))
	}
	return nil, nil
}

func runYAML(yamlPath string, yf yamlRunFlags, out, errOut io.Writer) (err error) {
	cfg, err := runner.LoadConfig(yamlPath)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if yf.validate {
		rep, err := runner.Validate(ctx, cfg, runner.ValidateOptions{
			SkipProbe:             yf.skipProbe,
			OverridePlayerRunners: yf.overridePlayerRunners,
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "valid: cartridge %s %s (%d seats, %d backends, %d endpoints probed)\n",
			rep.CartridgeName, rep.CartridgeVersion, rep.SeatsChecked, rep.BackendsChecked, rep.EndpointsProbed)
		return nil
	}

	var (
		b        store.Backend
		e        *engine.Engine
		savePath string
		freshDB  bool
	)

	cleanupFresh := func() {
		if freshDB && savePath != "" {
			for _, suffix := range []string{"", "-wal", "-shm"} {
				_ = os.Remove(savePath + suffix)
			}
		}
	}

	if yf.resume != "" {
		if yf.memoryOnly {
			return usagef("--resume and --memory-only exclude each other")
		}
		savePath = yf.resume
		sf, err := store.OpenSQLite(savePath, store.SQLiteOptions{})
		if err != nil {
			return err
		}
		b = sf
		defer func() { err = errors.Join(err, b.Close()) }()

		meta, err := sf.Meta()
		if err != nil {
			return err
		}
		versions, err := sf.Versions()
		if err != nil {
			return err
		}
		if len(versions) == 0 {
			return store.ErrNoSteps
		}
		saveConfig, err := starlark.Config(versions[len(versions)-1].Bundle)
		if err != nil {
			return err
		}

		// Save file is authoritative on resume: fail fast if YAML seed or config disagrees.
		if cfg.Seed != nil && *cfg.Seed != meta.WorldSeed {
			return fmt.Errorf("resume seed mismatch: save has %d, YAML has %d", meta.WorldSeed, *cfg.Seed)
		}
		if cfg.HasConfig {
			yamlCfg := nonNilABIMap(cfg.Config)
			savedCfg := nonNilABIMap(saveConfig)
			if !abi.Map(yamlCfg).Equal(abi.Map(savedCfg)) {
				return fmt.Errorf("resume config mismatch: YAML config disagrees with save file")
			}
		}

		opts := engine.Options{
			FlushEvery:      1,
			CheckpointEvery: *cfg.CheckpointEvery,
			AuditMode:       store.AuditMode(cfg.AuditMode),
			RecordViews:     cfg.RecordViews,
		}
		e, err = engine.Resume(b, starlark.Load, nil, opts)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, e.Close()) }()

		manifest := e.Manifest()
		if err := runner.ApplyOverridePlayerRunners(cfg, yf.overridePlayerRunners, manifest.Bots); err != nil {
			return err
		}
		if err := runner.VerifySeatOverrideBots(cfg, manifest.Bots); err != nil {
			return err
		}
		// Warn when YAML save/cartridge differs from the resumed save file so changes aren't silently ignored.
		if cfg.Save != "" && filepath.Clean(cfg.Save) != filepath.Clean(savePath) {
			fmt.Fprintf(errOut, "warning: --resume uses %s (ignoring YAML save: %s)\n", savePath, cfg.Save)
		}
		if cfg.Cartridge != "" {
			if yamlCart, cerr := starlark.LoadDir(cfg.Cartridge, saveConfig); cerr == nil && yamlCart.Hash() != versions[len(versions)-1].CartridgeHash {
				fmt.Fprintf(errOut, "warning: --resume uses the cartridge stored in %s (YAML cartridge: %s differs; use `age resume --cartridge` to upgrade)\n", savePath, cfg.Cartridge)
			}
		}
		if _, _, err := runner.ValidateBackends(ctx, cfg, runner.ValidateOptions{SkipProbe: yf.skipProbe}); err != nil {
			return err
		}
	} else {
		if cfg.Cartridge == "" {
			return errors.New("cartridge path is required in world YAML")
		}
		if cfg.Seed == nil {
			return errors.New("seed is required in world YAML")
		}
		cart, err := starlark.LoadDir(cfg.Cartridge, cfg.Config)
		if err != nil {
			return err
		}
		manifest := cart.Runtime.Manifest()
		if err := runner.ApplyOverridePlayerRunners(cfg, yf.overridePlayerRunners, manifest.Bots); err != nil {
			return err
		}
		if err := runner.VerifySeatOverrideBots(cfg, manifest.Bots); err != nil {
			return err
		}
		// Preflight backend validation before creating the save file so a missing
		// API key or unreachable provider fails fast instead of playing default moves.
		if _, _, err := runner.ValidateBackends(ctx, cfg, runner.ValidateOptions{SkipProbe: yf.skipProbe}); err != nil {
			return err
		}

		seatIDs := make([]string, 0, len(cfg.Seats))
		for id := range cfg.Seats {
			seatIDs = append(seatIDs, id)
		}
		slices.Sort(seatIDs)
		actors := make([]abi.ActorRecord, len(seatIDs))
		for i, id := range seatIDs {
			actors[i] = abi.ActorRecord{ActorID: id, Role: cfg.Seats[id].Role}
		}

		opts := engine.Options{
			FlushEvery:      1,
			CheckpointEvery: *cfg.CheckpointEvery,
			AuditMode:       store.AuditMode(cfg.AuditMode),
			RecordViews:     cfg.RecordViews && !yf.memoryOnly,
		}
		meta := store.Meta{WorldSeed: *cfg.Seed}

		if yf.memoryOnly {
			b = store.NewMem(meta)
		} else {
			savePath = cfg.Save
			if savePath == "" {
				base := filepath.Base(manifest.Name) + "-" + strconv.FormatUint(*cfg.Seed, 10) + ".sqlite"
				if cfg.BaseDir != "" {
					savePath = filepath.Join(cfg.BaseDir, base)
				} else {
					savePath = base
				}
			}
			if err := os.MkdirAll(filepath.Dir(savePath), 0o755); err != nil {
				return err
			}
			sf, err := store.CreateSQLite(savePath, meta, store.SQLiteOptions{})
			if err != nil {
				return err
			}
			b = sf
			freshDB = true
		}

		e, err = engine.New(b, cart, actors, opts)
		if err != nil {
			_ = b.Close()
			cleanupFresh()
			return err
		}
		defer func() { err = errors.Join(err, e.Close(), b.Close()) }()
	}

	orch, err := runner.NewOrchestrator(e, cfg, runner.RunOptions{
		KeepWorkDirs: yf.keepWorkDirs,
		Log:          errOut,
		Out:          out,
	})
	if err != nil {
		if freshDB {
			_ = e.Close()
			_ = b.Close()
			cleanupFresh()
		}
		return err
	}

	res, runErr := orch.Run(ctx)
	if runErr != nil {
		return runErr
	}

	if res.Ended {
		fmt.Fprintf(out, "ended: %s\nstep %d, time %d\nstate_hash  %s\nevents_hash %s\n",
			res.EndReason, res.Step, res.Time, res.StateHash, res.EventsHash)
		if savePath != "" {
			fmt.Fprintf(out, "saved in %s\n", savePath)
		}
		return nil
	}
	if res.Paused {
		msg := fmt.Sprintf("paused at step %d, time %d (%s)", res.Step, res.Time, res.PauseReason)
		if savePath != "" {
			msg += fmt.Sprintf("; continue with: age run --resume %s %s", savePath, yamlPath)
		}
		fmt.Fprintln(out, msg)
		return nil
	}
	return nil
}

func nonNilABIMap(m map[string]abi.Value) map[string]abi.Value {
	if m == nil {
		return map[string]abi.Value{}
	}
	return m
}
