# Anvil

An embedded key-value store written from scratch in Go, built to be **hammered and not
break**. Append-only log, checksummed records, crash recovery that truncates torn tails,
and a test suite whose job is to try to lose your data.

Full design, scope tiers and roadmap: **[DESIGN.md](DESIGN.md)**.
Landing page: **[anvilbysd.vercel.app](https://anvilbysd.vercel.app)**.

> **Status: Tier 1 complete.** Write-ahead log, skip-list memtable, immutable SSTables with
> per-table Bloom filters, and recovery from both a torn log and a partial table.
> Compaction, the benchmark suite against SQLite/Pebble, and the visualizer are Tiers 2–5
> and are not built yet. Everything claimed below is measured, and the measurements are in
> [`results/`](results/).

---

## The durability contract

Stated first, because a contract you haven't written down can't be violated — or verified:

> A `Put` or `Delete` that returns `nil` has been fsynced to the write-ahead log and will
> survive process death.

That holds when the store is opened with `Sync: true`, which is the default. With
`Sync: false` a write becomes durable when the OS decides it is. That mode is ~290x faster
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
anvil> put lang go
ok
anvil> flush
flushed — 1 sstables on disk
anvil> put city gurugram
ok
anvil> stats
live keys    3
memtable     1 keys, 12 bytes
sstables     1 files, 117 bytes
wal          37 bytes unflushed
flushes      1 this session
seq          4
```

Two keys went out to an immutable table on disk; the third is still in the memtable with
its record in the log. A read consults both and neither the reader nor the caller has to
know which is which.

As a library:

```go
db, err := anvil.Open("/tmp/data", anvil.DefaultOptions())
defer db.Close()

db.Put([]byte("key"), []byte("value"))
val, err := db.Get([]byte("key"))
```

## How it works

**Write:** encode the record → append to the write-ahead log → fsync (if `Sync`) → insert
into the sorted in-memory memtable. The write is acknowledged only after the fsync returns.
When the memtable passes its size threshold it is flushed to an SSTable.

**Read:** the memtable first, then each SSTable newest to oldest. The first table that knows
the key wins — *including when what it knows is a tombstone*, which is what stops a deleted
key being resurrected by an older table underneath. Each table has a Bloom filter, so a
table that does not hold the key usually costs no disk read at all.

**Flush:** write the memtable out in key order as an immutable SSTable → fsync it → rename
it into place → fsync the directory → only then truncate the log.

**Recover:** open every `.sst` in the directory newest-first, delete any `.tmp` debris from
an interrupted flush, then replay the log into a fresh memtable. Stop at the first record
that fails its checksum or ends early, truncate the log there, and carry on. A crash
mid-append is a normal recovery path, not an error.

### Ordering is the whole game

A flush must make the SSTable durable **before** the log is truncated. Do it the other way
round and a crash in between loses everything the log was holding.

Doing it in this order can leave the same data in *both* places after a crash, which is
harmless: replay puts it back in the memtable, and the memtable wins. Anvil prefers a
recoverable duplicate to an unrecoverable gap, every time.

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

**SSTable format:**

```
[data block 0]     entries in key order, ~4 KB each, CRC32 per block
[data block 1]
...
[bloom block]      one filter over every key in the file
[index block]      first key of each data block -> offset
[footer]           fixed 40 bytes: block offsets + magic
```

The footer is last and fixed-size, so a reader seeks to `end-40` and finds everything else
from there. Tables are written once and never modified, which is what lets readers work
without locks.

### Three things that are easy to get wrong

- **Directory fsync.** Creating a file and fsyncing *the file* does not make the file's
  existence durable. The **directory** must be fsynced too, or the whole store can vanish.
  Anvil does this on creation ([`anvil.go`](anvil.go), `syncDir`).
- **Torn tails are normal.** A crash can cut the log at any byte offset. Recovery must
  discard exactly the partial record and keep every whole one before it — verified at
  *every* possible offset, see below.
- **A reader must never see a half-written table.** Build it under a `.tmp` name, fsync,
  then `rename()` — atomic on POSIX, so the file either exists complete or not at all.
  Anvil got this wrong first: a kill mid-flush left a partial `.sst` that the store tried
  to open on every subsequent start, and it refused to come up at all. The crash harness
  found it; [`results/crash_kill9.md`](results/crash_kill9.md) has the details.
- **macOS lies about fsync — unless you ask properly.** Plain `fsync()` on macOS returns
  before the data leaves the drive's write cache. Go's `File.Sync` issues `F_FULLFSYNC` on
  darwin, which is why the sync path here costs 2.8ms rather than microseconds.

## Tests

```bash
go test ./...
```

51 tests across five packages. Three of them are the point:

**`TestTruncationAtEveryOffsetIsTorn`** — encodes a record, truncates it at every possible
length, and asserts each one is reported as torn rather than silently decoded as something
shorter.

**`TestTornWALRecovery`** — writes 20 records, then truncates the log at **every byte
offset** and opens the store at each one. At every offset it asserts the surviving keys
form an unbroken prefix, since a gap would mean recovery accepted a record it should have
rejected, and that every surviving value is correct rather than merely present.

**`TestDeletedKeyDoesNotResurrect`** — the bug every LSM implementation hits. Write a key,
flush it into one table, delete it, flush the tombstone into a second table, and check the
original value stays buried — before *and* after a reopen, where table ordering has to be
re-established from filenames alone.

## Results

### Crash survival

40 rounds of `kill -9` at a random point mid-write, verified against an oracle of writes
the store had acknowledged, with a 16 KB memtable so flushes are constantly interrupted.
Full method and provenance: [`results/crash_kill9.md`](results/crash_kill9.md).

| Mode | Acked writes | Lost | Corrupted | SSTables created |
|---|---|---|---|---|
| `Sync: true` | 139 | **0** | **0** | 0 |
| `Sync: false` | 19,462 | **0** | **0** | **536** |

536 SSTables written, published and reopened across 40 hard kills, with the flush path
interrupted at arbitrary points, and not one acknowledged write lost.

**Now read the second row again.** With fsync *entirely disabled*, nineteen thousand
acknowledged writes survived forty hard kills without losing one.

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
| Put (`Sync: true`) | 2,822,981 | ~354 |
| Put (`Sync: false`) | 9,717 | ~103,000 |
| Get, memtable hit | 2,280 | ~438,000 |
| Get, across SSTables | 5,579 | ~179,000 |
| Get, absent key | 3,523 | ~284,000 |

Durability costs **290x** on this hardware. That is the honest price of `F_FULLFSYNC`, and
it's why real databases batch writes and offer group commit — which is Tier 5.

An absent key is *cheaper* than a present one, which is the Bloom filters doing their job:
a table that does not hold the key rejects it without touching the disk. Measured at the
SSTable level, where the memtable does not dilute it, the gap is starker — **110 ns for an
absent key against 2,108 ns for a hit, 19x.**

## Honest limitations

- **Nothing compacts the SSTables.** Overwrite the same key across ten flushes and it
  occupies space in ten tables, and a read may have to consult all of them. This is the
  single biggest limitation at this tier and it is what Tier 2 exists to fix.
- **Reads degrade linearly with table count.** Bloom filters make each miss cheap, not
  free. There are no levels yet, so there is no bound on how many tables a read may touch.
- **`Keys()` and `Count()` scan everything.** They merge the memtable with every table.
  Fine for tests and small stores; Tier 2's iterators make it cheap.
- **Flushes are synchronous.** A write that triggers a flush pays for the whole flush.
- Single node. No replication, no transactions, no secondary indexes.
- **No power-loss testing.** See above — `kill -9` is a process-crash test only.
- Benchmarked at megabytes, not terabytes. Behaviour at scale is untested and unclaimed.
- Not compared against SQLite or Pebble yet. It will lose; that comparison is Tier 3.

## Roadmap

| Tier | What | State |
|---|---|---|
| 0 | Append-only log, in-memory index, crash recovery | **done** |
| 1 | WAL + skip-list memtable + SSTables + bloom filters | **done** |
| 2 | Compaction, MANIFEST, range iterators | next |
| 3 | Leveled vs tiered compaction, benchmarks vs SQLite/Pebble | |
| 4 | Crash harness in CI + power-loss fault injection | |
| 5 | Concurrency, group commit, snapshot reads | |

Built by [Shreyaan Datta](https://github.com/shreyaandatta).
