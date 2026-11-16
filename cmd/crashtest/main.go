// Command crashtest kills Anvil mid-write, over and over, and checks that every
// acknowledged write survived.
//
//	go run ./cmd/crashtest -rounds 200
//	go run ./cmd/crashtest -rounds 200 -sync=false -memtable 16384
//
// # How it works
//
// The supervisor re-executes this binary as a child, which opens the store and
// runs a seeded workload: puts and deletes over a small keyspace, so keys are
// overwritten and deleted again and again across flushes. After each write
// returns nil, and only then, the child writes the op's index to a pipe. That
// pipe is the oracle: the set of writes the store promised were durable.
//
// The supervisor SIGKILLs the child after a seeded random delay, reads whatever
// acks made it into the pipe, then opens the store itself and checks every key
// in the keyspace against its model.
//
// # The one allowed discrepancy
//
// The child is sequential, so at most one write is in flight when it dies: the
// one after the last ack. That write may have reached the log before the kill
// even though its ack never did. Seeing its effect is permitted (unacked and
// present is fine); the model adopts it from then on. Anything else is a bug:
//
//	lost         an acked value is missing
//	stale        an older acked value came back instead of the newest one
//	resurrected  an acked delete was undone
//	phantom      a key that was never written exists
//	corrupt      a value that was never written by anyone
//
// # What this does not test
//
// SIGKILL kills the process, not the machine. The page cache survives and every
// buffered write still lands, so this cannot tell a store that fsyncs correctly
// from one that never fsyncs at all. It tests recovery, not durability. See
// results/crash_kill9.md.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shreyaandatta/anvil"
)

type config struct {
	rounds   int
	seed     uint64
	dir      string
	keep     bool
	sync     bool
	memtable int64
	keys     int
	valSize  int
	minKill  time.Duration
	maxKill  time.Duration
	verbose  bool
	compact  int

	child bool
	round int
}

func main() {
	var c config
	flag.IntVar(&c.rounds, "rounds", 100, "kill/recover cycles")
	flag.Uint64Var(&c.seed, "seed", 0, "workload and kill-timing seed (0 = pick one and print it)")
	flag.StringVar(&c.dir, "dir", "", "store directory (default: a fresh temp dir, removed on success)")
	flag.BoolVar(&c.keep, "keep", false, "keep the store directory even on success")
	flag.BoolVar(&c.sync, "sync", true, "open the store with Sync (the durability contract)")
	flag.Int64Var(&c.memtable, "memtable", 16<<10, "memtable size in bytes; small so flushes get interrupted")
	flag.IntVar(&c.keys, "keys", 512, "keyspace size; small so keys are overwritten and deleted repeatedly")
	flag.IntVar(&c.valSize, "value", 64, "value size in bytes")
	flag.DurationVar(&c.minKill, "min", 20*time.Millisecond, "minimum time before the kill")
	flag.DurationVar(&c.maxKill, "max", 250*time.Millisecond, "maximum time before the kill")
	flag.BoolVar(&c.verbose, "v", false, "print every round")
	flag.IntVar(&c.compact, "compact", 500, "child calls Compact every N writes, so kills land mid-compaction too (0 = never)")
	flag.BoolVar(&c.child, "child", false, "internal: run as the writer process")
	flag.IntVar(&c.round, "round", 0, "internal: which round the child is running")
	flag.Parse()

	if c.child {
		runChild(c)
		return
	}
	os.Exit(supervise(c))
}

// ---------------------------------------------------------------- workload

type op struct {
	index int
	key   string
	del   bool
	value string
}

// gen produces the same op sequence for the same (seed, round) in both the
// child, which executes it, and the supervisor, which models it.
type gen struct {
	rng   *rand.Rand
	seed  uint64
	round int
	keys  int
	vsize int
	next  int
}

func newGen(c config, round int) *gen {
	return &gen{
		rng:   rand.New(rand.NewPCG(c.seed, uint64(round))),
		seed:  c.seed,
		round: round,
		keys:  c.keys,
		vsize: c.valSize,
	}
}

