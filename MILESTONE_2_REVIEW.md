# AGE Milestone 2 Review Findings

- **Reviewed commit:** `bb2280e` (`milestone-2` / `main`)
- **Spec baseline:** AGE Architecture & Milestone Specification v0.3.1 (with Tab 2 v0.3.2 hooks)
- **Scope:** `pkg/runtime/starlark`, minimal `cartridges/monbattle`, `cartridges/scale_grid`, and integration with `pkg/abi` / `pkg/engine` / `pkg/store` (in-progress Milestone 3 and `@age/messages.star` working-tree changes excluded from M2 pass/fail)

---

## Verdict

**Pass — Milestone 2 meets all spec deliverables and acceptance criteria.**

No spec-blocking issues were found. The Starlark runtime is cleanly isolated, frozen after load, and genuinely lazy across the Go↔Starlark boundary. Below are verification results, a compliance matrix, a short list of small correctness/API-contract issues to fix, minor polish items, and two heads-ups where M2 code interacts with the in-progress Milestone 3 / `@age/messages.star` work.

---

## Verification Results (`bb2280e`, clean worktree)

All tests and benchmarks were run with Go `1.27.5` (`linux/amd64`) and `CGO_ENABLED=0`:

```sh
CGO_ENABLED=0 go test ./...
```
- `cartridges/monbattle`: PASS (`0.45s`)
- `pkg/abi`: PASS (`0.004s`)
- `pkg/engine`: PASS (`5.28s`)
- `pkg/runtime/starlark`: PASS (`0.80s`)
- `pkg/store`: PASS (`1.94s`)

```sh
CGO_ENABLED=0 go test -run '^$' -bench='BenchmarkStarlarkScaleRatio' -benchtime=50ms -benchmem ./pkg/runtime/starlark
```

| Stage | `tiles=1000` | `tiles=10000` | `tiles=100000` | `100k / 1k` ratio | Allocs/op (1k → 100k) |
|---|---:|---:|---:|---:|---:|
| `StepHook` | 637 µs | 619 µs | 614 µs | **0.96x** | 9,965 → 9,965 |
| `EngineStep` | 2.19 ms | 2.46 ms | 3.24 ms | **1.48x** | 22,172 → 22,509 |
| `ProjectView` | 30.7 µs | 31.0 µs | 31.7 µs | **1.03x** | 477 → 477 |
| `Validate` | 77.4 µs | 77.2 µs | 88.5 µs | **1.14x** | 1,914 → 1,914 |

---

## Milestone 2 Spec Compliance

| Spec Deliverable / Acceptance Criterion | Status | Evidence |
|---|---|---|
| Trusted-cartridge loader (`cartridge.star` + relative `load(...)`, pinned `go.starlark.net`) | Pass | `pkg/runtime/starlark/loader.go`, `go.mod` (`v0.0.0-20261221180255-43101ead1d42`), `TestVersionMatchesGoMod`, `TestLoader` |
| Lazy Go-backed `WorldReadOnly` userdata proxy (no eager graph marshaling) | Pass | `pkg/runtime/starlark/proxy.go`, `pkg/runtime/starlark/value.go`, `TestWorldIsLazy`, `TestScaleGridReadsAreLocal` |
| Fixed-point `fx.mul`/`fx.div` (truncate toward zero; no `math` module; float rejection at boundary) | Pass | `pkg/runtime/starlark/builtins.go`, `pkg/runtime/starlark/value.go` (`abi.ErrFloat`), `TestFixedPoint`, `TestValuesCrossingTheBoundary` |
| `on_step_end` hooks with explicit `step_kinds` filter in declared order | Pass | `pkg/runtime/starlark/loader.go`, `pkg/engine/step.go`, `TestHooksRunOnlyInTheirStepKinds` |
| Helpers: `mut.*`, `evt.*` (incl. `evt.emit` / `evt.public` / `evt.scoped`), `param.*`, `rng.*`, `ctx.alloc_id`, `ctx.next_event_id` | Pass | `pkg/runtime/starlark/builtins.go`, `pkg/runtime/starlark/proxy.go`, `TestMutationsAndEvents`, `TestRNG`, `TestStepBudgetOfVerb` |
| Step-budget circuit breaker (verb drops single batch + `script_error`; hook/scheduled/gate halts run) | Pass | `pkg/runtime/starlark/runtime.go`, `pkg/engine/step.go`, `TestStepBudgetOfVerb`, `TestStepBudgetOfWorldRules` |
| Minimal `monbattle` slice (2 species, 4 moves incl. `shell_guard` on `time+2`, knockout + `TimeDelta: 0` `"replacement"`, ordered `burn -> storm -> faint -> win`, `player`/`dm` lenses, actor-scoped `action_fizzled`) | Pass | `HEAD:cartridges/monbattle/*.star`, `TestPlaysToTheEnd`, `TestShellGuardIgnoresReplacementStep`, `TestBurnAndStormClampAtZero`, `TestDoubleFaintAndDraw`, `TestResume`, `TestVerifyRefusesOtherVersion` |
| Fog-of-war suite across `StateSnapshot`, `actor_chronicle`, `ResolveEnum`, and rejection errors | Pass | `TestFogOfWar` in `cartridges/monbattle/monbattle_test.go` |
| `cartridges/scale_grid` (~80–100 lines, 1k/10k/100k tiles) & `BenchmarkStarlarkScaleRatio` | Pass | `cartridges/scale_grid/cartridge.star` (77 lines), `pkg/runtime/starlark/bench_test.go` |

