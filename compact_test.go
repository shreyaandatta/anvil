package anvil

// The Tier 2 compaction contract.
//
// These tests are written before the code they test, on purpose. Every one
// skips while Compact returns ErrNotImplemented. Once it returns anything else
// they run, and a compaction that passes all of them, and survives
// cmd/crashtest with compaction in the loop, is one you can defend.
//
// They are strategy-neutral: size-tiered, leveled or a full merge should all
// pass. None of them looks at file names or at the MANIFEST format.

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"github.com/shreyaandatta/anvil/events"
)

func compact(t *testing.T, s *Store) {
	t.Helper()
	err := s.Compact()
	if errors.Is(err, ErrNotImplemented) {
		t.Skip("Compact not written yet (Tier 2)")
	}
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
}

func mustOpen(t *testing.T, dir string, opts Options) *Store {
	t.Helper()
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func mustFlush(t *testing.T, s *Store) {
	t.Helper()
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

// checkModel asserts the store and a map agree on every key either has seen.
func checkModel(t *testing.T, s *Store, model map[string]string, universe []string, when string) {
	t.Helper()
	for _, k := range universe {
		want, live := model[k]
		got, err := s.Get([]byte(k))
		switch {
		case live && err != nil:
			t.Fatalf("%s: %s: want %q, got error %v", when, k, want, err)
		case live && string(got) != want:
			t.Fatalf("%s: %s: want %q, got %q", when, k, want, got)
		case !live && !errors.Is(err, ErrNotFound):
			t.Fatalf("%s: %s: should be absent, got %q (err %v)", when, k, got, err)
		}
	}
	if got, want := s.Count(), len(model); got != want {
		t.Fatalf("%s: Count = %d, want %d", when, got, want)
	}
}

// checkNoOrphans asserts every .sst on disk is open, and no .tmp debris is left
// behind by a compaction that finished.
func checkNoOrphans(t *testing.T, s *Store, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var ssts int
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover temp file after a successful compaction: %s", e.Name())
		}
		if strings.HasSuffix(e.Name(), sstExt) {
			ssts++
		}
	}
	if open := s.Stats().Tables; ssts != open {
		t.Errorf("%d .sst files on disk but %d tables open: orphaned inputs or forgotten outputs", ssts, open)
	}
}

// The main property: random puts, overwrites and deletes across many flushes,
// with compactions interleaved, always agree with a plain map. Before and after
// every reopen.
func TestCompactionAgreesWithModel(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, tiny())
	rng := rand.New(rand.NewPCG(1, 2))

	model := map[string]string{}
	var universe []string
	for i := 0; i < 64; i++ {
		universe = append(universe, fmt.Sprintf("key%03d", i))
	}

	for round := 0; round < 6; round++ {
		for i := 0; i < 300; i++ {
			k := universe[rng.IntN(len(universe))]
			if rng.IntN(5) == 0 {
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
		compact(t, s)
		checkModel(t, s, model, universe, fmt.Sprintf("round %d after compact", round))
		checkNoOrphans(t, s, dir)

		s.Close()
		s = mustOpen(t, dir, tiny())
		checkModel(t, s, model, universe, fmt.Sprintf("round %d after reopen", round))
	}
	s.Close()
}

// The LinkedIn post: "I deleted a key and it came back."
//
// The value lives in an old table, the tombstone in a newer one. A compaction
// that drops the tombstone while the old value still exists somewhere below
// it brings the key back from the dead.
func TestCompactionDoesNotResurrectDeletes(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, DefaultOptions())

	s.Put([]byte("ghost"), []byte("boo"))
	mustFlush(t, s) // table 1: the value

	for i := 0; i < 3; i++ {
		s.Put([]byte(fmt.Sprintf("filler%d", i)), []byte("x"))
		mustFlush(t, s) // tables 2-4: unrelated
	}

	s.Delete([]byte("ghost"))
	mustFlush(t, s) // table 5: the tombstone

	s.Put([]byte("later"), []byte("y"))
	mustFlush(t, s) // table 6: newer than the tombstone

	// Compact repeatedly; a multi-step strategy may only merge some tables
	// each time, which is exactly when tombstone handling goes wrong.
	for i := 0; i < 4; i++ {
		compact(t, s)
		if s.Has([]byte("ghost")) {
			t.Fatalf("compaction %d resurrected a deleted key", i+1)
		}
	}
	s.Close()

	s = mustOpen(t, dir, DefaultOptions())
	defer s.Close()
	if s.Has([]byte("ghost")) {
		t.Fatal("deleted key came back after reopen")
	}
	for _, k := range []string{"filler0", "filler1", "filler2", "later"} {
		if !s.Has([]byte(k)) {
			t.Fatalf("%s lost by compaction", k)
		}
	}
}

func TestCompactionReducesTableCount(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, DefaultOptions())
	defer s.Close()

	for i := 0; i < 6; i++ {
		s.Put([]byte(fmt.Sprintf("k%d", i)), []byte("v"))
		mustFlush(t, s)
	}
	before := s.Stats().Tables
	compact(t, s)
	if after := s.Stats().Tables; after >= before {
		t.Fatalf("tables %d -> %d: compaction did not merge anything", before, after)
	}
}

