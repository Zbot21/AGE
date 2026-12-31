package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/Zbot21/AGE/pkg/archive"
	"github.com/Zbot21/AGE/pkg/story"
)

const defaultMinSalience = 50 // notable, by the scale of abi.Event

func storyCmd(args []string, in io.Reader, out, errOut io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "export":
			return storyExport(args[1:], out, errOut)
		case "diff":
			return storyDiff(args[1:], out)
		case "help", "-h", "-help", "--help":
			return flag.ErrHelp
		}
	}
	return usagef("story needs export or diff")
}

func checkFormat(format string) error {
	if format != "md" && format != "jsonl" {
		return usagef("--format must be md or jsonl")
	}
	return nil
}

func checkSalience(n int64) error {
	if n < 0 || n > 100 {
		return usagef("--min-salience must be 0 to 100")
	}
	return nil
}

func storyExport(args []string, out, errOut io.Writer) (err error) {
	fs := flag.NewFlagSet("story export", flag.ContinueOnError)
	var opts story.Options
	format := fs.String("format", "md", "")
	fs.Uint64Var(&opts.FromStep, "from", 0, "")
	fs.Uint64Var(&opts.ToStep, "to", math.MaxUint64, "")
	fs.Int64Var(&opts.MinSalience, "min-salience", defaultMinSalience, "")
	fs.BoolVar(&opts.Rationales, "include-rationales", false, "")
	fs.BoolVar(&opts.Channels, "include-channels", false, "")
	fs.BoolVar(&opts.VerifyViews, "verify-views", false, "")
	fs.BoolVar(&opts.ReconstructViews, "reconstruct-views", false, "")
	strict := fs.Bool("strict-verify", false, "")
	fs.IntVar(&opts.CausalDepth, "causal-depth", 3, "")
	to := fs.String("out", "", "")
	db, err := parse(fs, args, "save file")
	if err != nil {
		return err
	}
	if err := errors.Join(checkFormat(*format), checkSalience(opts.MinSalience)); err != nil {
		return err
	}
	if opts.FromStep > opts.ToStep {
		return usagef("--from is after --to")
	}
	if opts.CausalDepth < 0 {
		return usagef("--causal-depth must be at least 0")
	}
	opts.VerifyViews = opts.VerifyViews || *strict
	r, err := archive.Open(db, archive.Options{})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	var rep story.Report
	err = writeTo(*to, out, []string{db}, func(w io.Writer) (err error) {
		if *format == "md" {
			rep, err = story.Markdown(w, r, opts)
		} else {
			rep, err = story.JSONL(w, r, opts)
		}
		return err
	})
	if err != nil {
		return err
	}
	if *to != "" {
		fmt.Fprintf(out, "%s\nsaved in %s\n", &rep, *to)
	} else if rep.Views != nil {
		fmt.Fprintln(errOut, &rep)
	}
	if n := rep.Views[archive.ViewMismatch]; *strict && n > 0 {
		return fmt.Errorf("%d stored views contradict their own hash: the save file was changed or damaged", n)
	}
	return nil
}

func storyDiff(args []string, out io.Writer) (err error) {
	fs := flag.NewFlagSet("story diff", flag.ContinueOnError)
	format := fs.String("format", "md", "")
	salience := fs.Int64("min-salience", defaultMinSalience, "")
	to := fs.String("out", "", "")
	dbs, err := parseAll(fs, args)
	if err != nil {
		return err
	}
	if len(dbs) != 2 {
		return usagef("want exactly two save files, the run and its fork, got %d arguments", len(dbs))
	}
	if err := errors.Join(checkFormat(*format), checkSalience(*salience)); err != nil {
		return err
	}
	var readers [2]*archive.Reader
	for i, db := range dbs {
		r, err := archive.Open(db, archive.Options{})
		if err != nil {
			return fmt.Errorf("%s: %w", db, err)
		}
		defer r.Close()
		readers[i] = r
	}
	err = writeTo(*to, out, dbs, func(w io.Writer) error {
		if *format == "md" {
			return story.DiffMarkdown(w, readers[0], readers[1], story.DiffOptions{MinSalience: *salience})
		}
		return story.DiffJSONL(w, readers[0], readers[1], story.DiffOptions{MinSalience: *salience})
	})
	if err == nil && *to != "" {
		fmt.Fprintf(out, "saved in %s\n", *to)
	}
	return err
}

// writeTo gives f the file at path, or out if path is empty. The file only comes
// into place once it is complete. It must not be one of the save files.
func writeTo(path string, out io.Writer, saves []string, f func(io.Writer) error) (err error) {
	if path == "" {
		return f(out)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	for _, db := range saves {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".ageidx", ".ageidx-journal"} {
			if sameFile(path, db+suffix) {
				return usagef("--out would overwrite the save file, or one that belongs to it")
			}
		}
	}
	info, err := os.Stat(path)
	if err == nil && !info.Mode().IsRegular() { // such as /dev/null
		w, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		return errors.Join(f(w), w.Close())
	}
	mode := os.FileMode(0o644)
	if err == nil {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	if err := errors.Join(f(tmp), tmp.Chmod(mode), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// sameFile also compares the names, as neither has to exist.
func sameFile(a, b string) bool {
	x, errX := os.Stat(a)
	y, errY := os.Stat(b)
	if errX == nil && errY == nil {
		return os.SameFile(x, y)
	}
	full := func(p string) string {
		if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
			p = filepath.Join(dir, filepath.Base(p))
		}
		p, _ = filepath.Abs(p)
		return p
	}
	return full(a) == full(b)
}
