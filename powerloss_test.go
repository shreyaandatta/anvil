package anvil

// The power-loss suite.
//
// cmd/crashtest kills the process with SIGKILL. That proves recovery is
// correct, and nothing about durability: the page cache survives a killed
// process, so a store that never calls fsync passes it with a perfect score.
//
// These tests run the store on a filesystem that keeps only what was fsynced
// (internal/vfs.Fault) and cut the power at chosen points. Every write the
// store acknowledged before the cut must be there afterwards. That is the
// durability contract, tested as stated.
//
// It is a simulation at the filesystem layer, not a real power cut. See
// results/power_loss.md for what it does and does not show.

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	"github.com/shreyaandatta/anvil/internal/vfs"
)

const plDir = "/store"

type plConfig struct {
	seed   uint64
	ops    int // operations attempted per round
	rounds int // open, work, lose power: this many times on one disk
	// failAt picks, for each round, how many filesystem operations happen
	// before the power fails. Zero lets the round finish and cuts power then.
	failAt func(round int, rng *rand.Rand) int
	mode   vfs.CrashMode
	sync   bool

	dropFileSync bool // the disk ignores fsync on files
	dropDirSync  bool // the disk ignores fsync on directories
}

type plResult struct {
	violations []string
	acked      int // writes acknowledged across all rounds
	crashes    int
	fsOps      int // filesystem operations in the last round, for sizing an exhaustive run
}

type plPending struct {
	key string
	val string
	del bool
}

func plKey(i int) string { return fmt.Sprintf("key%02d", i) }

const plKeys = 48

// powerLossRun drives a store through cfg.rounds of work and power loss and
// returns every way the store broke its contract. It takes no *testing.T so
// that tests can also assert that a broken configuration IS caught.
func powerLossRun(cfg plConfig) plResult {
	var res plResult
	rng := rand.New(rand.NewPCG(cfg.seed, 0xC0FFEE))
	fs := vfs.NewFault(cfg.seed)
	fs.DropFileSync = cfg.dropFileSync
	fs.DropDirSync = cfg.dropDirSync
	opts := Options{Sync: cfg.sync, MemtableSize: 384, FS: fs}

	// model is what the store has promised: the state after every write that
	// returned nil.
	model := map[string]string{}
	fail := func(round int, format string, args ...any) {
		res.violations = append(res.violations, fmt.Sprintf("seed %d round %d: %s", cfg.seed, round, fmt.Sprintf(format, args...)))
	}

	for round := 0; round < cfg.rounds; round++ {
		before := fs.Ops()
		if n := cfg.failAt(round, rng); n > 0 {
			fs.FailAt(n)
		}

		var pending *plPending
		s, err := Open(plDir, opts)
		switch {
		case err == nil:
			for i := 0; i < cfg.ops && !fs.Dead(); i++ {
				k := plKey(rng.IntN(plKeys))
				var p *plPending
				switch r := rng.IntN(100); {
				case r < 68:
					v := fmt.Sprintf("s%d-r%d-i%d-%s", cfg.seed, round, i, "padpadpadpadpad"[:rng.IntN(15)])
					p = &plPending{key: k, val: v}
					err = s.Put([]byte(k), []byte(v))
				case r < 90:
					p = &plPending{key: k, del: true}
					err = s.Delete([]byte(k))
				case r < 96:
					err = s.Flush()
				default:
					// Compaction joins the suite the moment it exists.
					if err = s.Compact(); errors.Is(err, ErrNotImplemented) {
						err = nil
					}
				}
				if err == nil {
					if p != nil {
						res.acked++
						if p.del {
							delete(model, p.key)
						} else {
							model[p.key] = p.val
						}
					}
					continue
				}
				if !errors.Is(err, vfs.ErrPowerLoss) {
					fail(round, "operation %d failed with something other than power loss: %v", i, err)
				}
				// The write that was in flight when the power went. It was
				// never acknowledged, so the store may keep it or lose it.
				pending = p
				break
			}
		case !errors.Is(err, vfs.ErrPowerLoss):
			fail(round, "Open failed: %v", err)
			return res
		}
		res.fsOps = fs.Ops() - before
		// The store is abandoned, not closed: nothing gets to run at power loss.

		fs.Crash(cfg.mode)
		res.crashes++

		// Recovery, with the power on.
		s, err = Open(plDir, opts)
		if err != nil {
			fail(round, "CORRUPT: the store would not open after power loss: %v", err)
			return res
		}
		for i := 0; i < plKeys; i++ {
			k := plKey(i)
			want, live := model[k]
			got, gerr := s.Get([]byte(k))
			has := gerr == nil
			if gerr != nil && !errors.Is(gerr, ErrNotFound) {
				fail(round, "CORRUPT: Get(%s): %v", k, gerr)
				continue
			}
			if has == live && (!live || string(got) == want) {
				continue
			}
			if pending != nil && pending.key == k {
				// It matches neither side of an acked write, but it may be
				// the in-flight one landing. If so, that is now the truth.
				if pending.del && !has {
					delete(model, k)
					continue
				}
				if !pending.del && has && string(got) == pending.val {
					model[k] = pending.val
					continue
				}
			}
			switch {
			case live && !has:
				fail(round, "LOST: %s was acknowledged as %q and is gone", k, want)
			case live && has:
				fail(round, "STALE: %s was acknowledged as %q, the store has %q", k, want, got)
			default:
				fail(round, "RESURRECTED: %s was deleted or never written, the store has %q", k, got)
			}
		}
		// A range read must tell the same story as point reads.
		seen := map[string]string{}
		if err := s.Scan(nil, nil, func(k, v []byte) bool {
			seen[string(k)] = string(v)
			return true
		}); err != nil {
			fail(round, "CORRUPT: Scan: %v", err)
		}
		if len(seen) != len(model) {
			fail(round, "SCAN: a full scan returned %d keys, point reads say %d", len(seen), len(model))
		}
		if err := s.Close(); err != nil {
			fail(round, "Close after recovery: %v", err)
		}
		if len(res.violations) > 0 {
			return res
		}
	}
	return res
}

