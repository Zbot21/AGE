// Package starlark runs cartridges written in Starlark. A cartridge is a
// directory holding cartridge.star and the modules it loads; it sees nothing of
// the host: no files, network, clock or environment.
package starlark

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"

	"github.com/Zbot21/AGE/pkg/abi"
	"github.com/Zbot21/AGE/pkg/engine"
)

// Version pins everything that decides what a cartridge computes: the Starlark
// interpreter in go.mod, and this adapter. It is stored in every save file, and
// replay --verify refuses to run under a different one. Bump the adapter number
// with any change to builtins, conversions, ordering or step budgets.
const Version = "v0.0.0-20261221180255-43101ead1d42+age.1"

const (
	mainFile = "cartridge.star"

	// Execution budgets, in Starlark computation steps. They belong to the
	// bundle, never to the host, so that a replay stops where the run did.
	defaultMaxSteps     = 5_000_000
	defaultInitMaxSteps = 1_000_000_000
	moduleMaxSteps      = 50_000_000 // top-level code of one module
)

var fileOptions = &syntax.FileOptions{Set: true, While: true}

// LoadDir loads the cartridge in a directory. config becomes the global of that
// name and is stored in the bundle with the sources.
func LoadDir(dir string, config map[string]abi.Value) (engine.Cartridge, error) {
	return LoadFS(os.DirFS(dir), config)
}

// LoadFS loads the cartridge at the root of fsys. Only .star files are read,
// all of them now: nothing is opened once the cartridge runs.
func LoadFS(fsys fs.FS, config map[string]abi.Value) (engine.Cartridge, error) {
	files := map[string]abi.Value{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(p) != ".star" {
			return err
		}
		src, err := fs.ReadFile(fsys, p)
		files[p] = abi.Str(string(src))
		return err
	})
	if err != nil {
		return engine.Cartridge{}, fmt.Errorf("starlark: reading cartridge: %w", err)
	}
	bundle := abi.Map(map[string]abi.Value{"files": abi.Map(files), "config": abi.Map(config)})
	if err := bundle.Validate(); err != nil {
		return engine.Cartridge{}, fmt.Errorf("starlark: %w", err)
	}
	return Load(abi.AppendValue(nil, bundle))
}

// Load is the engine.Loader for bundles made by LoadDir and LoadFS.
func Load(bundle []byte) (engine.Cartridge, error) {
	v, err := abi.DecodeValue(bundle)
	if err != nil {
		return engine.Cartridge{}, fmt.Errorf("starlark: bad bundle: %w", err)
	}
	files, config := v.Map["files"], v.Map["config"]
	if files.Kind != abi.ValMap || config.Kind != abi.ValMap {
		return engine.Cartridge{}, errors.New("starlark: bad bundle: want files and config")
	}
	l := &loader{files: files.Map, modules: map[string]*loaded{}}
	l.globals = starlark.StringDict{
		"config": toDict(config.Map),
		"fx":     fxModule, "mut": mutModule, "evt": evtModule, "param": paramModule, "rng": rngModule,
		"gate": gateModule, "lens": lensModule, "reject": reject,
		"verb": verbBuiltin, "hook": hookBuiltin,
		"cartridge": starlark.NewBuiltin("cartridge", l.cartridge),
		"print":     noPrint,
	}
	if _, err := l.load(mainFile); err != nil {
		return engine.Cartridge{}, fmt.Errorf("starlark: %w", describe(err))
	}
	if l.rt == nil {
		return engine.Cartridge{}, fmt.Errorf("starlark: %s does not call cartridge(...)", mainFile)
	}
	l.rt.freeze()
	return engine.Cartridge{Runtime: l.rt, Bundle: bundle, StarlarkVersion: Version}, nil
}

// noPrint replaces the universal print, which would write to the host's stderr.
var noPrint = starlark.NewBuiltin("print", func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
	return nil, errors.New("print is not available to cartridges; emit an event for role:dm instead")
})

// loader executes the modules of one bundle, each once.
type loader struct {
	files   map[string]abi.Value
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
	m := &loaded{}
	m.globals, m.err = starlark.ExecFileOptions(fileOptions, t, name, src.String, l.globals)
	l.modules[name] = m
	return m.globals, m.err
}

// resolve finds a loaded module relative to the file that loads it.
func resolve(from, module string) (string, error) {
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
		verbs: map[string]*verbDecl{}, hooks: map[string]starlark.Callable{}, resolvers: map[string]starlark.Callable{}}
	m := &r.manifest
	var verbs, onStepEnd, hooks, init, migrate, arbitrate, validate starlark.Value
	var resolvers *starlark.Dict
	if err := starlark.UnpackArgs(b.Name(), nil, kwargs, "name", &m.Name, "version", &m.Version, "check_gate", &r.checkGate,
		"project_view", &r.projectView, "verbs?", &verbs, "on_step_end?", &onStepEnd, "hooks?", &hooks, "init?", &init,
		"on_migrate?", &migrate, "arbitrate?", &arbitrate, "validate?", &validate, "resolvers?", &resolvers,
		"entity_kinds?", (*stringsV)(&m.EntityKinds), "replace_pending?", &m.ReplacePending,
		"max_steps?", &r.maxSteps, "init_max_steps?", &r.initMaxSteps); err != nil {
		return nil, err
	}
	if r.maxSteps == 0 || r.initMaxSteps == 0 {
		return nil, errors.New("cartridge: step budgets must be positive")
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
	if err != nil {
		return nil, fmt.Errorf("cartridge: %w", err)
	}
	if resolvers != nil {
		for _, kv := range resolvers.Items() {
			name, ok := starlark.AsString(kv[0])
			f, err := optionalFunc("resolver", kv[1])
			if !ok || f == nil || err != nil {
				return nil, fmt.Errorf("cartridge: resolvers must map names to functions")
			}
			r.resolvers[name] = f
		}
	}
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
