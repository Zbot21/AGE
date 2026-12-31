// Package starlark runs cartridges written in Starlark. A cartridge is a
// directory holding cartridge.star and the modules it loads; it sees nothing of
// the host: no files, network, clock or environment. Besides its own files it may
// load the @age/ library, which is built into this package.
package starlark

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/conflict"
	"github.com/Zbot21/AGE/pkg/engine"
)

// Version pins everything that decides what a cartridge computes: the Starlark
// interpreter in go.mod, and this adapter. It is stored in every save file, and
// replay --verify refuses to run under a different one. Bump the adapter number
// with any change to builtins, conversions, ordering or step budgets.
const Version = "v0.0.0-20261221180255-43101ead1d42+age.3"

const (
	mainFile  = "cartridge.star"
	rulesFile = "rules.md" // optional, for the actors to read

	// Execution budgets, in Starlark computation steps. They belong to the
	// bundle, never to the host, so that a replay stops where the run did.
	defaultMaxSteps     = 5_000_000
	defaultInitMaxSteps = 1_000_000_000
	moduleMaxSteps      = 50_000_000 // top-level code of one module
)

// stdlibPrefix marks the load paths of the library. A cartridge that loads one
// of its modules takes the module's source into its bundle, so a run keeps the
// version it started with whatever later releases of AGE ship.
const stdlibPrefix = "@age/"

//go:embed stdlib/*.star
var stdlib embed.FS

var fileOptions = &syntax.FileOptions{Set: true, While: true}

// LoadDir loads the cartridge in a directory. config becomes the global of that
// name and is stored in the bundle with the sources.
func LoadDir(dir string, config map[string]abi.Value) (engine.Cartridge, error) {
	return LoadFS(os.DirFS(dir), config)
}

// LoadFS loads the cartridge at the root of fsys. Only .star files and rules.md
// are read, all of them now: nothing is opened once the cartridge runs.
func LoadFS(fsys fs.FS, config map[string]abi.Value) (engine.Cartridge, error) {
	files := map[string]abi.Value{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".star" {
			return err
		}
		if strings.HasPrefix(p, "@") {
			return fmt.Errorf("%s: names starting with @ are reserved for the library", p)
		}
		src, err := fs.ReadFile(fsys, p)
		files[p] = abi.Str(string(src))
		return err
	})
	if err != nil {
		return engine.Cartridge{}, fmt.Errorf("starlark: reading cartridge: %w", err)
	}
	parts := map[string]abi.Value{"files": abi.Map(files), "config": abi.Map(config)}
	rules, err := fs.ReadFile(fsys, rulesFile)
	if err == nil {
		parts["rules"] = abi.Str(string(rules))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return engine.Cartridge{}, fmt.Errorf("starlark: reading cartridge: %w", err)
	}
	bundle := abi.Map(parts)
	if err := bundle.Validate(); err != nil {
		return engine.Cartridge{}, fmt.Errorf("starlark: %w", err)
	}
	rt, err := execute(files, config, stdlib) // adds the library modules it loads to files
	if err != nil {
		return engine.Cartridge{}, err
	}
	return engine.Cartridge{Runtime: rt, Bundle: abi.AppendValue(nil, bundle), StarlarkVersion: Version, Rules: string(rules)}, nil
}

// Load is the engine.Loader for bundles made by LoadDir and LoadFS. It uses only
// the sources in the bundle, never the library of this binary.
func Load(bundle []byte) (engine.Cartridge, error) {
	files, config, rules, err := openBundle(bundle)
	if err != nil {
		return engine.Cartridge{}, err
	}
	rt, err := execute(files, config, nil)
	if err != nil {
		return engine.Cartridge{}, err
	}
	return engine.Cartridge{Runtime: rt, Bundle: bundle, StarlarkVersion: Version, Rules: rules}, nil
}

// Config returns the config a bundle was made with, so that a run can be
// upgraded to new sources under its old config.
func Config(bundle []byte) (map[string]abi.Value, error) {
	_, config, _, err := openBundle(bundle)
	return config, err
}

func openBundle(bundle []byte) (files, config map[string]abi.Value, rules string, err error) {
	v, err := abi.DecodeValue(bundle)
	if err != nil {
		return nil, nil, "", fmt.Errorf("starlark: bad bundle: %w", err)
	}
	f, c := v.Map["files"], v.Map["config"]
	if f.Kind != abi.ValMap || c.Kind != abi.ValMap {
		return nil, nil, "", errors.New("starlark: bad bundle: want files and config")
	}
	for name, src := range f.Map {
		if src.Kind != abi.ValString {
			return nil, nil, "", fmt.Errorf("starlark: bad bundle: %s is not text", name)
		}
	}
	return f.Map, c.Map, v.Map["rules"].String, nil
}

