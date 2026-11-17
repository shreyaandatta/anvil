package anvil

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"testing"
)

type kv struct{ k, v string }

func collect(t *testing.T, s *Store, start, end string) []kv {
	t.Helper()
	var st, en []byte
	if start != "" {
		st = []byte(start)
	}
	if end != "" {
		en = []byte(end)
	}
	var out []kv
	if err := s.Scan(st, en, func(k, v []byte) bool {
		out = append(out, kv{string(k), string(v)})
		return true
	}); err != nil {
		t.Fatalf("Scan(%q, %q): %v", start, end, err)
	}
	return out
}

func modelRange(model map[string]string, start, end string) []kv {
	var out []kv
	for k, v := range model {
		if start != "" && k < start {
			continue
		}
		if end != "" && k >= end {
			continue
		}
		out = append(out, kv{k, v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].k < out[j].k })
	return out
}

func sameKVs(a, b []kv) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Random puts, overwrites and deletes across many flushes; every range read,
// with every kind of bound, must agree with a sorted map.
func TestScanAgreesWithModel(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, tiny())
	rng := rand.New(rand.NewPCG(7, 11))
	model := map[string]string{}
	key := func() string { return fmt.Sprintf("key%03d", rng.IntN(200)) }

	check := func(when string) {
		t.Helper()
		ranges := [][2]string{{"", ""}, {"key050", ""}, {"", "key120"}, {"key050", "key120"},
			{"key120", "key050"}, {"a", "b"}, {"key0995", "zzz"}, {"key100", "key100"}, {"key100", "key101"}}
		for i := 0; i < 20; i++ {
			a, b := key(), key()
			ranges = append(ranges, [2]string{a, b})
		}
		for _, r := range ranges {
			got, want := collect(t, s, r[0], r[1]), modelRange(model, r[0], r[1])
			if !sameKVs(got, want) {
				t.Fatalf("%s: Scan(%q, %q) returned %d pairs, want %d\n got %v\nwant %v", when, r[0], r[1], len(got), len(want), got, want)
			}
		}
	}

	for round := 0; round < 5; round++ {
		for i := 0; i < 400; i++ {
			k := key()
			if rng.IntN(4) == 0 {
				if err := s.Delete([]byte(k)); err != nil {
					t.Fatal(err)
				}
				delete(model, k)
				continue
			}
			v := fmt.Sprintf("r%d-i%d", round, i)
			if err := s.Put([]byte(k), []byte(v)); err != nil {
				t.Fatal(err)
			}
			model[k] = v
		}
		check(fmt.Sprintf("round %d", round))
		s.Close()
		s = mustOpen(t, dir, tiny())
		check(fmt.Sprintf("round %d after reopen", round))
	}
	if s.Stats().Tables < 5 {
		t.Fatalf("only %d tables: the test did not exercise a real merge", s.Stats().Tables)
	}
	s.Close()
}

// The same key in the memtable and in several tables: only the newest is seen,
// and a tombstone on top hides all of them.
func TestScanNewestVersionWins(t *testing.T) {
	s := mustOpen(t, t.TempDir(), DefaultOptions())
	defer s.Close()

	for i := 0; i < 3; i++ {
		s.Put([]byte("a"), []byte(fmt.Sprintf("a%d", i)))
		s.Put([]byte("b"), []byte(fmt.Sprintf("b%d", i)))
		s.Put([]byte("c"), []byte(fmt.Sprintf("c%d", i)))
		mustFlush(t, s)
	}
	s.Put([]byte("a"), []byte("mem")) // memtable beats every table
	s.Delete([]byte("b"))             // an unflushed tombstone hides three copies

	got := collect(t, s, "", "")
	want := []kv{{"a", "mem"}, {"c", "c2"}}
	if !sameKVs(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	mustFlush(t, s) // the same answer once the tombstone is on disk
	if got := collect(t, s, "", ""); !sameKVs(got, want) {
		t.Fatalf("after flush got %v, want %v", got, want)
	}
}

func TestScanStopsWhenAsked(t *testing.T) {
	s := mustOpen(t, t.TempDir(), tiny())
	defer s.Close()
	for i := 0; i < 100; i++ {
		s.Put([]byte(fmt.Sprintf("k%03d", i)), []byte("v"))
	}
	var seen []string
	s.Scan(nil, nil, func(k, _ []byte) bool {
		seen = append(seen, string(k))
		return len(seen) < 5
	})
	if len(seen) != 5 || seen[0] != "k000" || seen[4] != "k004" {
		t.Fatalf("early stop saw %v", seen)
	}
}

func TestScanOnEmptyAndClosedStore(t *testing.T) {
	s := mustOpen(t, t.TempDir(), DefaultOptions())
	if got := collect(t, s, "", ""); len(got) != 0 {
		t.Fatalf("empty store scanned %v", got)
	}
	s.Close()
	if err := s.Scan(nil, nil, func(_, _ []byte) bool { return true }); !errors.Is(err, ErrClosed) {
		t.Fatalf("Scan on a closed store: %v", err)
	}
}

func TestTablesDescribesWhatIsOnDisk(t *testing.T) {
	s := mustOpen(t, t.TempDir(), DefaultOptions())
	defer s.Close()

	s.Put([]byte("b"), []byte("1"))
	s.Put([]byte("d"), []byte("2"))
	mustFlush(t, s)
	s.Put([]byte("a"), []byte("3"))
	s.Delete([]byte("d"))
	s.Put([]byte("z"), []byte("4"))
	mustFlush(t, s)

	for pass := 0; pass < 2; pass++ { // the second pass is served from the cache
		ts, err := s.Tables()
		if err != nil {
			t.Fatal(err)
		}
		if len(ts) != 2 {
			t.Fatalf("got %d tables, want 2", len(ts))
		}
		newest, oldest := ts[0], ts[1]
		if newest.Name <= oldest.Name {
			t.Fatalf("not newest first: %s then %s", newest.Name, oldest.Name)
		}
		if newest.Entries != 3 || newest.Tombstones != 1 || newest.First != "a" || newest.Last != "z" {
			t.Fatalf("newest table described wrongly: %+v", newest)
		}
		if oldest.Entries != 2 || oldest.Tombstones != 0 || oldest.First != "b" || oldest.Last != "d" {
			t.Fatalf("oldest table described wrongly: %+v", oldest)
		}
		if newest.Bytes == 0 || newest.Blocks == 0 {
			t.Fatalf("missing size: %+v", newest)
		}
	}
}

func BenchmarkScan1000(b *testing.B) {
	opts := DefaultOptions()
	opts.Sync = false
	opts.MemtableSize = 256 << 10
	s, err := Open(b.TempDir(), opts)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	val := make([]byte, 100)
	const n = 100_000
	for i := 0; i < n; i++ {
		s.Put([]byte(fmt.Sprintf("key%09d", (i*7919)%n)), val)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := []byte(fmt.Sprintf("key%09d", (i*104729)%(n-1000)))
		count := 0
		s.Scan(start, nil, func(_, _ []byte) bool {
			count++
			return count < 1000
		})
	}
}
