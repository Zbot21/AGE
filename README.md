# AGE: Agentic Game Engine

A headless, deterministic engine for multi-agent, asymmetric and zero-player
simulations. Pure Go, no CGO. This is Milestone 5 of spec v0.3.1 (with the v0.3.2
hooks, the messages library and the story records from its Tab 2): the core engine,
the Starlark cartridge runtime, the `age` command, example cartridges, play over
MCP and HTTP, steps in which everybody acts at once, and tools that look back at a run.

- `pkg/abi`: typed values (no floats), the canonical binary codec, and the `Runtime` interface a cartridge implements
- `pkg/store`: in-memory world graph with a copy-on-write overlay, the `AGE_MERKLE16_V1` state hash, and SQLite or in-memory save files
- `pkg/engine`: the step pipeline, sequential and simultaneous, plus resume, verify and fork
- `pkg/conflict`: finds which actions of a simultaneous step are in each other's way, and the builtin policies
- `pkg/runtime/starlark`: loads cartridges and runs them behind a lazy, read-only world
- `pkg/transport/cli`: seats people at the terminal and cartridge bots at a run's actors
- `pkg/transport/mcp`: compiles a cartridge's verbs into MCP tools and an actor's lens into resources
- `pkg/transport/http`: the same run as a JSON API with server-sent events
- `pkg/transport/host`: what those two share: who is calling, the action contract, and the loop that runs steps
- `pkg/archive`: reads a save file, live or crashed, without changing it: past states, timelines, causes, what actors saw
- `pkg/story`: writes a run down as Markdown or JSON lines, and compares a run with its fork
- `pkg/studio`: serves AGE Studio, a page to look through a run step by step, as the raw world or as one actor saw it
- `cmd/age`: the command line
- `cartridges/monbattle`: a two-trainer battle with fog of war, a referee, spectators and a greedy bot
- `cartridges/mafia`: a social deduction game for seven, with debates, secret votes, orders at night and false evidence
- `cartridges/scarred_world`: two polities use up a deposit; 200 years later a successor joins over the network
- `cartridges/scale_grid`: 100 foragers, or 200 at once, on 1k to 100k tiles, for benchmarks
- `viewports/mafia`: draws the mafia game as a round table in Studio

```sh
CGO_ENABLED=0 go test ./...
go test -race ./...   # the race detector itself needs CGO and a C compiler
go test -run '^$' -bench='BenchmarkScaleRatio|BenchmarkLongHistory100k' -benchmem ./pkg/...
go test -run '^$' -bench='BenchmarkStarlarkScaleRatio' -benchmem ./pkg/...
go test -run '^$' -bench='BenchmarkMonbattle100Matches' -benchmem ./...
go test -run '^$' -bench='BenchmarkSimultaneousScaleRatio' -benchmem ./...
go test -run TestScale -v ./pkg/studio   # how long Studio takes with 100k entities, 10k steps, 1.2M events
```

## Playing

```sh
go build ./cmd/age
./age run cartridges/monbattle --seed 42 --db match.sqlite \
    --actor p1:player=cli --actor p2:player=bot:greedy --actor ref:dm=cli
./age resume match.sqlite                              # everybody sits where they sat
./age resume match.sqlite --cartridge new/monbattle    # go on under new rules
./age replay --verify match.sqlite [--from-checkpoint]
./age fork match.sqlite --step 5 --out other.sqlite --note "what if"
./age inspect match.sqlite
./age story export match.sqlite --include-rationales --out match.md
./age story diff match.sqlite other.sqlite
```

People at one terminal take turns; each is shown only their own actor's view, and
nobody is told what another has chosen. A `dm` may act before every turn, type `force`
to let the cartridge choose for whoever is absent, or press Enter to go on. An upgrade
with `--cartridge` keeps the config of the run and is refused when a queued event names
a hook the new cartridge lacks. `replay --verify` refuses to run under another engine
or Starlark version than the run was recorded with.

The save file keeps the changes of every step, compressed. `--audit-mode full` keeps
them as plain JSON and `--audit-mode off` leaves them out; `fork` then replays the inputs
from the checkpoint before the step, which needs the run's own engine and Starlark
version. The run itself, and its hashes, are the same in all three.

`--config options.json` or `--config-json '{"max_rounds": 5}'` gives a cartridge its
options, as a JSON object without fractions. They are saved with the run. Seven bots
play mafia like this:

