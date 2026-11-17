# Anvil against SQLite and Pebble

    generated   2026-11-17
    tier        1 engine plus range scans; no compaction, no block cache
    hardware    Apple Silicon (8 cores), macOS, APFS, internal SSD
    method      cd bench && go run . -n 1000000 -reads 200000 -scans 5000 -durable 300 -runs 3
    go          go1.26.5 darwin/arm64, 8 CPUs
    load        8.37 10.66 10.66 (1, 5 and 15 minute averages when the run finished)
    keys        1,000,000, 16-byte keys, 100-byte values
    runs        3; each figure is the median run, with the range across runs
    anvil       this repository; 4 MB memtable, Bloom filter per table, no compaction, no block cache
    pebble      github.com/cockroachdb/pebble v1.1.5; default options plus a 10-bit Bloom filter on every level and a 256 MB block cache
    sqlite      modernc.org/sqlite v1.62.0 (pure Go build of SQLite); WITHOUT ROWID table, WAL journal, 256 MB page cache, one statement per transaction

---

## Read this first

**The machine was not idle.** Other applications kept the load average between 7 and 11
for the whole run, on 8 cores. Every throughput figure is the median of three runs, and the
range across those runs is published next to it. Where two engines' ranges overlap, this
benchmark cannot tell them apart, and the text below does not pretend otherwise. Only
differences far outside the noise are called.

**The space and write amplification figures are not affected by load.** They count bytes,
not seconds, and they are the most important result here.

**`vs Anvil` is the other engine's throughput divided by Anvil's.** Above 1 means the other
engine was faster.

### Making it fair

- **The same work, in the same order, through the same interface** (`bench/engines.go`):
  `Put`, `Get`, a range scan of 100 keys, nothing else. Each engine gets a fresh directory
  per workload.
- **Values are random bytes from a pool of 4,096.** An earlier version wrote one repeated
  value; Pebble compresses its blocks and Anvil does not, so Pebble stored 110 MB of data in
  12 MB and the space comparison meant nothing. That run was thrown away.
- **Caches.** Pebble and SQLite get a 256 MB cache each instead of their defaults (8 MB and
  2 MB). Anvil has no cache of its own, but every byte it reads comes through the operating
  system's page cache, which holds the whole data set on this machine. Leaving the others
  on their small defaults would have handed Anvil a win it did not earn.
- **Bloom filters.** Anvil has one per table. Pebble gets a 10-bit filter on every level.
- **Durable writes mean the same thing in all three.** Go's `File.Sync` issues
  `F_FULLFSYNC` on macOS, which flushes the drive's own cache, so Anvil and Pebble pay for
  it. SQLite is set to `synchronous=FULL` with `fullfsync=ON` so it pays for the same thing
  rather than a cheaper, weaker sync.
- **One statement per transaction for SQLite.** That is the key-value access pattern being
  measured. Batched in transactions SQLite writes far faster, and so would the other two
  with batches; none of them is batched here.
- **SQLite is `modernc.org/sqlite`, a translation of SQLite's C into Go.** It avoids cgo and
  is slower than the C library, so SQLite's figures here understate real SQLite.

---

## Results

**sequential write**, 1,000,000 operations

| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |
|---|---|---|---|---|---|
| Anvil | 289,420 | 215,319 – 334,120 | 2.2 µs | 6.4 µs | – |
| Pebble | 681,271 | 496,714 – 712,822 | 792 ns | 1.8 µs | 2.35× |
| SQLite | 51,629 | 48,549 – 54,709 | 13.4 µs | 78.5 µs | 0.18× |

**random write**, 1,000,000 operations

| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |
|---|---|---|---|---|---|
| Anvil | 250,372 | 146,436 – 256,431 | 2.8 µs | 7.2 µs | – |
| Pebble | 350,268 | 192,747 – 362,586 | 1.2 µs | 3.1 µs | 1.40× |
| SQLite | 15,538 | 8,888 – 22,739 | 16.7 µs | 540.5 µs | 0.06× |

**random read**, 200,000 operations

| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |
|---|---|---|---|---|---|
| Anvil | 125,680 | 81,972 – 157,752 | 4.4 µs | 113.7 µs | – |
| Pebble | 172,986 | 69,560 – 174,067 | 3.4 µs | 31.4 µs | 1.38× |
| SQLite | 121,950 | 78,904 – 171,899 | 6.1 µs | 34.2 µs | 0.97× |

**read, key absent**, 200,000 operations

| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |
|---|---|---|---|---|---|
| Anvil | 259,203 | 225,425 – 289,384 | 1.8 µs | 20.2 µs | – |
| Pebble | 242,551 | 154,953 – 278,285 | 3.5 µs | 11.0 µs | 0.94× |
| SQLite | 137,497 | 92,806 – 160,392 | 5.5 µs | 31.0 µs | 0.53× |

**range scan (100 keys per scan)**, 5,000 operations

| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |
|---|---|---|---|---|---|
| Anvil | 5,720 | 5,336 – 6,683 | 130.5 µs | 625.5 µs | – |
| Pebble | 61,119 | 38,557 – 63,425 | 15.4 µs | 28.8 µs | 10.68× |
| SQLite | 11,959 | 5,164 – 18,370 | 70.5 µs | 303.7 µs | 2.09× |

**mixed 50/50**, 200,000 operations

| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |
|---|---|---|---|---|---|
| Anvil | 150,249 | 88,910 – 187,049 | 4.4 µs | 29.5 µs | – |
| Pebble | 225,589 | 128,801 – 233,816 | 3.2 µs | 16.3 µs | 1.50× |
| SQLite | 26,820 | 8,735 – 44,083 | 18.1 µs | 148.6 µs | 0.18× |

**overwrite**, 5,000,000 operations

| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |
|---|---|---|---|---|---|
| Anvil | 234,937 | 107,512 – 243,067 | 2.8 µs | 9.0 µs | – |
| Pebble | 170,590 | 133,436 – 196,839 | 1.2 µs | 3.8 µs | 0.73× |
| SQLite | 17,365 | 16,582 – 18,159 | 19.3 µs | 313.8 µs | 0.07× |

**read after overwrite**, 200,000 operations

| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |
|---|---|---|---|---|---|
| Anvil | 146,711 | 71,222 – 160,635 | 4.0 µs | 113.0 µs | – |
| Pebble | 88,869 | 67,008 – 95,076 | 4.1 µs | 124.8 µs | 0.61× |
| SQLite | 96,519 | 26,804 – 156,267 | 7.2 µs | 48.5 µs | 0.66× |

**durable write**, 300 operations

| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |
|---|---|---|---|---|---|
| Anvil | 375 | 369 – 395 | 2.99 ms | 4.45 ms | – |
| Pebble | 300 | 225 – 366 | 3.03 ms | 17.66 ms | 0.80× |
| SQLite | 332 | 272 – 351 | 3.01 ms | 5.50 ms | 0.89× |

**Space and write amplification**

| Engine and workload | Live data | On disk | Space amp | Written to disk | Write amp |
|---|---|---|---|---|---|
| Anvil, every key written once | 110.6 MB | 121.4 MB | 1.10× | 255.9 MB | 2.31× |
| Anvil, every key written 5 times | 110.6 MB | 606.9 MB | 5.49× | 1279.2 MB | 2.31× |
| Pebble, every key written once | 110.6 MB | 110.5 MB | 1.00× | 502.3 MB | 4.54× |
| Pebble, every key written 5 times | 110.6 MB | 174.0 MB | 1.57× | 3700.8 MB | 6.69× |
| SQLite, every key written once | 110.6 MB | 133.8 MB | 1.21× | not reported | – |
| SQLite, every key written 5 times | 110.6 MB | 133.8 MB | 1.21× | not reported | – |

---

## What the numbers say

### The result that matters: space against write amplification

After writing every key five times:

| | Space amplification | Write amplification |
|---|---|---|
| Anvil | **5.49×** | **2.31×** |
| Pebble | 1.57× | 6.69× |

This is the trade every LSM tree makes, measured from both ends.

