# kill -9 survival, and what it doesn't prove

    generated   2026-08-13
    tier        0 (append-only log + in-memory index)
    hardware    Apple Silicon, macOS (APFS)
    method      scratch harness, 30 rounds per arm

---

## Method

A writer process opens the store and writes `key000000`, `key000001`, … in a loop. After
each `Put` returns `nil` — and only after — it writes the key to stdout, which is
unbuffered in Go and therefore one `write` syscall per acknowledged key. Stdout is
redirected to a file, so that file becomes an **oracle of writes the store promised were
durable**.

A supervisor kills the writer with `SIGKILL` after a random 50–250ms, then restarts it
against the same directory. Thirty rounds. Afterwards a verifier opens the store once more
and checks every key in the oracle.

Two arms, differing only in `Options.Sync`.

**The asymmetry is deliberate.** The verifier checks that every *acknowledged* write is
present and correct. It does not check that unacknowledged writes are absent — a write that
reached disk just before the kill, before its acknowledgement could be printed, is
permitted. Acked-and-missing is a bug; unacked-and-present is not.

## Results

| Arm | Acked writes | Lost | Corrupted | Keys in store | Log size |
|---|---|---|---|---|---|
| `Sync: true` | 106 | 0 | 0 | 107 | 65 KB |
| `Sync: false` | 61,052 | 0 | 0 | 61,052 | 33 MB |

Both arms pass. The store never lost or corrupted an acknowledged write.

## What this proves

The recovery path is correct. Across sixty hard kills at arbitrary points mid-append, every
torn tail was detected by its checksum and truncated, every whole record before it was
replayed, and the store was writable again afterwards. That is a real result and it is what
the suite was built to check.

## What this does not prove

**It does not prove anything about durability.**

The `Sync: false` arm has no fsync discipline at all. It passed with 61,052 acknowledged
writes intact — 576x more than the durable arm, and just as lossless.

The reason is that `SIGKILL` kills the *process*, not the machine. The OS page cache is
untouched, so every buffered write the dead process made is still queued and still lands on
disk. From the page cache's point of view nothing happened.

So a `kill -9` suite cannot distinguish a correctly-fsynced store from one that never calls
fsync at all. Any project claiming durability on the strength of `kill -9` has measured its
recovery logic and called it something else.

Testing actual power loss means discarding un-fsynced writes at the moment of the fault —
a FUSE layer or `dm-flakey` that drops anything not explicitly synced. **Not done. No
power-loss claim is made.** That is Tier 4.

## Cost of the contract

From `go test -bench=. -benchtime=2000x`:

| Operation | ns/op | ops/sec |
|---|---|---|
| Put, `Sync: true` | 2,824,940 | ~354 |
| Put, `Sync: false` | 6,512 | ~153,000 |

**434x.** On macOS, Go's `File.Sync` issues `F_FULLFSYNC`, which flushes the drive's own
write cache rather than merely handing data to the OS. Plain `fsync()` on darwin returns
earlier and does not guarantee the data survives power loss — which is exactly the
distinction this document is about, appearing a second time one layer down.

The crash-test throughput ratio (576x) is higher than the benchmark ratio (434x) because the
crash writer also pays for a `write` syscall per acknowledgement.

## Reproducing

The harness lives outside the repo for now; it becomes a committed, seeded, CI-run suite at
Tier 4, at which point this document gets rerun and replaced with numbers from a matrix
rather than a single configuration.