// execute runs the modules of a cartridge and returns what it declared. Library
// modules missing from files are read from lib, if there is one, and added.
func execute(files, config map[string]abi.Value, lib fs.FS) (*Runtime, error) {
	l := &loader{files: files, lib: lib, modules: map[string]*loaded{}}
	l.globals = starlark.StringDict{
		"config": toDict(config),
		"fx":     fxModule, "mut": mutModule, "evt": evtModule, "param": paramModule, "rng": rngModule, "resolve": resolveBuiltin,
		"gate": gateModule, "lens": lensModule, "reject": reject, "action": actionBuiltin,
		"verb": verbBuiltin, "hook": hookBuiltin,
		"cartridge": starlark.NewBuiltin("cartridge", l.cartridge),
		"print":     noPrint,
	}
	if _, err := l.load(mainFile); err != nil {
		return nil, fmt.Errorf("starlark: %w", describe(err))
	}
	if l.rt == nil {
		return nil, fmt.Errorf("starlark: %s does not call cartridge(...)", mainFile)
	}
	if fn, ok := strings.CutPrefix(l.rt.manifest.ConflictPolicy, conflict.ScriptPrefix); ok && l.rt.resolveConflicts == nil {
		f, ok := l.modules[mainFile].globals[fn].(starlark.Callable)
		if !ok {
			return nil, fmt.Errorf("starlark: conflict_policy: %s defines no function %q", mainFile, fn)
		}
		l.rt.resolveConflicts = f
	}
	l.rt.freeze()
	return l.rt, nil
}

// noPrint replaces the universal print, which would write to the host's stderr.
var noPrint = starlark.NewBuiltin("print", func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
	return nil, errors.New("print is not available to cartridges; emit an event for role:dm instead")
})

// loader executes the modules of one bundle, each once.
type loader struct {
	files   map[string]abi.Value
	lib     fs.FS // the library, nil when files must already hold all of it
	globals starlark.StringDict
	modules map[string]*loaded // nil while the module is executing
	rt      *Runtime
}

type loaded struct {
	globals starlark.StringDict
	err     error
}

func (l *loader) load(name string) (starlark.StringDict, error) {
	if m, seen := l.modules[name]; seen {
		if m == nil {
			return nil, fmt.Errorf("load cycle through %s", name)
		}
		return m.globals, m.err
	}
	src, ok := l.files[name]
	lib, isLib := strings.CutPrefix(name, stdlibPrefix)
	if !ok && isLib && l.lib != nil {
		b, err := fs.ReadFile(l.lib, path.Join("stdlib", lib))
		if err != nil {
			return nil, fmt.Errorf("there is no library module %s", name)
		}
		src, ok = abi.Str(string(b)), true
		l.files[name] = src
	}
	if !ok {
		return nil, fmt.Errorf("the cartridge has no file %s", name)
	}
	l.modules[name] = nil
	t := &starlark.Thread{Name: name, Load: func(_ *starlark.Thread, module string) (starlark.StringDict, error) {
		target, err := resolve(name, module)
		if err != nil {
			return nil, err
		}
		return l.load(target)
	}}
	t.SetMaxExecutionSteps(moduleMaxSteps)
	m, globals := &loaded{}, l.globals
	if isLib { // a library module offers its functions as one namespace
		globals = maps.Clone(globals)
		globals["module"] = starlark.NewBuiltin("module", starlarkstruct.MakeModule)
	}
	m.globals, m.err = starlark.ExecFileOptions(fileOptions, t, name, src.String, globals)
	l.modules[name] = m
	return m.globals, m.err
}

// resolve finds a loaded module relative to the file that loads it. Library
// modules have absolute paths.
func resolve(from, module string) (string, error) {
	if strings.HasPrefix(module, stdlibPrefix) && fs.ValidPath(module) && !strings.ContainsAny(module, "\\:") {
		return module, nil
	}
	if module == "" || strings.HasPrefix(module, "/") || strings.HasPrefix(module, "@") || strings.ContainsAny(module, "\\:") {
		return "", fmt.Errorf("load path %q must be relative to the cartridge", module)
	}
	p := path.Join(path.Dir(from), module)
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", fmt.Errorf("load path %q leaves the cartridge", module)
	}
	return p, nil
}

// describe adds the Starlark stack to an error. The text is for the operator.
func describe(err error) error {
	var e *starlark.EvalError
	if errors.As(err, &e) {
		return &scriptError{e}
	}
	return err
}

type scriptError struct{ err *starlark.EvalError }

func (e *scriptError) Error() string { return e.err.Backtrace() }
func (e *scriptError) Unwrap() error { return e.err }

