package memtable

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"testing"
)

func TestPutGet(t *testing.T) {
	m := New()
	m.Put([]byte("b"), []byte("2"))
	m.Put([]byte("a"), []byte("1"))
	m.Put([]byte("c"), []byte("3"))

	for _, tc := range []struct{ k, v string }{{"a", "1"}, {"b", "2"}, {"c", "3"}} {
		val, deleted, found := m.Get([]byte(tc.k))
		if !found {
			t.Fatalf("key %q missing", tc.k)
		}
		if deleted {
			t.Errorf("key %q reported deleted", tc.k)
		}
		if string(val) != tc.v {
			t.Errorf("key %q = %q, want %q", tc.k, val, tc.v)
		}
	}

	if _, _, found := m.Get([]byte("zzz")); found {
		t.Error("absent key reported found")
	}
}

func TestOverwriteInPlace(t *testing.T) {
	m := New()
	m.Put([]byte("k"), []byte("first"))
	m.Put([]byte("k"), []byte("second"))

	if m.Len() != 1 {
		t.Errorf("Len = %d after overwrite, want 1", m.Len())
	}
	val, _, _ := m.Get([]byte("k"))
	if string(val) != "second" {
		t.Errorf("got %q, want second", val)
	}
}

// A tombstone must be a visible entry, not a removal. If Delete simply unlinked
// the node, a flush would omit it and an older value in an SSTable below would
// come back to life.
func TestDeleteLeavesTombstone(t *testing.T) {
	m := New()
	m.Put([]byte("k"), []byte("v"))
	m.Delete([]byte("k"))

	val, deleted, found := m.Get([]byte("k"))
	if !found {
		t.Fatal("deleted key is not found at all; the tombstone was lost")
	}
	if !deleted {
		t.Error("entry is not marked deleted")
	}
	if len(val) != 0 {
		t.Errorf("tombstone carries a value %q", val)
	}

	entries := m.Scan()
	if len(entries) != 1 || !entries[0].Deleted {
		t.Errorf("Scan did not surface the tombstone: %+v", entries)
	}
}

func TestDeleteKeyNeverWritten(t *testing.T) {
	m := New()
	m.Delete([]byte("ghost"))
	_, deleted, found := m.Get([]byte("ghost"))
	if !found || !deleted {
		t.Error("deleting an absent key must still leave a tombstone")
	}
}

// The property flushing depends on: Scan is always in ascending key order,
// whatever order the keys arrived in.
func TestScanIsSorted(t *testing.T) {
	m := New()
	rnd := rand.New(rand.NewSource(42))
	want := make([]string, 0, 500)
	for i := 0; i < 500; i++ {
		k := fmt.Sprintf("key%05d", rnd.Intn(100000))
		if _, _, found := m.Get([]byte(k)); !found {
			want = append(want, k)
		}
		m.Put([]byte(k), []byte("v"))
	}
	sort.Strings(want)

	got := m.Scan()
	if len(got) != len(want) {
		t.Fatalf("Scan returned %d entries, want %d distinct keys", len(got), len(want))
	}
	for i := range got {
		if string(got[i].Key) != want[i] {
			t.Fatalf("entry %d: got %q, want %q", i, got[i].Key, want[i])
		}
	}
	for i := 1; i < len(got); i++ {
		if bytes.Compare(got[i-1].Key, got[i].Key) >= 0 {
			t.Fatalf("out of order at %d: %q then %q", i, got[i-1].Key, got[i].Key)
		}
	}
}

// Cross-check every operation against a plain map: after the same random
// workload, both must agree about every key.
func TestAgreesWithMapUnderRandomWorkload(t *testing.T) {
	m := New()
	type state struct {
		val     string
		deleted bool
	}
	oracle := map[string]state{}

	rnd := rand.New(rand.NewSource(7))
	for i := 0; i < 20000; i++ {
		k := fmt.Sprintf("k%03d", rnd.Intn(400))
		if rnd.Intn(4) == 0 {
			m.Delete([]byte(k))
			oracle[k] = state{deleted: true}
			continue
		}
		v := fmt.Sprintf("v%d", i)
		m.Put([]byte(k), []byte(v))
		oracle[k] = state{val: v}
	}

	if m.Len() != len(oracle) {
		t.Errorf("Len = %d, oracle has %d keys", m.Len(), len(oracle))
	}
	for k, want := range oracle {
		val, deleted, found := m.Get([]byte(k))
		if !found {
			t.Fatalf("key %q missing", k)
		}
		if deleted != want.deleted {
			t.Fatalf("key %q: deleted = %v, want %v", k, deleted, want.deleted)
		}
		if !want.deleted && string(val) != want.val {
			t.Fatalf("key %q = %q, want %q", k, val, want.val)
		}
	}
}

func TestBytesTracksPayload(t *testing.T) {
	m := New()
	if m.Bytes() != 0 {
		t.Errorf("empty memtable reports %d bytes", m.Bytes())
	}
	m.Put([]byte("key"), []byte("value")) // 3 + 5
	if got := m.Bytes(); got != 8 {
		t.Errorf("Bytes = %d, want 8", got)
	}
	m.Put([]byte("key"), []byte("longer-value")) // 3 + 12
	if got := m.Bytes(); got != 15 {
		t.Errorf("Bytes = %d after overwrite, want 15", got)
	}
}

func TestBinaryKeys(t *testing.T) {
	m := New()
	keys := [][]byte{{0x00}, {0x00, 0x01}, {0xff}, {0x7f, 0x00}}
	for i, k := range keys {
		m.Put(k, []byte{byte(i)})
	}
	for i, k := range keys {
		v, _, found := m.Get(k)
		if !found || v[0] != byte(i) {
			t.Errorf("binary key %x round-tripped wrong", k)
		}
	}
	got := m.Scan()
	for i := 1; i < len(got); i++ {
		if bytes.Compare(got[i-1].Key, got[i].Key) >= 0 {
			t.Errorf("binary keys out of order: %x then %x", got[i-1].Key, got[i].Key)
		}
	}
}

// Values handed in must be copied, or a caller reusing its buffer silently
// rewrites data already stored.
func TestStoresCopies(t *testing.T) {
	m := New()
	key := []byte("mutable")
	val := []byte("original")
	m.Put(key, val)

	copy(key, "OVERWRT")
	copy(val, "OVERWRT")

	got, _, found := m.Get([]byte("mutable"))
	if !found {
		t.Fatal("key changed when the caller mutated its buffer")
	}
	if string(got) != "original" {
		t.Errorf("value = %q, want original", got)
	}
}

func BenchmarkPut(b *testing.B) {
	m := New()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Put([]byte(fmt.Sprintf("key%08d", i)), []byte("value"))
	}
}

func BenchmarkGet(b *testing.B) {
	m := New()
	const n = 100000
	for i := 0; i < n; i++ {
		m.Put([]byte(fmt.Sprintf("key%08d", i)), []byte("value"))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Get([]byte(fmt.Sprintf("key%08d", i%n)))
	}
}
