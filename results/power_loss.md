# Power loss, simulated: what `kill -9` could not show

    generated   2026-11-17
    tier        1 engine (WAL + skip-list memtable + SSTables + bloom filters), no compaction yet
    hardware    Apple Silicon, macOS. The filesystem under test is in memory, so the
                hardware does not affect the result.
    method      go test -run 'PowerLoss|SyncOff' .   (powerloss_test.go, internal/vfs)

---

## Why this exists

[`crash_kill9.md`](crash_kill9.md) ends on an uncomfortable result: with fsync switched off
entirely, the store survives every `kill -9` without losing a write. `SIGKILL` kills the
process and leaves the page cache alone, so every buffered write still reaches the disk. A
`kill -9` suite proves recovery is correct. It proves nothing about durability.

Testing durability means dropping the writes that were never fsynced. This suite does that.

## Method

The engine does all its file I/O through one small interface (`internal/vfs`). In normal
use that is the operating system. Here it is `vfs.Fault`, an in-memory filesystem that keeps
two pictures of everything:

| | What a running process sees | What is actually durable |
|---|---|---|
| File contents | every write | only what was there at the last `fsync` of that file |
| Directory | every create, rename and remove | only what was there at the last `fsync` of the directory |

Cutting the power throws the first column away and keeps the second. Three details matter:

- **A file fsync does not make the file's name durable.** A new table that was fsynced but
  whose directory was not can vanish whole. So can a rename.
- **The cut can land inside a write.** The write that was in progress delivers a random
  prefix of its bytes, which is how half-written records are made.
- **Two crash modes.** `lose-all` keeps exactly what was fsynced, the harshest legal
  outcome. `torn` also keeps a random leading part of what was not: a prefix of the unsynced
  directory changes and a prefix of each file's unsynced appended bytes. Real disks do both.

The oracle is the same as the SIGKILL harness: a map of every write that returned `nil`.
After each power loss the store is reopened and every key is checked against it, by point
read and by a full range scan. The one write that was in flight when the power went was
never acknowledged, so it may have landed or not; every other difference is a failure,
reported as `LOST`, `STALE`, `RESURRECTED` or `CORRUPT`.

The workload is puts, overwrites, deletes, explicit flushes and `Compact()` calls over 48
keys with a 384-byte memtable, so a flush happens every few writes and nearly every power
loss lands near one.

## Results

### Every crash point of one workload

Take a fixed workload of 160 operations. It performs 412 filesystem operations (writes,
fsyncs, creates, renames, truncates). Cut the power before each one in turn, in both modes.

| Mode | Crash points | Power losses | Acknowledged writes lost | Stores that failed to open |
|---|---|---|---|---|
| `lose-all` | 412 of 412 | 412 | **0** | **0** |
| `torn` | 412 of 412 | 412 | **0** | **0** |

There is no point in that workload at which losing power loses an acknowledged write.

### Random

Many disks, four power losses each, cut at random points. One cut in five is aimed at the
first dozen operations after a restart, so it lands during recovery from the previous cut.

| Seeds | Power losses | Writes acknowledged along the way | Lost | Failed to open |
|---|---|---|---|---|
| 25,000 | 100,000 | 13,677,122 | **0** | **0** |

The default `go test` run uses 400 seeds (1,600 power losses) and takes under a second. CI
runs 25,000 nightly.

### The suite can fail

A suite that cannot fail proves nothing, so the same harness is pointed at three broken
setups. Each must be reported as losing data, and each is, in every run:

| Setup | What it stands for | Caught |
|---|---|---|
| Store opened with `Sync: false` | acknowledging writes from the page cache | 40 of 40 runs |
| Disk ignores `fsync` on files | an engine that never fsyncs the log or a table | 40 of 40 runs |
| Disk ignores `fsync` on the directory | an engine that forgets the directory fsync | 40 of 40 runs |

The first row is the point of the whole exercise. `Sync: false` is the configuration that
passed 40 hard kills with 19,462 acknowledged writes and none lost. Here it loses data on
the first power cut. `TestSyncOffSurvivesProcessDeathButNotPowerLoss` shows both halves in
one test: 100 writes, all 100 present after the process dies, none present after the power
does.

### Bugs planted in the engine

The table above breaks the disk. These break the engine itself: one fsync deleted at a
time, then the suite run, then the change reverted.

| Change to the engine | Verdict |
|---|---|
| No directory fsync after a flush publishes its table | `LOST` |
| No fsync of the log before a write returns | `STALE`, `RESURRECTED` |
| No directory fsync when the log file is first created | `LOST`, at crash point 4 of 411 |
| Table not fsynced before it is renamed into place | `CORRUPT`: store will not open |
| No fsync after cutting a torn tail off the log | passes, correctly |

The last row is not a miss. If that truncation is lost, the torn tail comes back and the
next recovery cuts it off again; nothing acknowledged depends on it. The suite agreeing
that an fsync is unnecessary is as useful as it catching one that is missing.

## What this does not show

- **It is a simulation.** `vfs.Fault` models the rules a POSIX filesystem promises. It is
  not a real disk, a real filesystem or a real power cut. A drive that lies about fsync, or
  a filesystem bug, is outside it.
- **It tests the store's fsync discipline, not the operating system's.** It shows the
  engine asks for durability at every point it needs to. It takes the OS at its word that
  an fsync that returned is durable.
- **Overwrites in place are not modelled in detail.** The engine only appends and
  truncates, so `torn` mode models torn appends. A workload that overwrote in place would
  need a finer model.
- **One thread.** The engine takes one writer at a time, so the suite does too.
- **No compaction yet.** `Compact()` is called by the workload and returns "not
  implemented". The moment it exists, power is cut in the middle of it too.

## Reproducing

```bash
go test -run 'PowerLoss|SyncOff' -v .                              # default: under a second
ANVIL_POWERLOSS_SEEDS=25000 go test -run TestPowerLossRandom -v .  # the nightly size
go test ./internal/vfs                                             # the fault filesystem's own tests
```