// Overwrite the same keys across many flushes. Before compaction every flush
// holds its own copy; afterwards the shadowed copies must be gone from disk.
func TestCompactionReclaimsShadowedVersions(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, DefaultOptions())
	defer s.Close()

	val := strings.Repeat("v", 1024)
	for flush := 0; flush < 10; flush++ {
		for k := 0; k < 20; k++ {
			s.Put([]byte(fmt.Sprintf("k%02d", k)), []byte(fmt.Sprintf("%d%s", flush, val)))
		}
		mustFlush(t, s)
	}
	before := s.Stats().SSTBytes
	compact(t, s)
	after := s.Stats().SSTBytes
	if after >= before {
		t.Fatalf("sstable bytes %d -> %d: shadowed versions were not reclaimed", before, after)
	}
	for k := 0; k < 20; k++ {
		got, err := s.Get([]byte(fmt.Sprintf("k%02d", k)))
		if err != nil || got[0] != '9' {
			t.Fatalf("k%02d: want the version from flush 9, got %.1q (err %v)", k, got, err)
		}
	}
}

// Deleting everything and compacting should reclaim (nearly) all of it.
// Tombstones themselves are the only thing allowed to linger, and only while
// something older could still need hiding.
func TestCompactionReclaimsDeletedKeys(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, DefaultOptions())
	defer s.Close()

	val := strings.Repeat("v", 1024)
	for i := 0; i < 50; i++ {
		s.Put([]byte(fmt.Sprintf("k%02d", i)), []byte(val))
	}
	mustFlush(t, s)
	full := s.Stats().SSTBytes
	for i := 0; i < 50; i++ {
		s.Delete([]byte(fmt.Sprintf("k%02d", i)))
	}
	mustFlush(t, s)

	for i := 0; i < 4; i++ {
		compact(t, s)
	}
	if s.Count() != 0 {
		t.Fatalf("Count = %d after deleting everything", s.Count())
	}
	if got := s.Stats().SSTBytes; got >= full {
		t.Fatalf("sstable bytes %d after deleting %d bytes of values: nothing reclaimed", got, full)
	}
}

func TestCompactionOnEmptyAndSingleTableStore(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, DefaultOptions())
	defer s.Close()

	compact(t, s) // nothing to do is not an error
	checkNoOrphans(t, s, dir)

	s.Put([]byte("only"), []byte("one"))
	mustFlush(t, s)
	compact(t, s)
	if got, err := s.Get([]byte("only")); err != nil || string(got) != "one" {
		t.Fatalf("single-table compaction lost data: %q, %v", got, err)
	}
	checkNoOrphans(t, s, dir)
}

// The memtable and log are not part of compaction. Unflushed writes must be
// untouched, and must still win over anything compaction produced.
func TestCompactionLeavesMemtableAlone(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, DefaultOptions())

	s.Put([]byte("k"), []byte("old"))
	mustFlush(t, s)
	s.Put([]byte("j"), []byte("x"))
	mustFlush(t, s)
	s.Put([]byte("k"), []byte("new")) // memtable only
	s.Delete([]byte("j"))             // memtable only

	compact(t, s)
	if got, _ := s.Get([]byte("k")); string(got) != "new" {
		t.Fatalf("k = %q, want the unflushed value", got)
	}
	if s.Has([]byte("j")) {
		t.Fatal("unflushed delete lost to compaction")
	}
	s.Close()

	s = mustOpen(t, dir, DefaultOptions())
	defer s.Close()
	if got, _ := s.Get([]byte("k")); string(got) != "new" {
		t.Fatalf("after reopen k = %q, want new", got)
	}
	if s.Has([]byte("j")) {
		t.Fatal("after reopen, unflushed delete was lost")
	}
}

// The store must be fully usable after compacting: new writes, new flushes,
// and new tables that sort as newer than compaction's output.
func TestStoreWorksAfterCompaction(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir, DefaultOptions())

	for i := 0; i < 4; i++ {
		s.Put([]byte("k"), []byte(fmt.Sprintf("v%d", i)))
		mustFlush(t, s)
	}
	compact(t, s)

	s.Put([]byte("k"), []byte("after"))
	mustFlush(t, s)
	if got, _ := s.Get([]byte("k")); string(got) != "after" {
		t.Fatalf("k = %q: a table flushed after compaction must be newer than its output", got)
	}
	s.Close()

	// Reopen orders tables from disk alone; the post-compaction flush must
	// still come out newest.
	s = mustOpen(t, dir, DefaultOptions())
	defer s.Close()
	if got, _ := s.Get([]byte("k")); string(got) != "after" {
		t.Fatalf("after reopen k = %q, want after", got)
	}
	checkNoOrphans(t, s, dir)
}

// The visualizer animates compaction from these events.
func TestCompactionEmitsEvents(t *testing.T) {
	bus := events.NewBus(1 << 12)
	opts := DefaultOptions()
	opts.Events = bus
	s := mustOpen(t, t.TempDir(), opts)
	defer s.Close()

	for i := 0; i < 4; i++ {
		s.Put([]byte(fmt.Sprintf("k%d", i)), []byte("v"))
		mustFlush(t, s)
	}
	drain(bus)
	compact(t, s)

	k := kinds(drain(bus))
	if k[events.CompactStart] == 0 || k[events.CompactEnd] == 0 {
		t.Fatalf("compaction emitted start=%d end=%d", k[events.CompactStart], k[events.CompactEnd])
	}
	if k[events.CompactStart] != k[events.CompactEnd] {
		t.Fatalf("unbalanced: %d starts, %d ends", k[events.CompactStart], k[events.CompactEnd])
	}
}