func (g *gen) Next() op {
	o := op{index: g.next, key: fmt.Sprintf("k%05d", g.rng.IntN(g.keys))}
	g.next++
	if g.rng.IntN(8) == 0 {
		o.del = true
		return o
	}
	// Every value is unique to (seed, round, index), so a value that comes back
	// can be traced to exactly the write that produced it.
	v := fmt.Sprintf("s%d.r%d.i%d|", g.seed, g.round, o.index)
	if pad := g.vsize - len(v); pad > 0 {
		v += strings.Repeat("x", pad)
	}
	o.value = v
	return o
}

func storeOpts(c config) anvil.Options {
	o := anvil.DefaultOptions()
	o.Sync = c.sync
	o.MemtableSize = c.memtable
	return o
}

// ---------------------------------------------------------------- child

func runChild(c config) {
	s, err := anvil.Open(c.dir, storeOpts(c))
	if err != nil {
		fmt.Fprintln(os.Stderr, "child open:", err)
		os.Exit(3)
	}
	g := newGen(c, c.round)
	var buf []byte
	compact := c.compact
	for {
		o := g.Next()
		if compact > 0 && o.index > 0 && o.index%compact == 0 {
			switch err := s.Compact(); {
			case errors.Is(err, anvil.ErrNotImplemented):
				compact = 0 // Tier 2 not written yet; nothing to exercise
			case err != nil:
				fmt.Fprintf(os.Stderr, "child compact before op %d: %v\n", o.index, err)
				os.Exit(6)
			}
		}
		if o.del {
			err = s.Delete([]byte(o.key))
		} else {
			err = s.Put([]byte(o.key), []byte(o.value))
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "child op %d: %v\n", o.index, err)
			os.Exit(4)
		}
		// One write syscall per ack, issued only after the store returned nil.
		buf = strconv.AppendInt(buf[:0], int64(o.index), 10)
		buf = append(buf, '\n')
		if _, err := os.Stdout.Write(buf); err != nil {
			os.Exit(5)
		}
	}
}

// ---------------------------------------------------------------- supervisor

type state struct {
	present bool
	value   string
}

type tally struct {
	acked, adopted                             int
	lost, stale, resurrected, phantom, corrupt int
	tablesSeen                                 map[string]bool
	maxTables                                  int
}

func (t *tally) failures() int {
	return t.lost + t.stale + t.resurrected + t.phantom + t.corrupt
}

