// Command anvil is a small REPL over the Anvil storage engine.
//
//	go run ./cmd/anvil -dir /tmp/anvil-demo
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/shreyaandatta/anvil"
	"github.com/shreyaandatta/anvil/events"
)

func main() {
	dir := flag.String("dir", "./anvil-data", "store directory")
	noSync := flag.Bool("no-sync", false, "skip fsync on write (fast, and no longer durable)")
	evSock := flag.String("events", "", "stream engine events as NDJSON on this Unix socket (watch with: nc -U <path>)")
	flag.Parse()

	opts := anvil.DefaultOptions()
	if *noSync {
		opts.Sync = false
	}
	if *evSock != "" {
		opts.Events = events.NewBus(0)
		srv, err := events.ListenUnix(*evSock, opts.Events)
		if err != nil {
			fmt.Fprintln(os.Stderr, "events:", err)
			os.Exit(1)
		}
		defer srv.Close()
		defer os.Remove(*evSock)
		fmt.Printf("streaming events on %s\n", *evSock)
	}

	s, err := anvil.Open(*dir, opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	defer s.Close()

	st := s.Stats()
	fmt.Printf("anvil · %s · %d tables · %d keys buffered", *dir, st.Tables, st.MemKeys)
	if !opts.Sync {
		fmt.Print(" · \x1b[33msync disabled — writes are not durable\x1b[0m")
	}
	fmt.Print("\n\"help\" for commands.\n\n")

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for {
		fmt.Print("anvil> ")
		if !sc.Scan() {
			fmt.Println()
			return
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if quit := run(s, line); quit {
			return
		}
	}
}

func run(s *anvil.Store, line string) (quit bool) {
	cmd, rest, _ := strings.Cut(line, " ")
	rest = strings.TrimSpace(rest)

	switch cmd {
	case "put", "set":
		key, val, ok := strings.Cut(rest, " ")
		if !ok || key == "" {
			fmt.Println("usage: put <key> <value>")
			return false
		}
		if err := s.Put([]byte(key), []byte(val)); err != nil {
			fmt.Println("error:", err)
			return false
		}
		fmt.Println("ok")

	case "get":
		if rest == "" {
			fmt.Println("usage: get <key>")
			return false
		}
		v, err := s.Get([]byte(rest))
		if errors.Is(err, anvil.ErrNotFound) {
			fmt.Println("(nil)")
			return false
		}
		if err != nil {
			fmt.Println("error:", err)
			return false
		}
		fmt.Printf("%s\n", v)

	case "del", "delete":
		if rest == "" {
			fmt.Println("usage: del <key>")
			return false
		}
		if err := s.Delete([]byte(rest)); err != nil {
			fmt.Println("error:", err)
			return false
		}
		fmt.Println("ok")

	case "keys":
		keys := s.Keys()
		sort.Strings(keys)
		if len(keys) == 0 {
			fmt.Println("(empty)")
			return false
		}
		for _, k := range keys {
			fmt.Println(k)
		}

	case "scan":
		// scan [start [end]]: keys in order, from start up to but not including end.
		var start, end []byte
		if f := strings.Fields(rest); len(f) > 0 {
			start = []byte(f[0])
			if len(f) > 1 {
				end = []byte(f[1])
			}
		}
		const limit = 100
		n := 0
		err := s.Scan(start, end, func(k, v []byte) bool {
			if n == limit {
				n++
				return false
			}
			n++
			fmt.Printf("%s = %s\n", k, clip(v, 60))
			return true
		})
		switch {
		case err != nil:
			fmt.Println("error:", err)
		case n == 0:
			fmt.Println("(empty)")
		case n > limit:
			fmt.Printf("... stopped after %d keys; narrow the range to see more\n", limit)
		}

	case "tables":
		tables, err := s.Tables()
		if err != nil {
			fmt.Println("error:", err)
			return false
		}
		if len(tables) == 0 {
			fmt.Println("(no sstables yet; \"flush\" writes the memtable out as one)")
			return false
		}
		fmt.Println("newest first, which is the order a read checks them in:")
		for _, t := range tables {
			fmt.Printf("  %s  %8d bytes  %6d entries  %5d tombstones  %s .. %s\n",
				t.Name, t.Bytes, t.Entries, t.Tombstones, clip([]byte(t.First), 24), clip([]byte(t.Last), 24))
		}

	case "compact":
		err := s.Compact()
		switch {
		case errors.Is(err, anvil.ErrNotImplemented):
			fmt.Println("compaction is not written yet; it is the next piece of the engine")
		case err != nil:
			fmt.Println("error:", err)
		default:
			fmt.Printf("compacted: %d sstables on disk\n", s.Stats().Tables)
		}

	case "stats":
		st := s.Stats()
		fmt.Printf("live keys    %d\n", s.Count())
		fmt.Printf("memtable     %d keys, %d bytes\n", st.MemKeys, st.MemBytes)
		fmt.Printf("sstables     %d files, %d bytes\n", st.Tables, st.SSTBytes)
		fmt.Printf("wal          %d bytes unflushed\n", st.WALBytes)
		fmt.Printf("flushes      %d this session\n", st.Flushes)
		fmt.Printf("seq          %d\n", st.Seq)
		if st.EventsDropped > 0 {
			fmt.Printf("events lost  %d (viewer fell behind; writes were not slowed)\n", st.EventsDropped)
		}

	case "flush":
		if err := s.Flush(); err != nil {
			fmt.Println("error:", err)
			return false
		}
		fmt.Printf("flushed — %d sstables on disk\n", s.Stats().Tables)

	case "help", "?":
		fmt.Print(usage)

	case "exit", "quit":
		return true

	default:
		fmt.Printf("unknown command %q — try \"help\"\n", cmd)
	}
	return false
}

// clip shortens a value for display.
func clip(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

const usage = `commands:
  put <key> <value>   write a key
  get <key>           read a key
  del <key>           delete a key
  keys                list live keys
  scan [start [end]]  keys and values in order, from start up to end
  stats               memtable, sstable and wal counters
  tables              every sstable: size, entries, tombstones, key range
  flush               force the memtable out to an sstable now
  compact             merge sstables (not written yet)
  exit                quit

writes land in the wal, then a sorted memtable. at the size threshold the
memtable becomes an immutable sstable and the wal is truncated. reads check the
memtable first, then each sstable newest to oldest.

nothing compacts those sstables yet, so overwriting the same key across several
flushes leaves a copy in each. that is what tier 2 exists to fix.

to watch all of this happen: go run ./cmd/anvil-viz
`
