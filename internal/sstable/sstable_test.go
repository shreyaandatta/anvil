package sstable

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func build(t *testing.T, entries []Entry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.sst")
	w, err := NewWriter(path, len(entries))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := w.Add(e.Key, e.Value, e.Deleted); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func gen(n int) []Entry {
	out := make([]Entry, n)
	for i := range out {
		out[i] = Entry{
			Key:   []byte(fmt.Sprintf("key%06d", i)),
			Value: []byte(fmt.Sprintf("value-%d", i)),
		}
	}
	return out
}

func TestWriteReadRoundTrip(t *testing.T) {
	want := gen(5000)
	r, err := Open(build(t, want))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if r.Blocks() < 2 {
		t.Errorf("5000 entries produced %d blocks; expected several", r.Blocks())
	}

	for _, e := range want {
		val, deleted, found, err := r.Get(e.Key)
		if err != nil {
			t.Fatalf("Get(%q): %v", e.Key, err)
		}
		if !found {
			t.Fatalf("Get(%q): not found", e.Key)
		}
		if deleted {
			t.Errorf("Get(%q): reported deleted", e.Key)
		}
		if !bytes.Equal(val, e.Value) {
			t.Errorf("Get(%q) = %q, want %q", e.Key, val, e.Value)
		}
	}
}

func TestGetAbsentKeys(t *testing.T) {
	r, err := Open(build(t, gen(1000)))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Before the first key, after the last, and interleaved between them.
	for _, k := range []string{"aaa", "zzz", "key000500x", "key0005"} {
		_, _, found, err := r.Get([]byte(k))
		if err != nil {
			t.Fatalf("Get(%q): %v", k, err)
		}
		if found {
			t.Errorf("Get(%q) reported found", k)
		}
	}
}

// A tombstone must survive into the table and be readable as a tombstone. If it
// were dropped at write time, an older value in a lower level would resurface.
func TestTombstonesArePreserved(t *testing.T) {
	entries := []Entry{
		{Key: []byte("a"), Value: []byte("1")},
		{Key: []byte("b"), Deleted: true},
		{Key: []byte("c"), Value: []byte("3")},
	}
	r, err := Open(build(t, entries))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	val, deleted, found, err := r.Get([]byte("b"))
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("tombstone not found; it was dropped at write time")
	}
	if !deleted {
		t.Error("entry is not marked deleted")
	}
	if len(val) != 0 {
		t.Errorf("tombstone carries value %q", val)
	}
}

func TestOutOfOrderKeysRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.sst")
	w, err := NewWriter(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Abort()

	if err := w.Add([]byte("b"), []byte("1"), false); err != nil {
		t.Fatal(err)
	}
	if err := w.Add([]byte("a"), []byte("2"), false); err == nil {
		t.Error("writer accepted a descending key")
	}
	if err := w.Add([]byte("b"), []byte("3"), false); err == nil {
		t.Error("writer accepted a duplicate key")
	}
}

func TestScanReturnsEverythingInOrder(t *testing.T) {
	want := gen(2000)
	want[7].Deleted = true
	want[7].Value = nil

	r, err := Open(build(t, want))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	got, err := r.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("Scan returned %d entries, want %d", len(got), len(want))
	}
	for i := range got {
		if !bytes.Equal(got[i].Key, want[i].Key) {
			t.Fatalf("entry %d: key %q, want %q", i, got[i].Key, want[i].Key)
		}
		if got[i].Deleted != want[i].Deleted {
			t.Fatalf("entry %d (%q): deleted = %v", i, got[i].Key, got[i].Deleted)
		}
	}
	for i := 1; i < len(got); i++ {
		if bytes.Compare(got[i-1].Key, got[i].Key) >= 0 {
			t.Fatalf("out of order at %d", i)
		}
	}
}

func TestEmptyTable(t *testing.T) {
	r, err := Open(build(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if _, _, found, err := r.Get([]byte("anything")); err != nil || found {
		t.Errorf("empty table: found=%v err=%v", found, err)
	}
	got, err := r.Scan()
	if err != nil || len(got) != 0 {
		t.Errorf("empty table Scan: %d entries, err %v", len(got), err)
	}
}

// A flipped bit in a data block must be reported, not silently returned as
// whatever the bytes happen to decode to.
func TestCorruptBlockDetected(t *testing.T) {
	path := build(t, gen(2000))

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[64] ^= 0xff // inside the first data block
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	r, err := Open(path)
	if err != nil {
		// Acceptable: corruption inside a block the reader loads eagerly.
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open failed with %v, want ErrCorrupt", err)
		}
		return
	}
	defer r.Close()

	_, _, _, err = r.Get([]byte("key000000"))
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("Get on a corrupted block returned %v, want ErrCorrupt", err)
	}
}

func TestTruncatedFileRejected(t *testing.T) {
	path := build(t, gen(500))
	raw, _ := os.ReadFile(path)

	for _, cut := range []int{0, 10, footerSize - 1, len(raw) / 2, len(raw) - 1} {
		p := filepath.Join(t.TempDir(), "cut.sst")
		if err := os.WriteFile(p, raw[:cut], 0o644); err != nil {
			t.Fatal(err)
		}
		r, err := Open(p)
		if err == nil {
			r.Close()
			t.Errorf("Open accepted a file truncated to %d bytes", cut)
		}
	}
}