func never(int, *rand.Rand) int { return 0 }

func plSeeds(t *testing.T, def int) int {
	t.Helper()
	if v := os.Getenv("ANVIL_POWERLOSS_SEEDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			t.Fatalf("ANVIL_POWERLOSS_SEEDS=%q is not a positive number", v)
		}
		return n
	}
	if testing.Short() {
		return def / 10
	}
	return def
}

func report(t *testing.T, res plResult) {
	t.Helper()
	for i, v := range res.violations {
		if i == 5 {
			t.Errorf("... and %d more", len(res.violations)-5)
			break
		}
		t.Error(v)
	}
}

// The systematic one. Take a fixed workload, count the filesystem operations
// it performs, and lose power before every single one of them in turn. There
// is no crash point in this workload that is not tried.
func TestPowerLossAtEveryCrashPoint(t *testing.T) {
	for _, mode := range []struct {
		name string
		mode vfs.CrashMode
	}{{"lose-all", vfs.LoseAll}, {"torn", vfs.Torn}} {
		t.Run(mode.name, func(t *testing.T) {
			base := plConfig{seed: 42, ops: 160, rounds: 1, failAt: never, mode: mode.mode, sync: true}
			clean := powerLossRun(base)
			report(t, clean)
			total := clean.fsOps
			if total < 300 {
				t.Fatalf("the workload only performs %d filesystem operations; it is not exercising flushes", total)
			}

			acked, crashes := 0, 0
			for k := 1; k <= total; k++ {
				cfg := base
				cfg.failAt = func(int, *rand.Rand) int { return k }
				res := powerLossRun(cfg)
				acked += res.acked
				crashes += res.crashes
				if len(res.violations) > 0 {
					t.Errorf("power lost before filesystem operation %d of %d:", k, total)
					report(t, res)
					return
				}
			}
			t.Logf("%d crash points, %d power losses, %d acknowledged writes checked, 0 lost", total, crashes, acked)
		})
	}
}