```sh
./age run cartridges/mafia --seed 7 --db mafia.sqlite --config-json '{"enable_framer": true}' \
    $(for i in 1 2 3 4 5 6 7; do echo --actor p$i:player=bot:heuristic; done)
```

The options of mafia are listed at the top of `cartridges/mafia/setup.star`, and its
rules in `cartridges/mafia/rules.md`.

## Claude in the seats

`age run world.yaml` plays a run described in a file, and starts the models itself.
`--validate` checks the file without spending a token. Claude can sit in a seat through
the Messages API (`anthropic`) or as Claude Code (`harness:claude`):

```yaml
version: 1
cartridge: ./cartridges/monbattle
save: ./match.sqlite
seed: 42
stop: { max_cost_usd: 1.00 }
pricing:   # USD per million tokens; without a price the cost is unknown, not 0
  claude-opus-5-5: { input: 4.00, cached_input: 0.20, cache_write: 5.00, output: 20.00 }
  "harness:claude/claude-haiku-5-5": { input: 0.10, cached_input: 0.01, cache_write: 0.20, output: 0.50 }
backends:
  api:  { kind: anthropic, max_concurrent: 4 }        # reads ANTHROPIC_API_KEY
  code: { kind: "harness:claude", max_concurrent: 2 } # uses the signed-in `claude`
seats:
  p1: { role: player, backend: api, model: claude-opus-5-5, params: { effort: low } }
  p2: { role: player, backend: code, model: claude-haiku-5-5, params: { effort: low } }
```

- `anthropic`: `effort` and `betas` in `params` go where the API wants them, and
  `anthropic_version` replaces the default `2026-10-21`, which accepts no `temperature`,
  `top_p` or `top_k`. All other params are sent as they are, except the ones the runner
  sets itself: `model`, `messages`, `system`, `tools`, `tool_choice` and `stream`.
- `harness:claude`: one `claude -p` per turn, which remembers nothing but the seat's
  notebook. It has only the game's tools and loads no settings files, so that no hook or
  second model plays along. `allow_host_tools: true` gives back those built-in tools
  that need no permission, such as reading files. `effort` is the only param it uses. An
  `args_template` replaces every argument, and has to include
  `--output-format stream-json --verbose` for usage and notes to be recorded, and
  `--include-partial-messages` for the usage of a turn that is cut short. It stays
  signed in through `CLAUDE_CONFIG_DIR` or `HOME`; name an API key in `pass_env`.
- Claude Code tells its model the email address of the account it is signed in to. A
  model could repeat it in a message or a rationale, which the save file keeps. Sign in
  with another account if that matters.
- Claude Code writes its prompt cache for an hour, at a higher price than the API
  runner's five minutes. A price under the full `harness:claude/<model>` comes before the
  model's own.

## Playing over the network

```sh
./age run cartridges/monbattle --seed 42 --db match.sqlite \
    --mcp-http 127.0.0.1:8080 --http 127.0.0.1:8081 \
    --actor p1:player=token:SECRET1,model=some-model --actor p2:player=bot:greedy \
    --actor ref:dm=token:SECRET2 --actor eve:spectator=token:SECRET3
```

An actor with `token:<bearer_token>` acts through whatever sends that token, over
either listener. `mcp-stdio` instead binds one actor to an MCP client on standard input
and output; everything else is then printed to standard error. `cli` and `bot:` actors
can play in the same run (`cli` not beside `mcp-stdio`). A run stops when a person at
the terminal quits, when the stdio client leaves, or on Ctrl-C, and can be resumed. When
it ends, the servers stay up for one `--action-timeout`, so that everybody can see how.

The servers speak plain HTTP, so tokens cross the wire unencrypted. Listen on localhost,
or put a proxy with TLS in front. Tokens are not saved: `age resume` prints new ones for
actors not named by `--actor`.

The rules may create actors while the run goes on. With `--mcp-http` or `--http` such an
actor gets a token of its own, printed on standard error, unless somebody plays it
already. It counts as connected (`world.connected_actors()`) once its client first comes.
An actor that the rules retire loses its access at that step: its token stops working and
its open calls and streams end. If it is created again in a later step it gets another
token; retired and created again within one step, which is how rules change a role, it
keeps the one it has. Programs
that embed `pkg/transport/host` receive the tokens through `Options.OnToken`.

Every verb of the actor's role is an MCP tool, and the list stays the same from turn to
turn. An action carries a `request_id` and, as `basis_step`, the step of the state it was
decided on. The call blocks until the action is settled, for at most `--action-timeout`
(30s), and returns `status`, the actor's `state`, the `chronicle` since `basis_step` and
the `affordances`. A repeated `request_id` acts only once and gets the original outcome.
After `pending`, repeat the call or use `wait_for_turn(since_step)`.

