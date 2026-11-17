# Anvil — project briefing

> **Scope: this file is about the `anvil/` directory only.** It sits inside a folder
> that holds many unrelated projects. Nothing here applies to any sibling project
> (Pulse, quorum, HomeLingo, portfolio, …). If you are working outside `anvil/`,
> ignore this file entirely.

Anvil is an embedded LSM key-value store in Go, built from scratch. It is a portfolio
project with three differentiators:

- two crash suites that prove different things: SIGKILL (recovery) and simulated power
  loss (durability);
- a live visualizer fed by the engine's event stream;
- an honest benchmark against SQLite and Pebble that publishes the losses.

`DESIGN.md` is the source of truth for scope and intent. `README.md` is the public face.

## The rule that matters most

**The user writes the core engine logic by hand** (DESIGN.md §2). An interviewer will
question them three levels deep about it. Claude must **not** write these in the repo:

- compaction (`Compact()` in `compact.go`)
- the MANIFEST/CURRENT metadata switch-over
- the recovery path
- the skip list

Claude **may** write the plumbing around them: the harnesses, tests, events, the
visualizer, benchmarks, CI, docs and CLI. Explaining, reviewing or pointing at bugs in
the user's engine code is fine. If a reference implementation is needed to validate
tests, write it in the scratchpad and throw it away. Never commit it.

Two pieces of engine-adjacent code were written by Claude and the user should read them
before defending them: the range scan (`scan.go`, a k-way merge) and the table iterator
(`internal/sstable`, `Iterator`). The filesystem seam (`internal/vfs`) is a mechanical
swap of `os` calls and changes no logic.

## Status (as of 17 Nov 2026)