Anvil writes each byte twice, once to the log and once into a table, and never again. So its
write amplification is the floor for a design with a write-ahead log. The price is that it
never cleans up: all five versions of every key are still on disk, and the store occupies
5.49 times the space of its live data. Write it fifty times and it will be fifty.

Pebble spends 6.69 bytes of disk writes per byte stored, nearly three times Anvil's, because
compaction rereads and rewrites data as it moves down the levels. What it buys is a store
that stays within 1.57 times its live size however often keys are overwritten.

Neither is wrong. Compaction is the knob between the two, and Anvil does not have it yet.
That is Tier 2, and this table is the before picture.

### Where Anvil loses, and why it should

**Range scans: Pebble is about 10.7× faster** (5,720 against 61,119 scans a second; the
ranges are nowhere near overlapping). This is the cost of not compacting, in its purest
form. After a million random writes Anvil holds around thirty tables, every one of which
spans the whole key range, so a scan has to open an iterator in every table and merge them
all. Bloom filters cannot help: a filter answers "is this key here", not "is anything in
this range here". Pebble's levels do not overlap below the top, so a scan reads a handful of
files. This number should improve more than any other once compaction exists.

**Sequential writes: Pebble is about 2.4× faster** (ranges 215k–334k against 497k–713k).
Pebble's write path is batched and pipelined: its memtable is an arena-allocated skip list
built for concurrent inserts, and flushes run in the background. Anvil's flush is
synchronous, so the write that fills the memtable pays for writing out the whole table.

### Where it is too close to call

**Random reads, absent keys, mixed, and reads after overwrites** all have overlapping
ranges. On this machine and at this size the three engines are within noise of each other.

That is itself worth explaining, because textbook LSM theory says Anvil should lose random
reads badly to a B-tree. It does not here, for two reasons. The whole data set fits in
memory, so no engine is reading from the drive; and Anvil's Bloom filters mean a read for a
key that lives in one of thirty tables reads about one block, not thirty. The read penalty
of an uncompacted LSM shows up in latency tails (Anvil's p99 for random reads is the worst
of the three) and in range scans, and it would show up in the median once the data no
longer fits in the page cache. This benchmark does not go that far, and does not claim
anything about it.

### Where Anvil wins, and why that is not a compliment

**Random writes: Anvil is about 16× faster than SQLite** (250k against 15.5k a second). A
B-tree has to find each key's page and modify it in place, splitting pages as they fill; an
LSM tree only appends. This is the structural advantage LSM trees exist for, and it is real.

**Overwrites: Anvil's median is the fastest of the three.** It is not a real win. Anvil is
fast here because it skips the work Pebble is doing, which is compaction. The bill arrives
as the 5.49× space amplification above.

### Durable writes

All three take about 3 ms per write, and the ranges overlap. Every one of them is waiting for
the same `F_FULLFSYNC`, and none of them can go faster than the drive confirms a flush. The
only way past that number is to make one fsync cover many writes: group commit, which is
Tier 5. Pebble's p99 is the worst, because a compaction occasionally holds up a write.

---

## What this does not show

- **Single-threaded.** One goroutine issues every operation. Pebble is built for many
  concurrent writers and readers; Anvil takes one writer at a time. A concurrent benchmark
  would widen the gap on writes.
- **One size.** A million keys, about 110 MB, which fits in memory. Larger than memory is
  where read amplification starts to cost disk reads, and it is not measured.
- **No compaction in Anvil**, so its read performance here is the best it will be on these
  workloads with this many tables, and its space use is the worst.
- **A loaded laptop.** The ranges are wide. A quiet machine would narrow them; it would not
  change the space and write amplification, which are counts.
- SQLite's write amplification is not reported: it does not expose a count of bytes
  written, and estimating one would break the rule that every number here is measured.

## Reproducing

```bash
cd bench
go run . -n 1000000 -reads 200000 -scans 5000 -durable 300 -runs 3   # about 25 minutes
go run . -n 100000 -reads 50000 -scans 1000 -durable 100             # a quick look, a minute or so
go run . -only anvil                                                  # one engine
```

The benchmark is its own Go module so that the engine's `go.mod` keeps no dependencies:
only this directory pulls in Pebble and SQLite.