| MCP | HTTP | |
| :-- | :-- | :-- |
| tool `<verb>` | `POST /v1/actions` `{request_id, basis_step, verb, args, rationale}` | act |
| | `POST /v1/controls` `{control_id, kind}` | `force_advance_step` or `advance`, for a `dm` only |
| tool `wait_for_turn` | `GET /v1/events` (SSE) | wait for a step that concerns the actor; the stream closes with an `ended` event |
| `age://view/state` | `GET /v1/view/state` | what the actor sees and may do |
| `age://view/chronicle?since_seq=N` | `GET /v1/view/chronicle?since_seq=N` | what the actor saw happen |
| `age://cartridge/rules` | `GET /v1/cartridge/rules` | `rules.md` of the cartridge |
| tool `read_channel`, `age://view/channel/{id}?after_seq=N&limit=K` | | messages of a channel, however old, if the cartridge has channels |

`--mcp-dynamic-enums` puts the legal choices of the moment into the tool schemas and
announces each change, at the price of the clients' prompt caches.

For the story of a run, `input_log` notes with every action its `rationale` (which
`--require-rationale` insists on), the `model=` of its actor, and a hash of the view the
actor had been served at `basis_step`. With `--record-views` those views themselves are
saved in `actor_views`, compressed with zstd, and reads of the chronicle and of channels
in `actor_resource_reads`. There is one view per step and actor: if an actor acts twice
at the same step and its view changed in between, only the first view is saved. An actor
that acts right after a resume without looking first has no hash. No player sees any of it, and it does not change the run.

## Looking back at a run

```sh
./age story export match.sqlite --format jsonl --min-salience 0 --reconstruct-views > match.jsonl
./age story diff match.sqlite other.sqlite
```

`age story export` tells what happened: who played and with which model, the events of
`--min-salience` (50) or more with what triggered and caused them, and every action with
its outcome. It is written for the operator and shows hidden roles and private events.
`--include-rationales` and `--include-channels` add why actors said they acted, and the
messages of `@age/messages.star` with who really sent them. `--from` and `--to` select steps.
`jsonl` gives one record per line (`AGE_STORY_V1_JSONL`), told apart by `record_type`.

`age story diff` lines up a run and its fork by time and kind of step, however many steps
each took. It names what was changed, a model or the rules, and shows the first five steps
after the fork and those with an event of `--min-salience`.

Two flags check what each actor had seen when it acted:

| | `--verify-views` compares with the views that `--record-views` kept | `--reconstruct-views` rebuilds the world and applies the rules again |
| :-- | :-- | :-- |
| `verified_recorded` | the view kept has the hash in the log | |
| `verified_reconstructed` | | a rebuilt view has it |
| `not_reproduced` | | none has it; that is no proof of tampering |
| `unverifiable` | nothing was kept, or there is no hash | no hash, or the run used another engine or Starlark version |
| `mismatch` | a view that was kept contradicts its own hash | the same |

`--strict-verify` exits with 1 if there is a `mismatch`, and only then.

`inspect`, `story`, `studio`, `fork` and `replay` open the save file read-only. A run that crashed
keeps its last steps in a `-wal` file beside it. They are read from there, and neither
file changes by a byte. SQLite may leave a `-shm` file, or an empty `-wal`, beside the save
file. In a directory that cannot be written to, a temporary copy is read. `story` and `studio` keep an
index in `<db>.ageidx`, which can be deleted at any time, or in memory if it cannot
be written.

Programs can use `pkg/archive` directly:

```go
r, err := archive.Open("match.sqlite", archive.Options{CacheBudgetBytes: 512 << 20})
st, gate, err := r.StateAt(120)              // shared: change only a st.Clone()
buckets, err := r.TimelineBuckets(0, 10_000, 200)
graph, err := r.CausalSubgraph("ev_17", 3, 2) // depth of causes, of effects
```

A state is rebuilt from the nearest checkpoint or cached state, so in long runs
`--checkpoint-every` sets how long a jump takes. A run saved with `--audit-mode off` is
rebuilt by applying the rules again, which needs its engine and Starlark versions. Two
limits: the log only has the step of a read, so one that fell between two actions of an
actor in the same step is listed with the first; and when more than 256 inputs came before
an action in its step, only the first and last 128 moments are tried to rebuild its view.

