// Command bench compares Anvil with SQLite and Pebble on the same workloads.
//
//	cd bench && go run . -n 200000
//
// It lives in its own module so that the engine keeps a dependency-free
// go.mod: only this benchmark pulls in Pebble and SQLite.
//
// Anvil is expected to lose most of these. The point is to publish by how
// much and to explain why. See results/bench.md.
package main

import (
	"flag"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

var (
	pebbleVersion = moduleVersion("github.com/cockroachdb/pebble")
	sqliteVersion = moduleVersion("modernc.org/sqlite")
)

func moduleVersion(path string) string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path == path {
				return d.Version
			}
		}
	}
	return "(unknown version)"
}

func sleepMS(ms int) { time.Sleep(time.Duration(ms) * time.Millisecond) }

type config struct {
	n         int // keys
	valueSize int
	reads     int
	scans     int
	scanLen   int
	passes    int // overwrite passes
	durable   int // fully synced writes
	runs      int // repetitions; the report gives the median
	dir       string
	only      string
}

type result struct {
	workload string
	engine   string
	ops      int
	elapsed  time.Duration
	p50, p99 time.Duration
	note     string

	// Set on the median result when there were several runs: the slowest and
	// fastest throughput seen, so the spread is published with the number.
	lo, hi float64
	runs   int
}

func (r result) perSec() float64 { return float64(r.ops) / r.elapsed.Seconds() }

type space struct {
	engine              string
	logical, live, disk int64 // bytes asked to store; bytes of live data; bytes on disk
	written             int64 // bytes written to disk, or -1
}

func key(i int) []byte { return []byte(fmt.Sprintf("key%013d", i)) }

// values is a pool of random byte strings, generated before any timing starts.
//
// They are random bytes, not letters, and there are enough of them that a
// 4 KB block holds no repeats. Pebble compresses its blocks and Anvil does
// not; with one repeated value (an earlier version of this benchmark) Pebble
// stored 110 MB of data in 12 MB and the space comparison meant nothing.
type values [][]byte

func newValues(rng *rand.Rand, size int) values {
	pool := make(values, 4096)
	for i := range pool {
		b := make([]byte, size)
		for j := range b {
			b[j] = byte(rng.Uint32())
		}
		pool[i] = b
	}
	return pool
}

func (v values) at(i int) []byte { return v[i%len(v)] }

// timed runs fn ops times and returns throughput and latency percentiles.
func timed(workload, engine string, ops int, fn func(i int) error) (result, error) {
	lat := make([]time.Duration, ops)
	start := time.Now()
	for i := 0; i < ops; i++ {
		t := time.Now()
		if err := fn(i); err != nil {
			return result{}, fmt.Errorf("%s on %s, op %d: %w", workload, engine, i, err)
		}
		lat[i] = time.Since(t)
	}
	elapsed := time.Since(start)
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	return result{
		workload: workload, engine: engine, ops: ops, elapsed: elapsed,
		p50: lat[ops/2], p99: lat[ops*99/100],
	}, nil
}

func dirSize(dir string) int64 {
	var total int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	return total
}

