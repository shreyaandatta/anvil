# Anvil — an LSM storage engine you can watch

Design, scope and honest limitations. Written 13 Aug 2026.

*Placeholder name, but it fits: an anvil is the thing you hammer ten thousand times and it
doesn't break. That's the whole pitch.*

---

## 1. What it is

An embedded key-value store written from scratch — write-ahead log, skip-list memtable,
SSTables on disk, bloom filters, compaction, crash recovery — with two things bolted on
that the hundred other student KV stores don't have:

1. **A crash-test harness** that `SIGKILL`s the database mid-write ten thousand times in
   CI and asserts that every acknowledged write survived.
2. **A live visualizer** that renders the tree working — the memtable filling, flushes
   crystallising into SSTables, compaction merging levels, tombstones vanishing, bloom
   filters rejecting reads before they touch disk.

The engine is the credential. The harness is the differentiator. The visualizer is what
makes any of it visible to anyone who isn't already a storage engineer.

---

## 2. The honest reality (read before scoping)

**"Build your own KV store" is a crowded genre.** CMU 15-445, Build-Your-Own-X, and a
hundred bitcask clones on GitHub. A working LSM tree is not, by itself, differentiating —
plenty of people have one.

What is rare: rigour. Nobody publishes the crash matrix. Nobody benchmarks honestly
against SQLite and reports the losses. Almost nobody understands that `kill -9` doesn't
test what they think it tests (§6.3). **Build the engine to earn the right to build the
harness — the harness is the project.**

**The other reality:** this is the one project in your portfolio where not understanding
your own code is fatal. A storage engine *invites* an interviewer three levels deep in a
way a React app doesn't — they will ask what happens if you crash between the SSTable
write and the manifest update, and there is no bluffing that. Write the skip list, the
compaction logic and the recovery path **by hand**. Use assistance for the harness, the
visualizer, the benchmarks and the plumbing. That split is the whole value proposition.

---

## 3. Stack

| Layer | Choice | Why |
|---|---|---|
| Engine | **Go** | Ships. Excellent file I/O, easy concurrency, real backend keyword. |
| Visualizer | React + TypeScript + Canvas | Closes the TS gap; Canvas over WebGL — this is 2D and doesn't need a 3D pipeline. |
| Transport | Newline-delimited JSON over a Unix socket | Trivially debuggable with `nc`. |
| Benchmarks | Go test harness vs SQLite + Pebble | See §8. |
| CI | GitHub Actions; crash matrix nightly | The crash suite is slow. Don't block PRs on it. |

**Not C:** memory bugs will eat weeks in a data-structure-heavy codebase and teach you
nothing about storage. **Not Rust:** correct language for this domain, wrong first Rust
project — the borrow checker and a from-scratch LSM tree at the same time is two hard
problems multiplied rather than added. Take Rust only if difficulty is the point.

---

## 4. Architecture

**Write path:** append to WAL → insert into skip-list memtable → when the memtable passes
its threshold, freeze it and start a new one → flush the frozen one to an L0 SSTable in
the background → truncate the WAL once the flush is durable.

**Read path:** active memtable → frozen memtables → L0 (newest first; L0 files overlap) →
L1..Ln (non-overlapping, binary search for the one candidate file). Bloom filter per
SSTable so a miss costs no disk read. First hit wins; sequence numbers guarantee it's the
newest.

**Record format:** `[crc32][len][seq][op][keylen][key][vallen][val]`. The CRC is not
decoration — it's how recovery detects a torn tail (§6.2).

**SSTable format:** data blocks (sorted) · index block (first key of each block → offset) ·
bloom filter block · footer (offsets + magic number).

**Sequence numbers:** a monotonic counter per write. Needed to order writes during
compaction and to make snapshot reads possible later.

---

## 5. Scope tiers — ship in this order

**Tier 0 — a working durable store, in a weekend. Done.** Bitcask model: append-only log plus an
in-memory hash index, recovery by replaying the log at startup. Get, Put, Delete. No
compaction, unbounded disk growth, entire keyspace must fit in RAM. *All true, all stated,
and it is a real durable database.* Ship this before touching anything else.