// ---- declarations: verb, hook, cartridge ----

type verbDecl struct {
	spec   abi.VerbSpec
	run    starlark.Callable
	canUse starlark.Callable // nil: always
}

type hookDecl struct {
	spec abi.HookSpec
	run  starlark.Callable
}

var (
	verbDeclKind = &recordKind{name: "verb"} // *verbDecl
	hookDeclKind = &recordKind{name: "hook"} // *hookDecl
)

var verbBuiltin = starlark.NewBuiltin("verb", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	d := &verbDecl{spec: abi.VerbSpec{StalenessPolicy: abi.StalenessMatchPrompt, Params: []abi.ParamSpec{}}}
	var params, canUse starlark.Value
	staleness := string(abi.StalenessMatchPrompt)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &d.spec.Name, "run", &d.run, "roles", (*stringsV)(&d.spec.Roles),
		"params?", &params, "can_use?", &canUse, "description?", &d.spec.Description, "staleness?", &staleness); err != nil {
		return nil, err
	}
	fail := func(format string, a ...any) (starlark.Value, error) {
		return nil, fmt.Errorf("verb %q: %w", d.spec.Name, fmt.Errorf(format, a...))
	}
	if d.spec.Name == "" || len(d.spec.Roles) == 0 {
		return fail("name and roles must not be empty")
	}
	d.spec.StalenessPolicy = abi.StalenessPolicy(staleness)
	if d.spec.StalenessPolicy != abi.StalenessMatchPrompt && d.spec.StalenessPolicy != abi.StalenessRevalidate {
		return fail("unknown staleness %q", staleness)
	}
	var err error
	if d.canUse, err = optionalFunc("can_use", canUse); err != nil {
		return fail("%w", err)
	}
	ps, err := elements(params)
	if err != nil {
		return fail("params: %w", err)
	}
	for _, v := range ps {
		p, ok := v.(*paramSpec)
		if !ok {
			return fail("params: got %s, want param.*", v.Type())
		}
		if slices.ContainsFunc(d.spec.Params, func(q abi.ParamSpec) bool { return q.Name == p.spec.Name }) {
			return fail("parameter %q is declared twice", p.spec.Name)
		}
		d.spec.Params = append(d.spec.Params, p.spec)
	}
	return record{verbDeclKind, d}, nil
})

func optionalFunc(name string, v starlark.Value) (starlark.Callable, error) {
	if v == nil || v == starlark.None {
		return nil, nil
	}
	f, ok := v.(starlark.Callable)
	if !ok {
		return nil, fmt.Errorf("%s: got %s, want function", name, v.Type())
	}
	return f, nil
}

// functions reads a dict of names to functions; nil gives an empty map.
func functions(what string, d *starlark.Dict) (map[string]starlark.Callable, error) {
	out := map[string]starlark.Callable{}
	if d == nil {
		return out, nil
	}
	for _, kv := range d.Items() {
		name, ok := starlark.AsString(kv[0])
		f, isFunc := kv[1].(starlark.Callable)
		if !ok || !isFunc {
			return nil, fmt.Errorf("%s must map names to functions", what)
		}
		out[name] = f
	}
	return out, nil
}

var hookBuiltin = starlark.NewBuiltin("hook", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	d := &hookDecl{}
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &d.spec.Name, "run", &d.run, "step_kinds?", (*stringsV)(&d.spec.StepKinds)); err != nil {
		return nil, err
	}
	if d.spec.Name == "" {
		return nil, errors.New("hook: name is empty")
	}
	return record{hookDeclKind, d}, nil
})

