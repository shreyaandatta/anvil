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
)

func main() {
	dir := flag.String("dir", "./anvil-data", "store directory")
	noSync := flag.Bool("no-sync", false, "skip fsync on write (fast, and no longer durable)")
	flag.Parse()

	opts := anvil.DefaultOptions()
	if *noSync {
		opts.Sync = false
	}

	s, err := anvil.Open(*dir, opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	defer s.Close()

	st := s.Stats()
	fmt.Printf("anvil · %s · %d keys · %d bytes", *dir, st.Keys, st.LogBytes)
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

	case "stats":
		st := s.Stats()
		fmt.Printf("keys       %d\n", st.Keys)
		fmt.Printf("live       %d bytes\n", st.LiveBytes)
		fmt.Printf("dead       %d bytes\n", st.DeadBytes)
		fmt.Printf("log        %d bytes\n", st.LogBytes)
		fmt.Printf("seq        %d\n", st.Seq)
		if st.LogBytes > 0 {
			fmt.Printf("amplif.    %.2fx  (log size / live bytes)\n",
				float64(st.LogBytes)/float64(max64(st.LiveBytes, 1)))
		}

	case "help", "?":
		fmt.Print(usage)

	case "exit", "quit":
		return true

	default:
		fmt.Printf("unknown command %q — try \"help\"\n", cmd)
	}
	return false
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

const usage = `commands:
  put <key> <value>   write a key
  get <key>           read a key
  del <key>           delete a key
  keys                list live keys
  stats               counters, including space amplification
  exit                quit

the log is append-only and never compacted at this tier, so "stats" will show
amplification climbing as you overwrite keys. that number is what tier 1 exists
to bring back down.
`