func run(cfg config, e opener) ([]result, []space, error) {
	var out []result
	var spaces []space
	pair := int64(len(key(0)) + cfg.valueSize)
	fresh := func(name string, durable bool) (engine, string, error) {
		dir := filepath.Join(cfg.dir, strings.ToLower(e.name)+"-"+name)
		os.RemoveAll(dir)
		eng, err := e.open(dir, durable)
		return eng, dir, err
	}
	add := func(r result, err error) error {
		if err == nil {
			out = append(out, r)
			fmt.Fprintf(os.Stderr, "  %-8s %-22s %10.0f ops/s   p50 %-10v p99 %v\n", e.name, r.workload, r.perSec(), r.p50, r.p99)
		}
		return err
	}

	// 1. Sequential write: keys in ascending order into an empty store.
	{
		rng := rand.New(rand.NewPCG(1, 1))
		eng, _, err := fresh("seq", false)
		if err != nil {
			return nil, nil, err
		}
		vals := newValues(rng, cfg.valueSize)
		err = add(timed("sequential write", e.name, cfg.n, func(i int) error { return eng.Put(key(i), vals.at(i)) }))
		eng.Close()
		if err != nil {
			return nil, nil, err
		}
	}

	// 2. Random write, then everything that reads from the result.
	rng := rand.New(rand.NewPCG(2, 2))
	eng, dir, err := fresh("rand", false)
	if err != nil {
		return nil, nil, err
	}
	defer func() { eng.Close() }()
	order := rng.Perm(cfg.n)
	vals := newValues(rng, cfg.valueSize)
	if err := add(timed("random write", e.name, cfg.n, func(i int) error { return eng.Put(key(order[i]), vals.at(i)) })); err != nil {
		return nil, nil, err
	}
	if err := eng.Settle(); err != nil {
		return nil, nil, err
	}
	spaces = append(spaces, space{
		engine: e.name + ", every key written once", logical: pair * int64(cfg.n), live: pair * int64(cfg.n),
		disk: eng.DiskBytes(dir), written: eng.WrittenBytes(),
	})

	// 3. Random read of keys that exist.
	if err := add(timed("random read", e.name, cfg.reads, func(int) error {
		ok, err := eng.Get(key(rng.IntN(cfg.n)))
		if err == nil && !ok {
			return fmt.Errorf("a key that was written is missing")
		}
		return err
	})); err != nil {
		return nil, nil, err
	}

	// 4. Random read of keys that do not exist. They fall between real keys,
	// so nothing can rule them out by range alone.
	if err := add(timed("read, key absent", e.name, cfg.reads, func(int) error {
		ok, err := eng.Get(append(key(rng.IntN(cfg.n)), 'x'))
		if err == nil && ok {
			return fmt.Errorf("a key that was never written was found")
		}
		return err
	})); err != nil {
		return nil, nil, err
	}

	// 5. Range scan: scanLen keys in order from a random start.
	r, err := timed("range scan", e.name, cfg.scans, func(int) error {
		n, err := eng.Scan(key(rng.IntN(cfg.n-cfg.scanLen)), cfg.scanLen)
		if err == nil && n != cfg.scanLen {
			return fmt.Errorf("scan returned %d keys, want %d", n, cfg.scanLen)
		}
		return err
	})
	r.note = fmt.Sprintf("%d keys per scan", cfg.scanLen)
	if err := add(r, err); err != nil {
		return nil, nil, err
	}

	// 6. Mixed: half reads, half overwrites, at random.
	if err := add(timed("mixed 50/50", e.name, cfg.reads, func(i int) error {
		k := key(rng.IntN(cfg.n))
		if i%2 == 0 {
			_, err := eng.Get(k)
			return err
		}
		return eng.Put(k, vals.at(i))
	})); err != nil {
		return nil, nil, err
	}
	eng.Close()

	// 7. Overwrite: every key written cfg.passes times. Only the last version
	// of each is live, so this is where an engine that never cleans up shows it.
	eng, dir, err = fresh("overwrite", false)
	if err != nil {
		return nil, nil, err
	}
	total := cfg.n * cfg.passes
	if err := add(timed("overwrite", e.name, total, func(i int) error {
		if i%cfg.n == 0 {
			rng.Shuffle(len(order), func(a, b int) { order[a], order[b] = order[b], order[a] })
		}
		return eng.Put(key(order[i%cfg.n]), vals.at(i))
	})); err != nil {
		return nil, nil, err
	}
	if err := eng.Settle(); err != nil {
		return nil, nil, err
	}
	spaces = append(spaces, space{
		engine: fmt.Sprintf("%s, every key written %d times", e.name, cfg.passes), logical: pair * int64(total), live: pair * int64(cfg.n),
		disk: eng.DiskBytes(dir), written: eng.WrittenBytes(),
	})
	// Reads after the overwrites: the newest version is what must come back,
	// and an engine with old versions lying around has more places to look.
	if err := add(timed("read after overwrite", e.name, cfg.reads, func(int) error {
		_, err := eng.Get(key(rng.IntN(cfg.n)))
		return err
	})); err != nil {
		return nil, nil, err
	}
	eng.Close()

	// 8. Durable write: every write fsynced before it returns.
	eng, _, err = fresh("durable", true)
	if err != nil {
		return nil, nil, err
	}
	if err := add(timed("durable write", e.name, cfg.durable, func(i int) error { return eng.Put(key(i), vals.at(i)) })); err != nil {
		return nil, nil, err
	}
	return out, spaces, nil
}

func main() {
	cfg := config{}
	flag.IntVar(&cfg.n, "n", 200_000, "keys")
	flag.IntVar(&cfg.valueSize, "value", 100, "bytes per value")
	flag.IntVar(&cfg.reads, "reads", 100_000, "operations in each read and mixed workload")
	flag.IntVar(&cfg.scans, "scans", 2_000, "range scans")
	flag.IntVar(&cfg.scanLen, "scan-len", 100, "keys per range scan")
	flag.IntVar(&cfg.passes, "passes", 5, "times each key is written in the overwrite workload")
	flag.IntVar(&cfg.durable, "durable", 300, "fsynced writes in the durable workload")
	flag.IntVar(&cfg.runs, "runs", 1, "repeat everything this many times and report the median")
	flag.StringVar(&cfg.dir, "dir", "", "working directory (default: a temporary one, removed afterwards)")
	flag.StringVar(&cfg.only, "only", "", "run one engine: anvil, pebble or sqlite")
	flag.Parse()

	if cfg.dir == "" {
		tmp, err := os.MkdirTemp("", "anvil-bench-")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer os.RemoveAll(tmp)
		cfg.dir = tmp
	}

	if cfg.runs < 1 {
		cfg.runs = 1
	}
	var results []result
	var spaces []space
	// Engines take turns within each run rather than one engine doing all its
	// runs back to back, so a stretch of background load on the machine is
	// shared out instead of landing on one engine.
	for r := 1; r <= cfg.runs; r++ {
		for _, e := range engines {
			if cfg.only != "" && !strings.EqualFold(cfg.only, e.name) {
				continue
			}
			fmt.Fprintf(os.Stderr, "%s, run %d of %d\n", e.name, r, cfg.runs)
			res, sp, err := run(cfg, e)
			if err != nil {
				fmt.Fprintln(os.Stderr, "bench:", err)
				os.Exit(1)
			}
			results = append(results, res...)
			if r == cfg.runs {
				spaces = append(spaces, sp...) // byte counts do not depend on timing
			}
		}
	}
	report(cfg, medians(results), spaces)
}