// cartridge is the builtin through which cartridge.star declares itself.
func (l *loader) cartridge(t *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	if t.Name != mainFile {
		return nil, fmt.Errorf("cartridge: only %s may declare the cartridge", mainFile)
	}
	if l.rt != nil {
		return nil, errors.New("cartridge: called twice")
	}
	if len(args) > 0 {
		return nil, errors.New("cartridge: use keyword arguments")
	}
	r := &Runtime{maxSteps: defaultMaxSteps, initMaxSteps: defaultInitMaxSteps,
		verbs: map[string]*verbDecl{}, hooks: map[string]starlark.Callable{}}
	m := &r.manifest
	var verbs, onStepEnd, hooks, init, migrate, arbitrate, validate, defaultAction, policy starlark.Value
	var resolvers, bots *starlark.Dict
	if err := starlark.UnpackArgs(b.Name(), nil, kwargs, "name", &m.Name, "version", &m.Version, "check_gate", &r.checkGate,
		"project_view", &r.projectView, "verbs?", &verbs, "on_step_end?", &onStepEnd, "hooks?", &hooks, "init?", &init,
		"on_migrate?", &migrate, "arbitrate?", &arbitrate, "validate?", &validate, "resolvers?", &resolvers,
		"bots?", &bots, "default_action?", &defaultAction,
		"entity_kinds?", (*stringsV)(&m.EntityKinds), "replace_pending?", &m.ReplacePending,
		"exec_mode?", &m.ExecMode, "conflict_policy?", &policy,
		"max_steps?", &r.maxSteps, "init_max_steps?", &r.initMaxSteps); err != nil {
		return nil, err
	}
	if r.maxSteps == 0 || r.initMaxSteps == 0 {
		return nil, errors.New("cartridge: step budgets must be positive")
	}

	switch p := policy.(type) {
	case nil, starlark.NoneType:
	case starlark.String:
		m.ConflictPolicy = string(p) // a script: name is looked up once the module has run
	case starlark.Callable:
		m.ConflictPolicy, r.resolveConflicts = conflict.ScriptPrefix+p.Name(), p
	default:
		return nil, fmt.Errorf("cartridge: conflict_policy: got %s, want string or function", p.Type())
	}
	if err := conflict.CheckPolicy(m.ConflictPolicy); err != nil {
		return nil, fmt.Errorf("cartridge: %w", err)
	}
	if m.ExecMode != "" && m.ExecMode != abi.ExecSequential && m.ExecMode != abi.ExecSimultaneous {
		return nil, fmt.Errorf("cartridge: unknown exec_mode %q", m.ExecMode)
	}

	vs, err := elements(verbs)
	if err != nil {
		return nil, fmt.Errorf("cartridge: verbs: %w", err)
	}
	for _, v := range vs {
		rec, _ := v.(record)
		d, ok := rec.raw.(*verbDecl)
		if !ok {
			return nil, fmt.Errorf("cartridge: verbs: got %s, want verb(...)", v.Type())
		}
		if r.verbs[d.spec.Name] != nil {
			return nil, fmt.Errorf("cartridge: verb %q is declared twice", d.spec.Name)
		}
		r.verbs[d.spec.Name] = d
		r.verbOrder = append(r.verbOrder, d)
	}

	addHook := func(name string, f starlark.Callable) error {
		if r.hooks[name] != nil {
			return fmt.Errorf("cartridge: hook %q is declared twice", name)
		}
		r.hooks[name] = f
		return nil
	}
	for _, h := range []struct {
		name string
		v    starlark.Value
		out  *string
	}{{"init", init, &m.InitHook}, {"on_migrate", migrate, &m.MigrateHook}} {
		f, err := optionalFunc(h.name, h.v)
		if err != nil {
			return nil, fmt.Errorf("cartridge: %w", err)
		}
		if f != nil {
			*h.out = h.name
			addHook(h.name, f)
		}
	}
	for _, h := range []struct {
		name  string
		v     starlark.Value
		kinds bool
	}{{"on_step_end", onStepEnd, true}, {"hooks", hooks, false}} {
		vs, err := elements(h.v)
		if err != nil {
			return nil, fmt.Errorf("cartridge: %s: %w", h.name, err)
		}
		for _, v := range vs {
			rec, _ := v.(record)
			d, ok := rec.raw.(*hookDecl)
			if !ok {
				return nil, fmt.Errorf("cartridge: %s: got %s, want hook(...)", h.name, v.Type())
			}
			if h.kinds != (len(d.spec.StepKinds) > 0) {
				return nil, fmt.Errorf("cartridge: hook %q: step_kinds is required in on_step_end and allowed only there", d.spec.Name)
			}
			if err := addHook(d.spec.Name, d.run); err != nil {
				return nil, err
			}
			if h.kinds {
				m.OnStepEnd = append(m.OnStepEnd, d.spec)
			} else {
				m.Hooks = append(m.Hooks, d.spec.Name)
			}
		}
	}

	if r.arbitrate, err = optionalFunc("arbitrate", arbitrate); err == nil {
		r.validate, err = optionalFunc("validate", validate)
	}
	if err == nil {
		r.defaultAction, err = optionalFunc("default_action", defaultAction)
	}
	if err == nil {
		r.resolvers, err = functions("resolvers", resolvers)
	}
	if err == nil {
		r.bots, err = functions("bots", bots)
	}
	if err != nil {
		return nil, fmt.Errorf("cartridge: %w", err)
	}
	m.Bots = sortedKeys(r.bots)
	for _, d := range r.verbOrder {
		for _, p := range d.spec.Params {
			if p.Type == "dynamic_enum" && r.resolvers[p.ResolverName] == nil {
				return nil, fmt.Errorf("cartridge: verb %q: there is no resolver %q", d.spec.Name, p.ResolverName)
			}
		}
	}
	l.rt = r
	return starlark.None, nil
}
