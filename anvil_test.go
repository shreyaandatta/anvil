package anvil

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir, DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

// tiny returns options with a memtable small enough that ordinary test
// workloads trigger several real flushes.
func tiny() Options {
	return Options{Sync: true, MemtableSize: 512}
}

func TestPutGetDelete(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()

	if err := s.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("v")) {
		t.Errorf("got %q, want v", got)
	}

	if _, err := s.Get([]byte("missing")); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing key: got %v, want ErrNotFound", err)
	}

	if err := s.Delete([]byte("k")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get([]byte("k")); !errors.Is(err, ErrNotFound) {
		t.Errorf("after delete: got %v, want ErrNotFound", err)
	}
}

func TestOverwriteReturnsLatest(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()

	for i := 0; i < 10; i++ {
		if err := s.Put([]byte("k"), []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := s.Get([]byte("k"))
	if string(got) != "v9" {
		t.Errorf("got %q, want v9", got)
	}
	if n := s.Count(); n != 1 {
		t.Errorf("Count = %d, want 1", n)
	}
}

func TestFlushProducesTable(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for i := 0; i < 200; i++ {
		if err := s.Put([]byte(fmt.Sprintf("key%04d", i)), []byte("value")); err != nil {
			t.Fatal(err)
		}
	}

	st := s.Stats()
	if st.Tables == 0 {
		t.Fatal("200 writes with a 512-byte memtable produced no SSTables")
	}
	if st.Flushes == 0 {
		t.Error("Flushes = 0")
	}

	// Every key must still be readable, whichever side of a flush it landed on.
	for i := 0; i < 200; i++ {
		if _, err := s.Get([]byte(fmt.Sprintf("key%04d", i))); err != nil {
			t.Fatalf("key%04d after %d flushes: %v", i, st.Flushes, err)
		}
	}

	// And the tables must actually be on disk.
	ents, _ := os.ReadDir(dir)
	n := 0
	for _, e := range ents {
		if filepath.Ext(e.Name()) == sstExt {
			n++
		}
	}
	if n != st.Tables {
		t.Errorf("%d .sst files on disk, Stats says %d", n, st.Tables)
	}
}

// The bug every LSM implementation hits: delete a key, flush the tombstone into
// a new table, and the older table's value comes back because the read stopped
// looking too late — or the tombstone was dropped as "empty".
func TestDeletedKeyDoesNotResurrect(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}

	if err := s.Put([]byte("ghost"), []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := s.Flush(); err != nil { // "ghost" is now in table 0
		t.Fatal(err)
	}
	if err := s.Delete([]byte("ghost")); err != nil {
		t.Fatal(err)
	}
	if err := s.Flush(); err != nil { // the tombstone is now in table 1
		t.Fatal(err)
	}

	if s.Stats().Tables < 2 {
		t.Fatalf("expected two tables, got %d", s.Stats().Tables)
	}
	if _, err := s.Get([]byte("ghost")); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted key resurrected from an older table: %v", err)
	}
	for _, k := range s.Keys() {
		if k == "ghost" {
			t.Error("deleted key appears in Keys()")
		}
	}
	s.Close()

	// And it must stay dead across a reopen, where the tables are re-read from
	// disk and their order re-established from the filenames.
	s2, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, err := s2.Get([]byte("ghost")); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted key resurrected after reopen: %v", err)
	}
}