// The random one: many seeds, several power losses per disk, cut at random
// points including during recovery from the previous cut.
func TestPowerLossRandom(t *testing.T) {
	seeds := plSeeds(t, 400)
	acked, crashes := 0, 0
	for seed := uint64(1); seed <= uint64(seeds); seed++ {
		res := powerLossRun(plConfig{
			seed:   seed,
			ops:    300,
			rounds: 4,
			sync:   true,
			mode:   vfs.CrashMode(seed % 2),
			failAt: func(round int, rng *rand.Rand) int {
				switch rng.IntN(10) {
				case 0:
					return 0 // work to the end, then lose power while idle
				case 1, 2:
					return 1 + rng.IntN(12) // during open and recovery
				default:
					return 1 + rng.IntN(900)
				}
			},
		})
		acked += res.acked
		crashes += res.crashes
		if len(res.violations) > 0 {
			report(t, res)
			return
		}
	}
	t.Logf("%d seeds, %d power losses, %d acknowledged writes checked, 0 lost", seeds, crashes, acked)
}

// The suite has to be able to fail. Each case below breaks durability in a way
// SIGKILL cannot see, and the suite must report lost writes for it.
func TestPowerLossSuiteCatchesBrokenDurability(t *testing.T) {
	cases := []struct {
		name string
		edit func(*plConfig)
		why  string
	}{
		{
			name: "store opened with Sync off",
			edit: func(c *plConfig) { c.sync = false },
			why:  "writes are acknowledged from the page cache, which power loss empties",
		},
		{
			name: "disk ignores fsync on files",
			edit: func(c *plConfig) { c.dropFileSync = true },
			why:  "the same as an engine that never calls fsync on the log or a table",
		},
		{
			name: "disk ignores fsync on the directory",
			edit: func(c *plConfig) { c.dropDirSync = true },
			why:  "the same as an engine that forgets the directory fsync: new files and renames are not durable",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			caught, runs := 0, 40
			var example string
			for seed := uint64(1); seed <= uint64(runs); seed++ {
				cfg := plConfig{seed: seed, ops: 200, rounds: 2, sync: true, mode: vfs.LoseAll,
					failAt: func(_ int, rng *rand.Rand) int { return 40 + rng.IntN(600) }}
				c.edit(&cfg)
				if res := powerLossRun(cfg); len(res.violations) > 0 {
					caught++
					example = res.violations[0]
				}
			}
			if caught == 0 {
				t.Fatalf("not caught in %d runs. Expected losses because %s.", runs, c.why)
			}
			t.Logf("caught in %d of %d runs, e.g. %s", caught, runs, example)
		})
	}
}

// The comparison that is the point of the whole file: the configuration that
// passes a SIGKILL suite perfectly loses data here.
func TestSyncOffSurvivesProcessDeathButNotPowerLoss(t *testing.T) {
	fs := vfs.NewFault(7)
	opts := Options{Sync: false, MemtableSize: 4 << 20, FS: fs}
	s, err := Open(plDir, opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if err := s.Put([]byte(plKey(i)), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}

	// Process death: the process is gone, the page cache is not. Reopening
	// without a crash is exactly what the next process would see.
	s2, err := Open(plDir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if n := s2.Count(); n != 100 {
		t.Fatalf("after process death %d of 100 keys remain; a kill should lose nothing", n)
	}
	// s2 is abandoned too, not closed. Close syncs the log, and a clean
	// shutdown is exactly what a power cut does not give you.

	// Power loss: the page cache goes too.
	fs.Crash(vfs.LoseAll)
	s3, err := Open(plDir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if n := s3.Count(); n != 0 {
		t.Fatalf("after power loss %d keys remain, though nothing was ever fsynced", n)
	}
}
