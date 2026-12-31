# AGE: Agentic Game Engine

A headless, deterministic engine for multi-agent, asymmetric and zero-player
simulations. Pure Go, no CGO. This is Milestone 1 of spec v0.3.1: the core
engine, driven by Go test cartridges, with the v0.3.2 hooks from Tab 2 of the spec.

- `pkg/abi`: typed values (no floats), the canonical binary codec, and the `Runtime` interface a cartridge implements
- `pkg/store`: in-memory world graph with a copy-on-write overlay, the `AGE_MERKLE16_V1` state hash, and SQLite or in-memory save files
- `pkg/engine`: the sequential step pipeline, plus resume, verify and fork

```sh
CGO_ENABLED=0 go test ./...
go test -race ./...   # the race detector itself needs CGO and a C compiler
go test -run '^$' -bench='BenchmarkScaleRatio|BenchmarkLongHistory100k' -benchmem ./pkg/...
```