### AGE Studio

```sh
./age studio match.sqlite                                  # then open http://127.0.0.1:8090
./age studio game.sqlite --viewports-dir viewports --compare fork.sqlite
./age studio live.sqlite --follow --dm-http http://127.0.0.1:8080 --dm-token "$DM_TOKEN"
```

The page has the timeline at the bottom, what happened and what was said on the left, the
world in the middle, and who acted and why on the right. It needs no internet and no build.

| Key | |
| :-- | :-- |
| ← and → | one step back or on |
| [ and ] | to the last or next event of salience 50 or more |
| Space | play and pause |
| Home and End | to the first or last step |

Drag on the timeline to go through the steps. Scroll on it to zoom, and drag with shift to look further. Click an event to see what caused
it and what came of it.

- **Lens**: the raw world shows everything, also the reasons and models of all actors. The
  lens of an actor shows what that actor could see at the chosen step, by the role it had
  then. Highlight Fog-of-War adds what was hidden from it. The timeline itself, with its
  phases and salience, always shows the raw run.
- **`--compare`** puts a fork beside its run, lined up by time and kind of step. Where only
  one of them has a step the other side stays empty.
- **`--follow`** keeps up with a run that goes on in another process, without holding it up.
- **`--dm-http` and `--dm-token`** are the `--http` address of a live run and the token of an
  actor of role `dm` in it. The page can then force a step on, which names the seats that have
  not acted, advance, and send any action as that dm. The token stays in the `age` process:
  the browser never gets it.
- **`--cache-budget`** (512M) bounds the memory for rebuilt worlds, shared by a run and its fork.

Studio has no login. Whoever can open the page sees all secrets of the run and can act as
the dm if that is set up, so leave `--addr` on this machine unless you trust the network. On a network, open it by IP
address or by a local name such as `box` or `box.lan`: names of the internet are refused, so
that no web page can reach it through one.

### Viewports

Any cartridge gets tables of its entities and relations and a map: by `x` and `y` or `row`
and `col` if entities have them, else as a graph. `--viewports-dir <dir>` adds more for the
cartridge named in `<dir>/<cartridge>/`. These files are no part of a cartridge, so changing
them changes no hash. Both are optional, and both are ES modules.

`hints.js` tells the default views what to draw:

```js
export function computeUiHints(frame) {
  return {
    layout: "circle_table",     // or auto, grid, coords_2d, cards
    theme: "night",             // or day
    banner: { text: "Night falls", status: "warning" },
    entities: { "body:p1": { label: "Ann", badge: "mayor", color: "#d28e05", status: "asleep", seat: 0 } },
    edges: [{ from: "body:p1", to: "body:p2", style: "dashed", label: "votes" }],
  };
}
```

`viewport.js` draws everything itself, as `viewports/mafia/viewport.js` does:

```js
export function mountViewport(containerEl, hostBridge) {
  return {
    render(frame) { containerEl.textContent = `step ${frame.step}`; },
    destroy() {},
  };
}
```

`hostBridge.selectEntity(id)` and `hostBridge.selectEvent(eventId)` select something in the
page around. A frame has `step`, `time`, `stepKind`, `lastStep`, `activeLens` ("raw" or
"actor:p1"), `role`, `worldOrSnapshot` (`entities`, `relations`, `actors`, `kinds`, `total`
and `truncated`: it holds 500 entities at most), `lensDiff` (what the fog hides, or null),
`stepEvents`, `actions`, `channels` and `compareFrame`, the same of the other run, or null.

They run in an iframe with `sandbox="allow-scripts"` and an origin of its own. They cannot
read the page, its cookies or the API, and can reach no other server. Pictures, styles and
fonts may lie beside them in the directory; name them by `new URL("art/table.png", import.meta.url)`.
They still see all that the frame has, so use only files that you trust.

## Writing a cartridge

`cartridge.star` calls `cartridge(...)` once, with keyword arguments. Other files
are reached with relative `load(...)`. A `rules.md` beside it is the rulebook that
players can read. There is no `print`, `math`, clock or file access.