// Same precedence question, for overwrites rather than deletes: a value in a
// newer table must win over the same key in an older one.
func TestNewerTableWins(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for gen := 0; gen < 5; gen++ {
		if err := s.Put([]byte("k"), []byte(fmt.Sprintf("gen%d", gen))); err != nil {
			t.Fatal(err)
		}
		if err := s.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	if s.Stats().Tables != 5 {
		t.Fatalf("expected 5 tables, got %d", s.Stats().Tables)
	}
	got, err := s.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "gen4" {
		t.Errorf("got %q, want gen4 — an older table won", got)
	}
	if n := s.Count(); n != 1 {
		t.Errorf("Count = %d, want 1: the same key was counted once per table", n)
	}
}

func TestReopenAcrossTablesAndWAL(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{}
	for i := 0; i < 300; i++ {
		k := fmt.Sprintf("key%04d", i)
		v := fmt.Sprintf("value-%d", i*3)
		if err := s.Put([]byte(k), []byte(v)); err != nil {
			t.Fatal(err)
		}
		want[k] = v
	}
	for i := 0; i < 300; i += 7 {
		k := fmt.Sprintf("key%04d", i)
		if err := s.Delete([]byte(k)); err != nil {
			t.Fatal(err)
		}
		delete(want, k)
	}
	// Leave unflushed data in the memtable so recovery has to combine replayed
	// WAL records with the tables already on disk.
	if s.Stats().WALBytes == 0 {
		t.Fatal("no unflushed WAL data; this test needs both sources")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	if got := s2.Count(); got != len(want) {
		t.Errorf("after reopen: %d live keys, want %d", got, len(want))
	}
	for k, v := range want {
		got, err := s2.Get([]byte(k))
		if err != nil {
			t.Fatalf("Get(%q): %v", k, err)
		}
		if string(got) != v {
			t.Errorf("Get(%q) = %q, want %q", k, got, v)
		}
	}
	for i := 0; i < 300; i += 7 {
		k := fmt.Sprintf("key%04d", i)
		if s2.Has([]byte(k)) {
			t.Errorf("deleted key %q came back after reopen", k)
		}
	}
}

// A crash mid-append leaves a partial record at the tail of the WAL. Recovery
// must discard exactly that record and keep every whole one before it —
// checked at every possible truncation offset.
func TestTornWALRecovery(t *testing.T) {
	dir := t.TempDir()
	// No flushing, so the whole dataset lives in the WAL and every offset is
	// exercised against replay.
	s, err := Open(dir, Options{Sync: true, MemtableSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	const n = 20
	for i := 0; i < n; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%02d", i)), []byte(fmt.Sprintf("v%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	full, err := os.ReadFile(filepath.Join(dir, WALFile))
	if err != nil {
		t.Fatal(err)
	}

	for cut := 0; cut <= len(full); cut++ {
		scratch := t.TempDir()
		if err := os.WriteFile(filepath.Join(scratch, WALFile), full[:cut], 0o644); err != nil {
			t.Fatal(err)
		}
		s, err := Open(scratch, DefaultOptions())
		if err != nil {
			t.Fatalf("cut=%d: Open: %v", cut, err)
		}

		// Survivors must form an unbroken prefix — a gap would mean recovery
		// accepted a record it should have rejected.
		seen := 0
		for i := 0; i < n; i++ {
			if !s.Has([]byte(fmt.Sprintf("k%02d", i))) {
				break
			}
			seen++
		}
		for i := seen; i < n; i++ {
			if s.Has([]byte(fmt.Sprintf("k%02d", i))) {
				s.Close()
				t.Fatalf("cut=%d: k%02d present after k%02d missing: recovery left a gap", cut, i, seen)
			}
		}
		for i := 0; i < seen; i++ {
			got, err := s.Get([]byte(fmt.Sprintf("k%02d", i)))
			if err != nil {
				s.Close()
				t.Fatalf("cut=%d: Get(k%02d): %v", cut, i, err)
			}
			if want := fmt.Sprintf("v%02d", i); string(got) != want {
				s.Close()
				t.Fatalf("cut=%d: k%02d = %q, want %q", cut, i, got, want)
			}
		}
		s.Close()
	}
}

// A flush makes the SSTable durable before truncating the WAL. If the process
// dies in between, the data is in both places — and that must resolve to the
// right answer rather than a duplicate or a loss.
func TestCrashBetweenFlushAndTruncate(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Options{Sync: true, MemtableSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%02d", i)), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	walBefore, err := os.ReadFile(filepath.Join(dir, WALFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Simulate dying after the table was written but before the truncate: put
	// the old WAL contents back.
	if err := os.WriteFile(filepath.Join(dir, WALFile), walBefore, 0o644); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir, DefaultOptions())
	if err != nil {
		t.Fatalf("Open with duplicated data: %v", err)
	}
	defer s2.Close()

	if got := s2.Count(); got != 50 {
		t.Errorf("Count = %d, want 50: replayed WAL duplicated the flushed table", got)
	}
	for i := 0; i < 50; i++ {
		if _, err := s2.Get([]byte(fmt.Sprintf("k%02d", i))); err != nil {
			t.Errorf("k%02d lost: %v", i, err)
		}
	}
}

func TestKeysAreSortedAndDeduplicated(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for round := 0; round < 3; round++ {
		for i := 0; i < 50; i++ {
			if err := s.Put([]byte(fmt.Sprintf("key%03d", i)), []byte("v")); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Flush(); err != nil {
			t.Fatal(err)
		}
	}

	keys := s.Keys()
	if len(keys) != 50 {
		t.Errorf("Keys returned %d, want 50 distinct", len(keys))
	}
	if !sort.StringsAreSorted(keys) {
		t.Error("Keys is not sorted")
	}
	for i := 1; i < len(keys); i++ {
		if keys[i] == keys[i-1] {
			t.Fatalf("duplicate key %q", keys[i])
		}
	}
}

func TestBloomDoesNotHideLiveKeys(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const n = 2000
	for i := 0; i < n; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%06d", i)), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := s.Get([]byte(fmt.Sprintf("k%06d", i))); err != nil {
			t.Fatalf("k%06d went missing behind a bloom filter: %v", i, err)
		}
	}
}

func TestEmptyKeyRejected(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	if err := s.Put(nil, []byte("v")); err == nil {
		t.Error("Put accepted an empty key")
	}
	if err := s.Delete([]byte("")); err == nil {
		t.Error("Delete accepted an empty key")
	}
}

func TestClosedStoreRejectsOperations(t *testing.T) {
	s := open(t, t.TempDir())
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Put([]byte("k"), []byte("v")); !errors.Is(err, ErrClosed) {
		t.Errorf("Put after close: got %v, want ErrClosed", err)
	}
	if _, err := s.Get([]byte("k")); !errors.Is(err, ErrClosed) {
		t.Errorf("Get after close: got %v, want ErrClosed", err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("double Close: %v", err)
	}
}

func TestOpenEmptyDir(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "does-not-exist-yet"))
	defer s.Close()
	if s.Count() != 0 {
		t.Error("fresh store is not empty")
	}
}

func TestLargeValueSurvivesFlush(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), 1<<20)
	if err := s.Put([]byte("big"), big); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(dir, tiny())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.Get([]byte("big"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, big) {
		t.Errorf("large value corrupted: %d bytes, want %d", len(got), len(big))
	}
}

// Cross-check the whole store against a plain map after a long mixed workload
// that spans many flushes.
func TestAgreesWithMapAcrossFlushes(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Options{Sync: false, MemtableSize: 2048})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	oracle := map[string]string{}
	for i := 0; i < 5000; i++ {
		k := fmt.Sprintf("k%04d", i%600)
		if i%5 == 0 {
			if err := s.Delete([]byte(k)); err != nil {
				t.Fatal(err)
			}
			delete(oracle, k)
			continue
		}
		v := fmt.Sprintf("v%d", i)
		if err := s.Put([]byte(k), []byte(v)); err != nil {
			t.Fatal(err)
		}
		oracle[k] = v
	}

	if s.Stats().Tables < 3 {
		t.Fatalf("only %d tables; this test needs the read path to span several", s.Stats().Tables)
	}
	if got := s.Count(); got != len(oracle) {
		t.Errorf("Count = %d, oracle has %d", got, len(oracle))
	}
	for k, want := range oracle {
		got, err := s.Get([]byte(k))
		if err != nil {
			t.Fatalf("Get(%q): %v", k, err)
		}
		if string(got) != want {
			t.Fatalf("Get(%q) = %q, want %q", k, got, want)
		}
	}
	for i := 0; i < 600; i++ {
		k := fmt.Sprintf("k%04d", i)
		if _, ok := oracle[k]; !ok && s.Has([]byte(k)) {
			t.Fatalf("key %q should be deleted but is present", k)
		}
	}
}

