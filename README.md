# Anvil

An embedded key-value store written from scratch in Go, built to be **hammered and not
break**. Append-only log, checksummed records, crash recovery that truncates torn tails,
and a test suite whose job is to try to lose your data.

Full design, scope tiers and roadmap: **[DESIGN.md](DESIGN.md)**.

> **Status: Tier 0 complete.** A working durable store — append-only log plus an in-memory
> index (the Bitcask model). The LSM tree, compaction and the visualizer are Tiers 1–5 and
> are not built yet. Everything claimed below is measured, and the measurements are in
> [`results/`](results/).

---

## The durability contract

Stated first, because a contract you haven't written down can't be violated — or verified:

> A `Put` or `Delete` that returns `nil` has been fsynced to the log and will survive
> process death.

That holds when the store is opened with `Sync: true`, which is the default. With
`Sync: false` a write becomes durable when the OS decides it is. That mode is ~434x faster
and the contract above is simply false in it — see [Performance](#performance).

## Quick start

```bash
go run ./cmd/anvil -dir /tmp/anvil-demo
```

```
anvil> put name shreyaan
ok
anvil> get name
shreyaan
anvil> put name datta
ok
anvil> stats
keys       1
live       34 bytes
dead       63 bytes
log        97 bytes
amplif.    2.85x  (log size / live bytes)
```

That climbing amplification number is the whole reason Tier 1 exists: nothing compacts the
log yet, so every overwrite leaves its predecessor behind as garbage.

As a library:

```go
db, err := anvil.Open("/tmp/data", anvil.DefaultOptions())
defer db.Close()

db.Put([]byte("key"), []byte("value"))
val, err := db.Get([]byte("key"))
```

## How it works

**Write:** encode the record → append to the log → fsync (if `Sync`) → update the in-memory
index. The write is acknowledged only after the fsync returns.

**Read:** look the key up in the index to get an offset and size, then one `ReadAt`. Every
read is a single disk seek.

**Recover:** replay the log from byte zero, rebuilding the index. Stop at the first record
that fails its checksum or ends early, truncate the file there, and carry on. A crash
mid-append is a normal recovery path, not an error.

**Record format:**

```
+---------+---------+--------------------------------------------+
| crc32   | len     | body (len bytes)                           |
| 4 bytes | 4 bytes |                                            |
+---------+---------+--------------------------------------------+

body: seq(8) · op(1) · keylen(4) · vallen(4) · key · value
```

The checksum covers the body. It is the only thing that distinguishes a record that was
fully written from one that was half-written when the power went out.

### Three things that are easy to get wrong

- **Directory fsync.** Creating a file and fsyncing *the file* does not make the file's
  existence durable. The **directory** must be fsynced too, or the whole store can vanish.
  Anvil does this on creation ([`anvil.go`](anvil.go), `syncDir`).
- **Torn tails are normal.** A crash can cut the log at any byte offset. Recovery must
  discard exactly the partial record and keep every whole one before it — verified at
  *every* possible offset, see below.
- **macOS lies about fsync — unless you ask properly.** Plain `fsync()` on macOS returns
  before the data leaves the drive's write cache. Go's `File.Sync` issues `F_FULLFSYNC` on
  darwin, which is why the sync path here costs 2.8ms rather than microseconds.

## Tests

```bash
go test ./...
```

17 tests. Two of them are the point:

**`TestTruncationAtEveryOffsetIsTorn`** — encodes a record, truncates it at every possible
length, and asserts each one is reported as torn rather than silently decoded as something
shorter.

**`TestTornTailRecovery`** — writes 20 records, then truncates the log at **every byte
offset** and opens the store at each one. **621 subtests.** At every offset it asserts the
surviving keys form an unbroken prefix, since a gap would mean recovery accepted a record
it should have rejected, and that every surviving value is correct rather than merely
present.

## Results

### Crash survival

30 rounds of `kill -9` at a random point mid-write, verified against an oracle of writes
the store had acknowledged. Full method and provenance:
[`results/crash_kill9.md`](results/crash_kill9.md).

| Mode | Acked writes | Lost | Corrupted |
|---|---|---|---|
| `Sync: true` | 106 | **0** | **0** |
| `Sync: false` | 61,052 | **0** | **0** |

**Read that second row again.** With fsync *entirely disabled*, sixty-one thousand
acknowledged writes survived thirty hard kills without losing one.

That is not a durability result. It is proof that **`kill -9` does not test durability at
all.** `SIGKILL` kills the process; the OS page cache survives it and every buffered write
still lands. A store with no fsync discipline whatsoever passes this suite perfectly.

What the suite *does* prove is that the recovery and truncation logic is correct — which is
worth having, and is not the same claim. Testing real power loss requires dropping
un-fsynced writes at the fault point (a FUSE layer or `dm-flakey`). That's Tier 4 and it is
**not done yet**, so no power-loss claim is made here.

### Performance

`go test -bench=. -benchtime=2000x` · Apple Silicon, APFS, 100-byte values.

| Operation | ns/op | ops/sec |
|---|---|---|
| Put (`Sync: true`) | 2,824,940 | ~354 |
| Put (`Sync: false`) | 6,512 | ~153,000 |
| Get | 2,401 | ~416,000 |

Durability costs **434x** on this hardware. That is the honest price of `F_FULLFSYNC`, and
it's why real databases batch writes and offer group commit — which is Tier 5.

Reads are fast for a boring reason: the index is in memory, so a read is one map lookup and
one `ReadAt`. That advantage disappears at Tier 1, when data no longer fits in RAM.

## Honest limitations

- **The entire keyspace must fit in memory.** The index holds every live key.
- **The log never shrinks.** No compaction. Overwrite a key a million times and the log
  holds a million records. Tier 1.
- **No sorted iteration or range scans.** The index is a hash map, so `Keys()` is unordered.
- Single node. No replication, no transactions, no secondary indexes.
- **No power-loss testing.** See above — `kill -9` is a process-crash test only.
- Benchmarked at megabytes, not terabytes. Behaviour at scale is untested and unclaimed.
- Not compared against SQLite or Pebble yet. It will lose; that comparison is Tier 3.

## Roadmap

| Tier | What | State |
|---|---|---|
| 0 | Append-only log, in-memory index, crash recovery | **done** |
| 1 | WAL + skip-list memtable + SSTables + bloom filters | next |
| 2 | Compaction, tombstones, MANIFEST, range iterators | |
| 3 | Leveled vs tiered compaction, benchmarks vs SQLite/Pebble | |
| 4 | Crash harness in CI + power-loss fault injection | |
| 5 | Concurrency, group commit, snapshot reads | |

Built by [Shreyaan Datta](https://github.com/shreyaandatta).