---

## Findings

### Bugs & Contract Gaps (Low / Medium)

#### 1. `ValidateInvariants` returns a non-empty reason when a script returns `True`
- **Where:** `pkg/runtime/starlark/runtime.go` (`ValidateInvariants`, `case starlark.Bool`)
- **Issue:**
  ```go
  case starlark.Bool:
      return bool(v), "an invariant is broken", nil
  ```
  When `v == starlark.True`, this returns `(true, "an invariant is broken", nil)`. `Engine` ignores `reason` when `ok` is `true`, so runs are unaffected, but any direct `abi.Runtime` caller or test receives a spurious violation message.
- **Fix:** Return `true, "", nil` when `bool(v)` is true, and `false, "an invariant is broken", nil` when false.

#### 2. `relation` and `actor` proxies use pointer equality, breaking `==` and `in`
- **Where:** `pkg/runtime/starlark/value.go` (`record`, `lazyList.Has`)
- **Issue:** `record` does not implement `starlark.Comparable`, so Starlark `==` falls back to Go struct/pointer equality. Because `WorldReadOnly.OutEdges`, `InEdges`, and `Actors` return fresh slices on each call, `newList` wraps pointers to different backing arrays:
  - `world.out_edges("e1", "r")[0] == world.out_edges("e1", "r")[0]` evaluates to `False`.
  - `r in world.out_edges("e1", "r")` evaluates to `False` via `lazyList.Has`.
  - In addition, if a non-pointer `abi.WorldReadOnly` containing a slice/map is ever compared (`world == world`), Go interface equality panics.
- **Fix:** Implement `CompareSameType` (`EQL`/`NEQ`) on `record` with value equality for `entity` (by ID or full record), `relation` (`FromID`, `RelType`, `ToID`, `Meta`), `actor` (`ActorID`, `Role`, `EntityID`, `Active`), and `request` (`ActorID`, `RequestID`).

#### 3. `Runtime.ProjectView` leaves `Step`, `Time`, and `StepKind` zero
- **Where:** `pkg/runtime/starlark/runtime.go` (`ProjectView`)
- **Issue:** `Engine.project` overwrites `v.Step, v.Time, v.StepKind` after calling `Runtime.ProjectView`, so engine callers are fine, but direct callers of `abi.Runtime.ProjectView` receive a `StateSnapshot` with zeroed `Step`, `Time`, and `StepKind`.
- **Fix:** Populate `out.Step, out.Time, out.StepKind = w.Step(), w.Time(), w.StepKind()` in `Runtime.ProjectView`.