func supervise(c config) int {
	if c.seed == 0 {
		c.seed = uint64(time.Now().UnixNano())
	}
	if c.maxKill < c.minKill {
		c.maxKill = c.minKill
	}
	temp := c.dir == ""
	if temp {
		d, err := os.MkdirTemp("", "anvil-crash-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		c.dir = d
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	fmt.Printf("crashtest · seed %d · %d rounds · sync=%v · memtable %d · %d keys · compact every %d · kill after %v–%v\n",
		c.seed, c.rounds, c.sync, c.memtable, c.keys, c.compact, c.minKill, c.maxKill)
	fmt.Printf("store: %s\n\n", c.dir)

	model := map[string]state{}
	// Every value ever acked, per key, so a wrong value can be told apart:
	// an older real one (stale) versus one nobody wrote (corrupt).
	history := map[string]map[string]bool{}
	killRNG := rand.New(rand.NewPCG(c.seed, ^uint64(0)))
	t := &tally{tablesSeen: map[string]bool{}}
	start := time.Now()

	for round := 1; round <= c.rounds; round++ {
		delay := c.minKill + time.Duration(killRNG.Int64N(int64(c.maxKill-c.minKill)+1))

		acks, pending, err := runRound(c, self, round, delay, model, history)
		if err != nil {
			fmt.Printf("round %d: %v\n", round, err)
			return fail(c, round, t)
		}
		t.acked += acks

		bad, adopted, err := verify(c, model, history, pending, t)
		if err != nil {
			fmt.Printf("round %d: verify: %v\n", round, err)
			return fail(c, round, t)
		}
		if adopted {
			t.adopted++
		}
		if c.verbose || bad > 0 {
			fmt.Printf("round %4d · killed after %-6v · %5d acked · %3d tables · %d problems\n",
				round, delay.Round(time.Millisecond), acks, t.maxTables, bad)
		}
		if bad > 0 {
			return fail(c, round, t)
		}
		if !c.verbose && round%25 == 0 {
			fmt.Printf("  %d/%d rounds clean · %d acked so far\n", round, c.rounds, t.acked)
		}
	}

	summary(t, time.Since(start))
	fmt.Println("\nPASS")
	if temp && !c.keep {
		os.RemoveAll(c.dir)
	}
	return 0
}

// runRound starts a child, kills it after delay, and folds its acks into the
// model. It returns the one op that may have landed without an ack.
func runRound(c config, self string, round int, delay time.Duration,
	model map[string]state, history map[string]map[string]bool) (int, *op, error) {

	cmd := exec.Command(self,
		"-child",
		"-round", strconv.Itoa(round),
		"-seed", strconv.FormatUint(c.seed, 10),
		"-dir", c.dir,
		"-sync="+strconv.FormatBool(c.sync),
		"-memtable", strconv.FormatInt(c.memtable, 10),
		"-keys", strconv.Itoa(c.keys),
		"-value", strconv.Itoa(c.valSize),
		"-compact", strconv.Itoa(c.compact),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, nil, err
	}
	if err := cmd.Start(); err != nil {
		return 0, nil, err
	}

	g := newGen(c, round)
	type result struct {
		acks int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		sc := bufio.NewScanner(out)
		n := 0
		for sc.Scan() {
			idx, err := strconv.Atoi(sc.Text())
			if err != nil || idx != n {
				// A torn ack line is possible only if the kill split a write
				// syscall, which pipes do not do for writes this small.
				done <- result{n, fmt.Errorf("oracle out of order: got %q, want %d", sc.Text(), n)}
				return
			}
			o := g.Next()
			apply(model, history, o)
			n++
		}
		done <- result{n, nil}
	}()

	timer := time.NewTimer(delay)
	var res result
	killed := false
	select {
	case <-timer.C:
		cmd.Process.Kill() // SIGKILL
		killed = true
		res = <-done
	case res = <-done:
		// Either the child died on its own, or the oracle broke and stopped
		// reading. Kill it regardless, or it blocks forever on a full pipe.
		timer.Stop()
		cmd.Process.Kill()
	}
	waitErr := cmd.Wait()

	if res.err != nil {
		return res.acks, nil, res.err
	}
	if !killed {
		return res.acks, nil, fmt.Errorf("child exited before the kill (%v): %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	pending := g.Next()
	return res.acks, &pending, nil
}

func apply(model map[string]state, history map[string]map[string]bool, o op) {
	if o.del {
		model[o.key] = state{}
		return
	}
	model[o.key] = state{present: true, value: o.value}
	if history[o.key] == nil {
		history[o.key] = map[string]bool{}
	}
	history[o.key][o.value] = true
}

// verify opens the store and checks every key in the keyspace against the
// model. It returns how many keys were wrong and whether the pending op was
// found to have landed.
func verify(c config, model map[string]state, history map[string]map[string]bool,
	pending *op, t *tally) (bad int, adopted bool, err error) {

	s, err := anvil.Open(c.dir, storeOpts(c))
	if err != nil {
		return 0, false, fmt.Errorf("store would not open after the kill: %w", err)
	}
	defer s.Close()

	// The pending op is allowed to have landed. Decide that first, from its own
	// key, so the check below runs against a single consistent model.
	if pending != nil {
		got, gerr := s.Get([]byte(pending.key))
		landed := (pending.del && errors.Is(gerr, anvil.ErrNotFound)) ||
			(!pending.del && gerr == nil && string(got) == pending.value)
		want := model[pending.key]
		alreadyTrue := (pending.del && !want.present) || (!pending.del && want.present && want.value == pending.value)
		if landed && !alreadyTrue {
			apply(model, history, *pending)
			adopted = true
		}
	}

	var live []string
	for i := 0; i < c.keys; i++ {
		key := fmt.Sprintf("k%05d", i)
		want := model[key]
		got, gerr := s.Get([]byte(key))
		if gerr != nil && !errors.Is(gerr, anvil.ErrNotFound) {
			return bad, adopted, fmt.Errorf("get %s: %w", key, gerr)
		}
		present := gerr == nil
		if want.present {
			live = append(live, key)
		}

		switch {
		case want.present && present && string(got) == want.value:
		case !want.present && !present:
		case want.present && !present:
			t.lost++
			bad++
			fmt.Printf("  LOST         %s: acked %q, store has nothing\n", key, short(want.value))
		case !want.present && present:
			if history[key][string(got)] {
				t.resurrected++
				fmt.Printf("  RESURRECTED  %s: acked delete, store has older %q\n", key, short(string(got)))
			} else {
				t.phantom++
				fmt.Printf("  PHANTOM      %s: never written, store has %q\n", key, short(string(got)))
			}
			bad++
		default:
			if history[key][string(got)] {
				t.stale++
				fmt.Printf("  STALE        %s: want %q, store has older %q\n", key, short(want.value), short(string(got)))
			} else {
				t.corrupt++
				fmt.Printf("  CORRUPT      %s: want %q, store has %q\n", key, short(want.value), short(string(got)))
			}
			bad++
		}
	}

	// Keys() merges the memtable and every table on its own path; it has to
	// agree with key-by-key Get.
	keys := s.Keys()
	sort.Strings(live)
	if strings.Join(keys, ",") != strings.Join(live, ",") {
		bad++
		fmt.Printf("  KEYS         Keys() returned %d keys, model has %d live\n", len(keys), len(live))
	}

	st := s.Stats()
	if st.Tables > t.maxTables {
		t.maxTables = st.Tables
	}
	ents, _ := os.ReadDir(c.dir)
	onDisk := 0
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".sst") {
			onDisk++
			t.tablesSeen[e.Name()] = true
		}
	}
	// Every table file on disk should be one the store is reading from. An
	// extra one is an orphan; a missing one is a table the store thinks it has.
	if onDisk != st.Tables {
		bad++
		fmt.Printf("  TABLES       %d .sst files on disk, store has %d open\n", onDisk, st.Tables)
	}
	return bad, adopted, nil
}

func short(s string) string {
	if i := strings.IndexByte(s, '|'); i >= 0 {
		return s[:i]
	}
	return s
}

func summary(t *tally, elapsed time.Duration) {
	fmt.Printf("\n%-14s %d\n", "acked writes", t.acked)
	fmt.Printf("%-14s %d  (unacked writes that landed before the kill; allowed)\n", "adopted", t.adopted)
	fmt.Printf("%-14s %d\n", "lost", t.lost)
	fmt.Printf("%-14s %d\n", "stale", t.stale)
	fmt.Printf("%-14s %d\n", "resurrected", t.resurrected)
	fmt.Printf("%-14s %d\n", "phantom", t.phantom)
	fmt.Printf("%-14s %d\n", "corrupt", t.corrupt)
	fmt.Printf("%-14s %d distinct, %d open at most\n", "sstables", len(t.tablesSeen), t.maxTables)
	fmt.Printf("%-14s %v\n", "elapsed", elapsed.Round(time.Millisecond))
}

func fail(c config, round int, t *tally) int {
	summary(t, 0)
	fmt.Printf("\nFAIL at round %d. Store left at %s\n", round, c.dir)
	fmt.Printf("Replay the same workload and kill delays with:\n\n  go run ./cmd/crashtest -seed %d -rounds %d -sync=%v -memtable %d -keys %d -value %d -compact %d -min %v -max %v\n\n",
		c.seed, round, c.sync, c.memtable, c.keys, c.valSize, c.compact, c.minKill, c.maxKill)
	fmt.Println("The seed fixes the workload and each kill delay. Where inside a write the kill")
	fmt.Println("lands still depends on the OS scheduler, so a replay is close, not bit-identical.")
	return 1
}