func BenchmarkPutSync(b *testing.B) {
	s, _ := Open(b.TempDir(), Options{Sync: true})
	defer s.Close()
	val := bytes.Repeat([]byte("v"), 100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Put([]byte(fmt.Sprintf("key%d", i)), val)
	}
}

func BenchmarkPutNoSync(b *testing.B) {
	s, _ := Open(b.TempDir(), Options{Sync: false})
	defer s.Close()
	val := bytes.Repeat([]byte("v"), 100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Put([]byte(fmt.Sprintf("key%d", i)), val)
	}
}

func BenchmarkGetMemtable(b *testing.B) {
	s, _ := Open(b.TempDir(), Options{Sync: false})
	defer s.Close()
	const n = 10000
	for i := 0; i < n; i++ {
		s.Put([]byte(fmt.Sprintf("key%d", i)), []byte("value"))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Get([]byte(fmt.Sprintf("key%d", i%n)))
	}
}

// Reads that must fall through the memtable into several SSTables — the case
// Bloom filters exist to make cheap.
func BenchmarkGetAcrossTables(b *testing.B) {
	s, _ := Open(b.TempDir(), Options{Sync: false, MemtableSize: 64 << 10})
	defer s.Close()
	const n = 50000
	for i := 0; i < n; i++ {
		s.Put([]byte(fmt.Sprintf("key%08d", i)), []byte("value-payload"))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Get([]byte(fmt.Sprintf("key%08d", i%n)))
	}
}