#### 4. `openBundle` does not check that entries in `files` are strings
- **Where:** `pkg/runtime/starlark/loader.go` (`openBundle` / `loader.load`)
- **Issue:** `openBundle` verifies `files` and `config` are `abi.ValMap`, but never checks that each value in `files` has `Kind == abi.ValString`. A corrupted bundle with a non-string entry silently executes `src.String == ""` instead of failing with a bad-bundle error.
- **Fix:** Validate `v.Kind == abi.ValString` for every entry in `f.Map` inside `openBundle`.

#### 5. Minimal `monbattle` advertises `switch_monster` in `Affordances` even with an empty bench
- **Where:** `HEAD:cartridges/monbattle/cartridge.star` (`verbs` declaration)
- **Issue:** `switch_monster` has no `can_use` predicate. When a player has only one living monster remaining, `e.View(actor).Affordances` still lists `switch_monster` with `DynamicEnums: {"monster": []}` (worked around in `monbattle_test.go`'s `play()` helper via `if len(choices) > 0`).
- **Fix:** Add a `can_use` predicate on `switch_monster` checking that at least one non-active monster on the trainer's team has `hp > 0`.

---

### Minor Polish & Edge Cases

- **`CheckGate` shallow-copies module-level decisions** (`pkg/runtime/starlark/runtime.go`): Unlike `ProjectView`, `CheckGate` returns `*d` without cloning `AwaitedActors` or `RunRequestIDs`. Safe inside `Engine` today, but cloning prevents a caller from mutating a frozen module-global `gate.*` value.
- **`lens.entity` omits `owner_role` and does not sort `tags`** (`pkg/runtime/starlark/builtins.go`): `abi.Entity.Tags` specifies canonical sorting, and lenses cannot preserve `owner_role` when constructing masked entities with `lens.entity(...)`.
- **`awaitedV.Unpack` rejects `None`** (`pkg/runtime/starlark/builtins.go`): Passing `awaited=None` to `gate.run` or `gate.jump` fails (`got NoneType`), inconsistent with `requests`, `entities`, `relations`, `actors`, `props`, and `tags` which all accept `None`.
- **`TestShellGuardIgnoresReplacementStep` doesn't assert `guard_down.CausedBy`** (`cartridges/monbattle/monbattle_test.go`): `moves.star` sets `event_id = raised` on `guard_up` and `caused_by = [raised]` on `schedule_event`, and the engine propagates it onto `guard_down`. Asserting `guard_down` fired and carries `guard_up`'s ID would lock down cross-time causality through Starlark.
- **`faint_check` assumes `last_hit` is present** (`HEAD:cartridges/monbattle/cartridge.star`): If a test config starts an active monster at `hp: 0`, `active(world, p).get("last_hit")` returns `None` and `caused_by = [None]` errors. Using `[h] if h else []` avoids that footgun.
- **Unexposed minor context field:** `ctx.verb` is not exposed on `callCtx` (`pkg/runtime/starlark/proxy.go`), only relevant if a single Starlark handler serves multiple verbs. (`Mutation.LockKey` is also not exposed on `mut.*`, which is appropriately deferred to Milestone 5.)

---

## Heads-Up for In-Progress M3 / `@age/messages.star` Work

Two interactions noticed between M2 code and the current working-tree diff:

1. **`TestLoader` `"at"` case (`pkg/runtime/starlark/starlark_test.go:111`)**: Currently asserts `load('@age/messages.star', 'x')` fails with `"must be relative"`. This will fail once `@age/` stdlib loading in `loader.go` is tested; update the test to cover `@age/` resolution and an unknown `@other/...` prefix instead.
2. **`view.affordances` and `view.status` visibility inside `ResolveEnum`**:
   - In `pkg/engine/view.go`, `v.Affordances` is appended inside the verb loop while `v` is passed to `ResolveEnum`, so the comment on `view.affordances` (`// empty for resolvers`) only holds for the first verb—subsequent verbs' resolvers see earlier verbs' affordances. Pass a snapshot with `Affordances: nil` to `ResolveEnum` if they are meant to be empty.
   - In `pkg/engine/admission.go` (`checkArgs`), `e.project(...)` does not populate `view.Status`, whereas `e.view(...)` sets `v.Status = gate.Status`. A resolver inspecting `view.status` would see `""` during admission vs `"wait"`/`"run"` during `View()`.
