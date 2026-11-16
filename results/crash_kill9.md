# kill -9 survival, and what it doesn't prove

    generated   2026-08-13
    tier        1 (WAL + skip-list memtable + SSTables + bloom filters)
    hardware    Apple Silicon, macOS (APFS)
    method      scratch harness, 30-40 rounds per arm

---

## Method

A writer process opens the store and writes `key000000`, `key000001`, … in a loop. After
each `Put` returns `nil` — and only after — it writes the key to stdout, which is
unbuffered in Go and therefore one `write` syscall per acknowledged key. Stdout is
redirected to a file, so that file becomes an **oracle of writes the store promised were
durable**.

A supervisor kills the writer with `SIGKILL` after a random 50–300ms, then restarts it
against the same directory. Afterwards a verifier opens the store once more and checks
every key in the oracle.

**The asymmetry is deliberate.** The verifier checks that every *acknowledged* write is
present and correct. It does not check that unacknowledged writes are absent — a write that
reached disk just before the kill, before its acknowledgement could be printed, is
permitted. Acked-and-missing is a bug; unacked-and-present is not.

## The first run found a bug

The Tier 1 run was initially configured with the default 4 MB memtable. Both arms passed —
and both reported **`sstables: 0`**. Nothing had ever been flushed. The harness had
exercised the write-ahead log and nothing else, so it said nothing whatsoever about the new
code.

Rerun with a 16 KB memtable so that flushes actually happen mid-crash:

```
FATAL open: anvil: open table 359: sstable: corrupt: file shorter than footer
```

Killing the process partway through writing an SSTable left a partial `.sst` on disk. On
the next start the store tried to open it, failed, and **refused to come up at all** — one
badly timed crash turning into permanent, total data loss.

The fix is the standard one, and it was already written down in `DESIGN.md` §6.2 as
something to do: build the table under a `.tmp` name, fsync it, and `rename()` it into
place. `rename` is atomic on POSIX, so a `.sst` file either exists complete or does not
exist. Recovery deletes any `.tmp` debris, which costs nothing because the log is truncated
only *after* the rename — everything a partial table held is still in the log.

Two things worth recording about how this was found. Only the `Sync: false` arm found it:
with `F_FULLFSYNC` the writer managed 149 writes per run and never reached a flush at all.
And a passing test suite is not evidence when the configuration under test never reaches
the code in question — `sstables: 0` was the finding, not the `PASS` beside it.

Regression tests: `TestPartialSSTableDoesNotBrickTheStore`, `TestWriterPublishesAtomically`.

## Results after the fix

40 rounds per arm, 16 KB memtable so flushes happen constantly.

| Arm | Acked writes | Lost | Corrupted | SSTables created |
|---|---|---|---|---|
| `Sync: true` | 139 | 0 | 0 | 0 (too slow to reach a flush) |
| `Sync: false` | 19,462 | 0 | 0 | **536** |

The second row is the one that matters: 536 SSTables written, published and reopened across
40 hard kills, with the flush path interrupted at arbitrary points, and not one
acknowledged write lost.

## What this proves

The recovery path is correct. Across eighty hard kills at arbitrary points, every torn WAL
tail was detected by its checksum and truncated, every partial SSTable was discarded as
debris, every complete one was reopened, and the store was writable again afterwards.

## What this does not prove

**It does not prove anything about durability.**

The `Sync: false` arm has no fsync discipline at all, and it passed with 19,462
acknowledged writes intact — 140x more than the durable arm, and just as lossless.

`SIGKILL` kills the *process*, not the machine. The OS page cache is untouched, so every
buffered write the dead process made is still queued and still lands on disk. From the page
cache's point of view nothing happened.

So a `kill -9` suite cannot distinguish a correctly-fsynced store from one that never calls
fsync at all. Any project claiming durability on the strength of `kill -9` has measured its
recovery logic and called it something else.

Testing actual power loss means discarding un-fsynced writes at the moment of the fault —
a FUSE layer or `dm-flakey` that drops anything not explicitly synced. **Not done. No
power-loss claim is made.** That is Tier 4.

## Cost of the contract

From `go test -bench=. -benchtime=1000x`:

| Operation | ns/op | ops/sec |
|---|---|---|
| Put, `Sync: true` | 2,822,981 | ~354 |
| Put, `Sync: false` | 9,717 | ~103,000 |
| Get, memtable hit | 2,280 | ~438,000 |
| Get, across SSTables | 5,579 | ~179,000 |
| Get, absent key | 3,523 | ~284,000 |

**290x.** On macOS, Go's `File.Sync` issues `F_FULLFSYNC`, which flushes the drive's own
write cache rather than merely handing data to the OS. Plain `fsync()` on darwin returns
earlier and does not guarantee the data survives power loss — the same distinction this
document is about, appearing again one layer down.

An absent key is *cheaper* than a present one (3.5µs vs 5.6µs) because the Bloom filters
reject it without a disk read. At the SSTable level, where the measurement is not diluted
by the memtable, the gap is starker: **110 ns for an absent key against 2,108 ns for a
hit — 19x.**

## Reproducing

The numbers above came from a scratch harness outside the repo. It has since been replaced
by a committed, seeded one, [`cmd/crashtest`](../cmd/crashtest), which also overwrites and
deletes (the scratch harness only ever wrote fresh keys) and runs nightly in CI:

```bash
go run ./cmd/crashtest -rounds 40 -sync=false -memtable 16384
```

This document gets rerun and replaced with numbers from that matrix at Tier 4.