// medians collapses repeated results to the run with the median throughput,
// keeping that run's latencies and recording the spread.
func medians(all []result) []result {
	type id struct{ workload, engine string }
	groups := map[id][]result{}
	var order []id
	for _, r := range all {
		k := id{r.workload, r.engine}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	out := make([]result, 0, len(order))
	for _, k := range order {
		g := groups[k]
		sort.Slice(g, func(i, j int) bool { return g[i].perSec() < g[j].perSec() })
		m := g[len(g)/2]
		m.lo, m.hi, m.runs = g[0].perSec(), g[len(g)-1].perSec(), len(g)
		out = append(out, m)
	}
	return out
}

func dur(d time.Duration) string {
	switch {
	case d < time.Microsecond:
		return fmt.Sprintf("%d ns", d.Nanoseconds())
	case d < time.Millisecond:
		return fmt.Sprintf("%.1f µs", float64(d.Nanoseconds())/1e3)
	default:
		return fmt.Sprintf("%.2f ms", float64(d.Nanoseconds())/1e6)
	}
}

func commas(n int64) string {
	s := fmt.Sprintf("%d", n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func mb(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/(1<<20)) }

// report prints Markdown, so the output can be pasted into results/bench.md.
func report(cfg config, results []result, spaces []space) {
	fmt.Printf("    go          %s %s/%s, %d CPUs\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
	if load, err := exec.Command("sysctl", "-n", "vm.loadavg").Output(); err == nil {
		fmt.Printf("    load        %s (1, 5 and 15 minute averages when the run finished)\n", strings.Trim(strings.TrimSpace(string(load)), "{} "))
	}
	fmt.Printf("    keys        %s, %d-byte keys, %d-byte values\n", commas(int64(cfg.n)), len(key(0)), cfg.valueSize)
	if cfg.runs > 1 {
		fmt.Printf("    runs        %d; each figure is the median run, with the range across runs\n", cfg.runs)
	}
	for _, e := range engines {
		fmt.Printf("    %-11s %s\n", strings.ToLower(e.name), e.about)
	}
	fmt.Println()

	var workloads []string
	seen := map[string]bool{}
	for _, r := range results {
		if !seen[r.workload] {
			seen[r.workload] = true
			workloads = append(workloads, r.workload)
		}
	}
	for _, w := range workloads {
		var rows []result
		for _, r := range results {
			if r.workload == w {
				rows = append(rows, r)
			}
		}
		title := w
		if rows[0].note != "" {
			title += " (" + rows[0].note + ")"
		}
		fmt.Printf("**%s**, %s operations\n\n", title, commas(int64(rows[0].ops)))
		if cfg.runs > 1 {
			fmt.Println("| Engine | ops/sec (median) | range across runs | p50 | p99 | vs Anvil |")
			fmt.Println("|---|---|---|---|---|---|")
		} else {
			fmt.Println("| Engine | ops/sec | p50 | p99 | vs Anvil |")
			fmt.Println("|---|---|---|---|---|")
		}
		var base float64
		for _, r := range rows {
			if r.engine == "Anvil" {
				base = r.perSec()
			}
		}
		for _, r := range rows {
			rel := "–"
			if base > 0 && r.engine != "Anvil" {
				rel = fmt.Sprintf("%.2f×", r.perSec()/base)
			}
			if cfg.runs > 1 {
				fmt.Printf("| %s | %s | %s – %s | %s | %s | %s |\n", r.engine, commas(int64(r.perSec())),
					commas(int64(r.lo)), commas(int64(r.hi)), dur(r.p50), dur(r.p99), rel)
			} else {
				fmt.Printf("| %s | %s | %s | %s | %s |\n", r.engine, commas(int64(r.perSec())), dur(r.p50), dur(r.p99), rel)
			}
		}
		fmt.Println()
	}

	fmt.Println("**Space and write amplification**")
	fmt.Println()
	fmt.Println("| Engine and workload | Live data | On disk | Space amp | Written to disk | Write amp |")
	fmt.Println("|---|---|---|---|---|---|")
	for _, s := range spaces {
		written, wamp := "not reported", "–"
		if s.written >= 0 {
			written = mb(s.written)
			wamp = fmt.Sprintf("%.2f×", float64(s.written)/float64(s.logical))
		}
		fmt.Printf("| %s | %s | %s | %.2f× | %s | %s |\n", s.engine, mb(s.live), mb(s.disk), float64(s.disk)/float64(s.live), written, wamp)
	}
}