func TestBloomSkipsAbsentKeys(t *testing.T) {
	r, err := Open(build(t, gen(10000)))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Absent keys should overwhelmingly be rejected by the filter alone. This
	// asserts correctness, not the rate — the rate is the bloom package's job.
	for i := 0; i < 1000; i++ {
		_, _, found, err := r.Get([]byte(fmt.Sprintf("absent%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		if found {
			t.Fatalf("absent key %d reported found", i)
		}
	}
}

func TestLargeValues(t *testing.T) {
	// Values larger than a block must still round-trip: each becomes its own
	// oversized block rather than being split.
	entries := []Entry{
		{Key: []byte("big1"), Value: bytes.Repeat([]byte("x"), blockSize*3)},
		{Key: []byte("big2"), Value: bytes.Repeat([]byte("y"), blockSize*2)},
		{Key: []byte("small"), Value: []byte("z")},
	}
	r, err := Open(build(t, entries))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	for _, e := range entries {
		val, _, found, err := r.Get(e.Key)
		if err != nil || !found {
			t.Fatalf("Get(%q): found=%v err=%v", e.Key, found, err)
		}
		if !bytes.Equal(val, e.Value) {
			t.Errorf("Get(%q): %d bytes, want %d", e.Key, len(val), len(e.Value))
		}
	}
}

func TestBinaryKeys(t *testing.T) {
	entries := []Entry{
		{Key: []byte{0x00}, Value: []byte("a")},
		{Key: []byte{0x00, 0xff}, Value: []byte("b")},
		{Key: []byte{0x7f}, Value: []byte("c")},
		{Key: []byte{0xff, 0x00}, Value: []byte("d")},
	}
	r, err := Open(build(t, entries))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	for _, e := range entries {
		val, _, found, err := r.Get(e.Key)
		if err != nil || !found || !bytes.Equal(val, e.Value) {
			t.Errorf("binary key %x: found=%v val=%q err=%v", e.Key, found, val, err)
		}
	}
}

func TestAbortRemovesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aborted.sst")
	w, err := NewWriter(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	w.Add([]byte("k"), []byte("v"), false)
	w.Abort()

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("Abort left the file behind")
	}
}

func BenchmarkGet(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench.sst")
	w, _ := NewWriter(path, 100000)
	for i := 0; i < 100000; i++ {
		w.Add([]byte(fmt.Sprintf("key%08d", i)), []byte("value-payload-here"), false)
	}
	w.Close()

	r, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.Get([]byte(fmt.Sprintf("key%08d", i%100000)))
	}
}

func BenchmarkGetAbsent(b *testing.B) {
	path := filepath.Join(b.TempDir(), "bench.sst")
	w, _ := NewWriter(path, 100000)
	for i := 0; i < 100000; i++ {
		w.Add([]byte(fmt.Sprintf("key%08d", i)), []byte("value-payload-here"), false)
	}
	w.Close()

	r, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer r.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.Get([]byte(fmt.Sprintf("absent%08d", i)))
	}
}

func TestIteratorWalksAndSeeks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.sst")
	w, err := NewWriter(path, 2000)
	if err != nil {
		t.Fatal(err)
	}
	const n = 2000 // enough to span many blocks
	for i := 0; i < n; i++ {
		// Even keys only, so seeking to an odd key lands between entries.
		if err := w.Add([]byte(fmt.Sprintf("k%06d", i*2)), []byte(fmt.Sprintf("v%d", i)), i%7 == 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Blocks() < 4 {
		t.Fatalf("only %d blocks; the test needs several", r.Blocks())
	}

	it := r.Iter()
	i := 0
	for it.Next() {
		e := it.Entry()
		if want := fmt.Sprintf("k%06d", i*2); string(e.Key) != want {
			t.Fatalf("entry %d: key %q, want %q", i, e.Key, want)
		}
		if e.Deleted != (i%7 == 0) {
			t.Fatalf("entry %d: deleted = %v", i, e.Deleted)
		}
		i++
	}
	if it.Err() != nil || i != n {
		t.Fatalf("walked %d of %d entries, err %v", i, n, it.Err())
	}

	cases := []struct {
		seek, want string
		end        bool
	}{
		{"", "k000000", false},
		{"a", "k000000", false},       // before everything
		{"k000000", "k000000", false}, // exact, first
		{"k000001", "k000002", false}, // between two entries
		{"k001998", "k001998", false},
		{"k001999", "k002000", false},
		{"k003998", "k003998", false}, // exact, last
		{"k003999", "", true},         // past the end
		{"z", "", true},
	}
	for _, c := range cases {
		it.Seek([]byte(c.seek))
		ok := it.Next()
		if c.end {
			if ok {
				t.Errorf("Seek(%q): got %q, want end of table", c.seek, it.Entry().Key)
			}
			continue
		}
		if !ok || string(it.Entry().Key) != c.want {
			t.Errorf("Seek(%q): got %q (ok=%v), want %q", c.seek, it.Entry().Key, ok, c.want)
		}
	}
	// Every key, found by seeking straight to it.
	for i := 0; i < n; i += 37 {
		k := fmt.Sprintf("k%06d", i*2)
		it.Seek([]byte(k))
		if !it.Next() || string(it.Entry().Key) != k {
			t.Fatalf("Seek(%q) missed", k)
		}
	}
}
