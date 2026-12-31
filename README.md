# AGE: Agentic Game Engine

A headless, deterministic engine for multi-agent, asymmetric and zero-player
simulations. Pure Go, no CGO. This is Milestone 2 of spec v0.3.1 (with the v0.3.2
hooks from its Tab 2): the core engine and the Starlark cartridge runtime.

- `pkg/abi`: typed values (no floats), the canonical binary codec, and the `Runtime` interface a cartridge implements
- `pkg/store`: in-memory world graph with a copy-on-write overlay, the `AGE_MERKLE16_V1` state hash, and SQLite or in-memory save files
- `pkg/engine`: the sequential step pipeline, plus resume, verify and fork
- `pkg/runtime/starlark`: loads cartridges and runs them behind a lazy, read-only world
- `cartridges/monbattle`: a small two-trainer battle with fog of war
- `cartridges/scale_grid`: 100 foragers on 1k to 100k tiles, for benchmarks

```sh
CGO_ENABLED=0 go test ./...
go test -race ./...   # the race detector itself needs CGO and a C compiler
go test -run '^$' -bench='BenchmarkScaleRatio|BenchmarkLongHistory100k' -benchmem ./pkg/...
go test -run '^$' -bench='BenchmarkStarlarkScaleRatio' -benchmem ./pkg/...
```

## Writing a cartridge

`cartridge.star` calls `cartridge(...)` once, with keyword arguments. Other files
are reached with relative `load(...)`. There is no `print`, `math`, clock or file access.

| Argument | Function | Returns |
| :-- | :-- | :-- |
| `init`, `on_migrate`, `hooks=[hook(name, f)]`, `on_step_end=[hook(name, f, step_kinds=[...])]` | `f(ctx, world)` | a list of `mut.*` and `evt.*` values, nested as you like |
| `verbs=[verb(name, f, roles, params, can_use, description, staleness)]` | `f(ctx, world, args)` | the same, or `reject(message)`, which the player sees |
| `can_use` of a verb | `f(ctx, world)` | bool |
| `check_gate` (required) | `f(world, pending, controls)` | `gate.wait`, `gate.run`, `gate.jump` or `gate.ended` |
| `arbitrate` | `f(ctx, world, requests)` | the requests in order, `gate.cancel(request)`, `evt.*` |
| `validate` | `f(world, dirty)` | None, or the reason why the world is broken |
| `project_view` (required) | `f(ctx, world)` | `lens.view(entities, relations, actors)` |
| `resolvers={name: f}` | `f(ctx, view)` | the choices of a `param.dynamic_enum`; sees only the actor's own view |

An entity put in `lens.view` straight from the world is shown whole. Build one with
`lens.entity(id, kind, props, tags)` to show part of it.

`max_steps` (default 5 million) bounds every call, `init_max_steps` (1 billion) bounds
`init` and `on_migrate`. A verb that runs out loses only its own action; a hook or
gate that runs out halts the run. The bounds stop
endless loops, not hostile code: work inside one builtin call is not counted, and text
made from an absurdly deep value (millions of levels) can crash the process. Run only
cartridges you trust.