**Tier 1 — the LSM shape.** WAL + skip-list memtable + SSTable flush + bloom filters +
recovery. **Done** — see `results/crash_kill9.md`. Start emitting visualizer events here
even though nothing consumes them yet.

**Tier 2 — compaction.** Size-tiered first (simpler). Tombstones. MANIFEST/CURRENT for
atomic metadata updates. Range iterators via a merging iterator across levels. **Build the
visualizer here** — compaction is where bugs stop being reproducible in a debugger, and
watching it is how you'll find them. *In progress: the visualizer (`cmd/anvil-viz`), range
scans and the compaction contract tests are done. Compaction and the MANIFEST are next, by
hand.*

**Tier 3 — the interesting comparison.** Implement leveled compaction alongside tiered and
measure write amplification on both. Reporting your own two strategies against each other
is a stronger result than implementing one and citing a paper about the other. *The
benchmark against SQLite and Pebble is done (`bench/`, `results/bench.md`); the
leveled-versus-tiered comparison waits on compaction.*

**Tier 4 — the harness.** §6. This is the tier that makes the project. **Done** — both
suites: `cmd/crashtest` (SIGKILL) and `powerloss_test.go` (simulated power loss), nightly
in CI. See `results/crash_kill9.md` and `results/power_loss.md`.

**Tier 5 — concurrency.** Reader/writer separation, group commit, batched writes.
Snapshot reads via sequence numbers.

---

## 6. Crash safety — the actual project

### 6.1 State the durability contract, then test exactly it

Write it down in the README before you write the test: *a `Put` that returns nil has been
fsynced to the WAL and will survive process death.* Everything else is negotiable, and a
contract you haven't stated can't be violated or verified.

### 6.2 The four places it actually breaks

- **Torn tail.** A record half-written when the process died. Recovery scans the WAL,
  stops at the first bad CRC, truncates there. Everything before is valid.
- **Directory fsync.** Creating a file and fsyncing *the file* does not make its existence
  durable. You must fsync the **directory**. This is the single most commonly missed thing
  in hobby storage engines, and it's a good README paragraph.
- **Atomic manifest updates.** Write a new MANIFEST, fsync it, then `rename()` CURRENT.
  `rename` is atomic on POSIX; that atomicity is what makes the whole metadata layer safe.
- **Partially visible SSTables.** Write to a temp name, fsync, rename into place. A reader
  must never see a half-written SSTable.

### 6.3 `kill -9` does not test power loss

This is the point that separates people who understand durability from people who've read
a blog post about it, and it belongs in the README in bold.

`SIGKILL` kills the *process*. The OS page cache survives, so every write the process made
— fsynced or not — is still on its way to disk and will land. A store with **fsync
disabled entirely** passes a `kill -9` suite with a perfect score.

Testing real power loss means dropping un-fsynced writes: a FUSE layer or `dm-flakey` that
discards anything not explicitly synced at the moment of the fault.

*As built:* neither FUSE nor `dm-flakey`, because both are Linux-only and need root, which
rules out a laptop and makes CI awkward. The engine does its file I/O through a small
interface (`internal/vfs`), and the power-loss suite swaps in an in-memory filesystem that
tracks what was fsynced, for file contents and for directory entries separately. Same
fault model, runs anywhere in under a second, and it can cut the power before every single
filesystem operation in turn, which a FUSE layer driven by wall-clock time cannot.

So build **two** suites and label them honestly:

| Suite | Fault | What it proves |
|---|---|---|
| Process crash | `SIGKILL` at a random offset | Recovery logic is correct; no torn records survive |
| Power loss | Drop un-fsynced writes at fault point | The fsync discipline is actually correct |

Most projects ship the first and imply the second. Shipping both, and explaining the
difference, is the most credible thing in this repo.

### 6.4 Harness design

A supervisor spawns the DB under a deterministic workload. The child reports each write to
the supervisor over a pipe **before** acking it, giving the supervisor an oracle of
"writes that were promised." The supervisor kills at a random point, restarts, and asserts:

- every acked write is present with the correct value
- no key exists that was never written (no phantom writes)
- no record fails its checksum
- the manifest and the SSTables on disk agree

Ten thousand iterations, nightly in CI, with the seed printed on failure so any crash is
replayable. **"I killed it ten thousand times and never lost an acknowledged write"** is a
claim with a number behind it — which is the same instinct as the rest of your work.

---

## 7. The visualizer

The engine emits newline-delimited JSON events: `wal_append`, `memtable_write`,
`memtable_flush`, `sstable_created`, `compaction_start`, `compaction_end`, `bloom_reject`,
`wal_replay`. A React + Canvas UI consumes the stream.

**Rendering:** levels as horizontal bands, SSTables as blocks sized by byte count, key
ranges coloured by hash so you can *see* which files overlap. The memtable is a filling
bar. Compaction animates blocks merging and settling into the level below. A read animates
as a probe descending, with bloom rejections flashing and stopping it early.

**One hard rule: the visualizer must never be in the hot path.** Events go to a bounded
channel and are **dropped when it's full**. If instrumentation can block the write path
you are no longer benchmarking a database. Say this in the README — observability that
perturbs the system it observes is a real and commonly-made mistake.

Bonus surface: live write/read/space amplification charts. Compaction strategy differences
become visible rather than tabular.

---

## 8. Benchmarks

Against **SQLite** (B-tree) and **Pebble** (production Go LSM). Workloads: sequential
write, random write, random read, range scan, and a mixed read/write.

Report throughput, p50 and p99 latency, write amplification, space amplification.

**You will lose to Pebble. Publish that.** Then explain where you lose to SQLite on random
reads and why that's *structurally correct* rather than a bug — an LSM trades read
amplification for write throughput, and demonstrating you understand the tradeoff by
showing your own engine on the wrong side of it is worth far more than a chart where you
win.

---

## 9. Honest limitations (README section)

- Single node. No replication, no consensus, no distribution of any kind.
- No SQL, no secondary indexes, no joins. It's a key-value store.
- Atomic batches only; no interactive transactions, no MVCC beyond snapshot reads.
- Benchmarked to a few GB, not TB. Behaviour beyond that is untested and unclaimed.
- Slower than Pebble and RocksDB. By this much: *[fill in]*.
- The power-loss suite uses fault injection at the filesystem layer, not real hardware
  power cuts. Closer than `kill -9`, still a simulation.

---

## 10. Landing page

Reuse the `webglHero` engine from Mirage — **change the formation and palette.** Scattered
points settling into sorted, layered bands: an LSM tree assembling itself out of chaos.
Third time running that the hero formation turns out to be the product itself, which is
how you know the metaphor is load-bearing rather than decorative.

---

## 11. What this is worth on LinkedIn

The strongest content set of any project you've considered, because every post has a
number or a visible before/after.

1. **"I deleted a key and it came back."** The tombstone resurrection bug — delete a key,
   compact only the upper levels, and the old value in a lower level reappears. Every LSM
   implementer hits this. Visualizer clip shows it happening.
2. **"`kill -9` doesn't test what you think it tests."** §6.3. The best post in your entire
   plan. Genuinely surprising, genuinely correct, and most engineers with jobs don't know it.
3. **The compaction clip.** Pure eye candy, zero explanation needed, 15 seconds.
4. **"10,000 crashes, zero lost writes."** The harness, the matrix, the seed-replay design.
5. **"My database is 4x slower than SQLite on reads, and that's correct."** The honest
   benchmark. Same shape as Post 14 in the LinkedIn plan — a loss, explained, which is the
   format that works best for you.

---

## 12. Sequencing

Tier 0 is a weekend. Tier 1 is two weekends. Tier 2 is where it gets real and where the
visualizer starts paying for itself as a debugging tool. Tier 4 is the one to take slowly.

**Do not skip Tier 0.** A working durable store you can demo in week one protects the whole
project — if the term gets busy at Tier 2, you still have something shipped and honest
rather than a half-built tree and nothing to show.