func BenchmarkGetAbsent(b *testing.B) {
	s, _ := Open(b.TempDir(), Options{Sync: false, MemtableSize: 64 << 10})
	defer s.Close()
	for i := 0; i < 50000; i++ {
		s.Put([]byte(fmt.Sprintf("key%08d", i)), []byte("value-payload"))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Get([]byte(fmt.Sprintf("absent%08d", i)))
	}
}

// A crash partway through writing an SSTable leaves a partial file. The store
// must come up anyway: the partial table is debris, and everything it held is
// still in the write-ahead log.
//
// Regression test. Before SSTables were published by atomic rename, a kill
// during a flush left a half-written .sst that the store tried to open on every
// subsequent start — and it refused to come up at all, which turned one badly
// timed crash into permanent data loss.
func TestPartialSSTableDoesNotBrickTheStore(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Options{Sync: true, MemtableSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%02d", i)), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate dying mid-flush: a truncated table under the temp name the
	// writer uses, with the WAL still intact.
	junk := filepath.Join(dir, tableName(0)+".tmp")
	if err := os.WriteFile(junk, []byte("half a table, killed mid-write"), 0o644); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir, DefaultOptions())
	if err != nil {
		t.Fatalf("store refused to open after a crash mid-flush: %v", err)
	}
	defer s2.Close()

	if _, err := os.Stat(junk); !os.IsNotExist(err) {
		t.Error("recovery left the partial table on disk")
	}
	if got := s2.Count(); got != 50 {
		t.Errorf("Count = %d, want 50 — data was lost recovering from a partial flush", got)
	}
	for i := 0; i < 50; i++ {
		if _, err := s2.Get([]byte(fmt.Sprintf("k%02d", i))); err != nil {
			t.Errorf("k%02d lost: %v", i, err)
		}
	}
}

// A complete table must never be visible under its final name until it is
// fsynced, so no reader can observe a partial one.
func TestWriterPublishesAtomically(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, Options{Sync: true, MemtableSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 100; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%03d", i)), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}

	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Errorf("temp file %q survived a successful flush", e.Name())
		}
	}
}