| Argument | Function | Returns |
| :-- | :-- | :-- |
| `init`, `on_migrate`, `hooks=[hook(name, f)]`, `on_step_end=[hook(name, f, step_kinds=[...])]` | `f(ctx, world)` | a list of `mut.*` and `evt.*` values, nested as you like |
| `verbs=[verb(name, f, roles, params, can_use, description, staleness)]` | `f(ctx, world, args)` | the same, or `reject(message)`, which the player sees |
| `can_use` of a verb | `f(ctx, world)` | bool |
| `check_gate` (required) | `f(world, pending, controls)` | `gate.wait`, `gate.run`, `gate.jump` or `gate.ended` |
| `arbitrate` | `f(ctx, world, requests)` | the requests in order, `gate.cancel(request)`, `evt.*` |
| `validate` | `f(world, dirty)` | None, or the reason why the world is broken |
| `default_action` | `f(ctx, world)` | `action(verb, args)` for an absent actor when a step is forced, or None |
| `bots={name: f}` | `f(ctx, view)` | `action(verb, args, rationale)`; sees only its actor's own view, including `view.affordances` |
| `project_view` (required) | `f(ctx, world)` | `lens.view(entities, relations, actors)` |
| `resolvers={name: f}` | `f(ctx, view)` | the choices of a `param.dynamic_enum`; sees only the actor's own view |

| `conflict_policy` | `f(ctx, world, batches, conflicts)`, or `"builtin:first_wins"`, `"builtin:reject_all"` | `resolve(accept, drop, mutations, events)`; see below |

An entity put in `lens.view` straight from the world is shown whole. Build one with
`lens.entity(id, kind, props, tags)` to show part of it.

`max_steps` (default 5 million) bounds every call, `init_max_steps` (1 billion) bounds
`init` and `on_migrate`. A verb that runs out loses only its own action; a hook or
gate that runs out halts the run. The bounds stop
endless loops, not hostile code: work inside one builtin call is not counted, and text
made from an absurdly deep value (millions of levels) can crash the process. Run only
cartridges you trust.

### Acting at the same time

In a step of `exec_mode="simultaneous"` (an argument of `cartridge`, and of a single
`gate.run`) every verb sees the world as it was before anybody acted. What they return is
then merged. Several `mut.add` to one property add up. Actions are in conflict when they

- write the same property, tag, owner, relation, actor or scheduled event (`write_write`);
  `stats` and `stats.hp` overlap, and `mut.add` conflicts with a set or delete,
- change what another deletes or unlinks (`delete_modify`), or
- name the same `lock_key`, which every `mut.*` takes (`lock_contention`).

An action takes effect as a whole or not at all. By default, or with
`builtin:first_wins`, the one that `arbitrate` put first wins, and `builtin:reject_all`
drops everybody in the conflict. A function of the cartridge can instead accept or drop
each batch and add changes and events of its own, for instance to share what is left:
see `ration` in `cartridges/scarred_world`. If the merged world fails `validate`, actions
are left out one by one, the lowest in the order first, and the rest is resolved again.
One bad action high in the order can therefore cost everybody below it their turn.
Whoever is dropped is told `action_conflict` or `invariant_violation`.

## Channels and conversations

`load("@age/messages.star", "messages")` brings a library for channels, messages and
discussion phases. They are ordinary entities and relations; the engine knows nothing
of them. The library's source goes into the save file with the cartridge, so a run
keeps the version it started with. `pkg/runtime/starlark/testdata/parley` is a small
cartridge that uses all of it.

| Helper | Use |
| :-- | :-- |
| `messages.channel(id, name, visibility_mode, history_policy, ...)` | creates a channel: who reads it, whether newcomers read what came before, caps, lock, `hot_window` |
| `messages.join(world, entity_id, channel_id, can_read, can_write, hidden_member)` | makes an entity a member from now on; `hidden_member` is a wiretap only the DM sees |
| `messages.phase(...)`, `messages.begin_phase(world, ...)` | creates the phase entity; moves to the next phase and resets speakers, passes and counts |
| `messages.register_verbs(registry, roles, forging, forge_roles, delays, referee_roles)` | adds `post_message` and `pass`, their resolver and the delivery hook to a dict of `cartridge(...)` arguments |
| `messages.phase_gate(world, pending, controls, step_kind, time_delta, referees)` | the gate decision for `talking_stick`, `open_floor` and simultaneous phases |
| `messages.project_channels(actor_id, role, world, window_mode, k, max_bytes)` | one entity per channel the actor may use, with a window of its messages |
| `messages.compact_channels` | `on_step_end` hook that drops delivered messages beyond each channel's `hot_window` |

A dropped message stays in the chronicle of everybody who could read it, and of nobody
else, so what an actor can read does not depend on `hot_window`. For the same reason
`full_on_join` needs a channel opened by role or to the public: membership alone cannot
open past events to a newcomer.