| Tier | What | State |
|---|---|---|
| 0 | Append-only log, in-memory index, recovery | done |
| 1 | WAL, skip-list memtable, SSTables, bloom filters | done |
| 2 | Compaction, MANIFEST, range iterators | **in progress.** Done: event stream, live visualizer, range scans, compaction contract tests. **Next: the user writes `Compact()` and the MANIFEST.** |
| 3 | Leveled vs tiered, benchmarks vs SQLite/Pebble | benchmark done (`bench/`, `results/bench.md`). Leveled vs tiered needs compaction first. |
| 4 | Crash harness in CI, power-loss fault injection | done: nightly SIGKILL suite and simulated power-loss suite |
| 5 | Concurrency, group commit, snapshots | not started (engine work, the user's) |

When `Compact()` stops returning `ErrNotImplemented`, four things switch on by
themselves: the 9 contract tests, kills mid-compaction in `cmd/crashtest`, power cuts
mid-compaction in `powerloss_test.go`, and the Compact button in the visualizer.

## Layout

```
anvil.go            Store: Open/Put/Get/Delete/Flush/Stats, WAL replay, flush ordering
compact.go          ErrNotImplemented + Compact() stub (USER WRITES THIS)
scan.go             Scan(start, end, fn): k-way merge over memtable and tables
inspect.go          Tables(), MemEntries(): read-only views for tools
compact_test.go     9 strategy-neutral contract tests; skip while Compact is a stub
powerloss_test.go   the power-loss suite (see below)
scan_test.go        range scans against a sorted-map model
events_test.go      store event tracing, drop-when-full
internal/record     WAL record format: crc32, len, seq, op, key, val
internal/memtable   skip list
internal/sstable    data blocks, index, bloom block, footer; Reader, Iterator
internal/bloom      bloom filter
internal/vfs        the filesystem seam: OS, and Fault (drops what was not fsynced)
internal/vizui      built visualizer bundle, embedded by cmd/anvil-viz (committed)
events/             bounded non-blocking Bus + NDJSON-over-Unix-socket server
cmd/anvil           CLI REPL: put/get/del/scan/keys/tables/stats/flush/compact
cmd/anvil-viz       visualizer server: HTTP API, SSE event stream, workload generator
cmd/crashtest       SIGKILL harness
viz/                visualizer front end: React + TypeScript + Canvas, Vite (dev port 5181)
bench/              benchmark vs SQLite and Pebble. Its own Go module, on purpose.
results/            crash_kill9.md, power_loss.md, bench.md (published results)
web/                landing page: Vite + three.js + Lenis (dev port 5180)
.github/workflows   ci.yml (every push) · crash.yml (nightly 02:17 UTC + manual)
```

## Invariants to keep

- **Durability contract:** a `Put` that returns nil has been fsynced to the WAL and
  survives process death and power loss. Don't weaken this silently.
- **All engine file I/O goes through `s.fs`** (`internal/vfs`), never `os` directly.
  That is what lets the power-loss suite drop unsynced writes. Compaction must follow it.
- **Reads go newest-first:** memtable, then tables in newest-to-oldest order. The first
  hit wins, and a tombstone hit means the key is not found. `Scan` follows the same rule.
- **Files are published atomically:** write `.tmp`, fsync it, rename it, then fsync the
  directory.
- **Events never block writes.** The bus drops events when full and counts the drops
  (`Stats.EventsDropped`). Every method is nil-safe. Guard any costly event construction
  with `s.ev.Enabled()`.
- **Tombstones:** one may be dropped only when no older table outside the compaction
  could still hold the key. Dropping one too early brings deleted keys back.
- **Compaction must be crash-safe in this order:** the output is durable, then the
  switch-over is atomic (MANIFEST plus a rename of CURRENT), then the inputs are deleted.
  A throwaway compaction that deleted its inputs one by one after publishing was caught
  by the harness: deleted keys came back.
- **The engine's `go.mod` has no dependencies.** Pebble and SQLite live in `bench/`'s
  module only.
- **Published numbers are measured, never estimated.** Every figure in the README and on
  the landing page is in `results/` with the command that produced it.

## The two crash suites

They prove different things. Never blur them.

| Suite | Where | Fault | Proves |
|---|---|---|---|
| Process crash | `cmd/crashtest` | SIGKILL at a random moment | recovery is correct |
| Power loss | `powerloss_test.go` + `internal/vfs.Fault` | drops whatever was not fsynced | the fsync discipline is correct |

**SIGKILL** leaves the page cache intact, so a store with fsync off passes it perfectly.
The supervisor re-execs itself as a child running a seeded workload; the child acks each
write over stdout only after it returns nil; those acks are the oracle.

**Power loss** runs the store on an in-memory filesystem that tracks what was fsynced
(file contents and directory entries separately). It cuts power before every filesystem
operation of a fixed workload in turn, and at random points across thousands of seeds.
It also asserts that broken setups (Sync off, dropped fsyncs) ARE reported as losing
data. It is a simulation, not a real power cut; say so wherever it is cited.

Verdicts in both: LOST, STALE, RESURRECTED, PHANTOM, CORRUPT.

## The visualizer

`go run ./cmd/anvil-viz` opens a real store (32 KB memtable so flushes are frequent) and
serves the UI at `http://127.0.0.1:7077`. The server only binds to localhost and refuses
cross-origin writes.

- The UI is built from events plus a half-second poll of `/api/state`. The table list
  always comes from the server; the memtable and log come from events.
- `viz/src/scene.ts` is the model, `render.ts` draws it, `engine.ts` connects it.
- Palette and type follow the landing page (`web/src/style.css`): near-black steel,
  amber for writes and the primary action, cyan for reads, red for tombstones.
- **After changing anything in `viz/`, run `npm run build` there and commit
  `internal/vizui/dist`.** The Go binary embeds that folder; it is not rebuilt by `go`.

## Commands

```bash
go test -race ./...                           # what CI runs (plus gofmt + vet)
gofmt -l . && go vet ./...
go run ./cmd/anvil-viz                        # the visualizer, http://127.0.0.1:7077
go run ./cmd/anvil -dir /tmp/demo             # the REPL
go run ./cmd/crashtest -rounds 200            # SIGKILL suite, durable arm
go run ./cmd/crashtest -sync=false -rounds 1000 -memtable 16384   # the bug-finding arm
go test -run 'PowerLoss|SyncOff' -v .         # power-loss suite (under a second)
ANVIL_POWERLOSS_SEEDS=25000 go test -run TestPowerLossRandom -v . # nightly size
go test -run Compaction -v .                  # the compaction contract (skips until written)
cd bench && go run . -n 1000000 -reads 200000 -scans 5000         # the published benchmark
cd viz && npm run dev                         # UI dev server on :5181 (needs anvil-viz running)
cd viz && npm run build                       # rebuild the embedded bundle
cd web && npm run dev                         # landing page on :5180
```

## Working notes

- Go 1.23 and only the standard library in the engine. Don't add dependencies casually.
- CI fails on gofmt, so run `gofmt -w` before committing.
- Put Unix socket paths in tests under `/tmp` (`os.MkdirTemp("/tmp", …)`).
  `t.TempDir()` on macOS can exceed the socket path length limit.
- zsh on this machine has no `timeout` command.
- Tone of docs: honest, with limitations and losses stated plainly. README has an
  "Honest limitations" section; keep it accurate when behaviour changes.
- Commit/push only when asked. Remote: `github.com/shreyaandatta/anvil`, branch `main`.
