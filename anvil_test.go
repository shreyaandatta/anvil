package anvil

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		t.Errorf("got %q, want %q", got, "v")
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
	got, err := s.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v9" {
		t.Errorf("got %q, want v9", got)
	}
	if n := s.Stats().Keys; n != 1 {
		t.Errorf("Keys = %d, want 1", n)
	}
	if s.Stats().DeadBytes == 0 {
		t.Error("DeadBytes = 0 after 9 overwrites; superseded records were not counted")
	}
}

// The core Tier 0 promise: close the store, reopen it, and everything is still
// there — rebuilt purely by replaying the log.
func TestReopenRebuildsIndex(t *testing.T) {
	dir := t.TempDir()

	s := open(t, dir)
	want := map[string]string{}
	for i := 0; i < 100; i++ {
		k := fmt.Sprintf("key%03d", i)
		v := fmt.Sprintf("value-%d", i*7)
		if err := s.Put([]byte(k), []byte(v)); err != nil {
			t.Fatal(err)
		}
		want[k] = v
	}
	// Delete a few, so recovery has to apply tombstones too.
	for i := 0; i < 100; i += 10 {
		k := fmt.Sprintf("key%03d", i)
		if err := s.Delete([]byte(k)); err != nil {
			t.Fatal(err)
		}
		delete(want, k)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2 := open(t, dir)
	defer s2.Close()

	if got := s2.Stats().Keys; got != len(want) {
		t.Errorf("after reopen: %d keys, want %d", got, len(want))
	}
	for k, v := range want {
		got, err := s2.Get([]byte(k))
		if err != nil {
			t.Fatalf("Get(%q) after reopen: %v", k, err)
		}
		if string(got) != v {
			t.Errorf("Get(%q) = %q, want %q", k, got, v)
		}
	}
	for i := 0; i < 100; i += 10 {
		k := fmt.Sprintf("key%03d", i)
		if _, err := s2.Get([]byte(k)); !errors.Is(err, ErrNotFound) {
			t.Errorf("deleted key %q came back after reopen: %v", k, err)
		}
	}
}

// A crash mid-append leaves a partial record at the tail. Recovery must discard
// exactly that record and keep every whole one before it.
//
// This is simulated by truncating the log to every possible length and checking
// the invariant at each: the store opens, and the keys that survive are a
// prefix of the keys that were written.
func TestTornTailRecovery(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)

	const n = 20
	for i := 0; i < n; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%02d", i)), []byte(fmt.Sprintf("v%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, DataFile)
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	for cut := 0; cut <= len(full); cut++ {
		t.Run(fmt.Sprintf("cut=%d", cut), func(t *testing.T) {
			scratch := t.TempDir()
			p := filepath.Join(scratch, DataFile)
			if err := os.WriteFile(p, full[:cut], 0o644); err != nil {
				t.Fatal(err)
			}

			s, err := Open(scratch, DefaultOptions())
			if err != nil {
				t.Fatalf("Open on log truncated to %d bytes: %v", cut, err)
			}
			defer s.Close()

			// Whatever survived must be a prefix: if k(i) is present then every
			// k(j) for j < i is present too. A gap would mean recovery accepted
			// a record it should have rejected.
			seen := 0
			for i := 0; i < n; i++ {
				_, err := s.Get([]byte(fmt.Sprintf("k%02d", i)))
				if errors.Is(err, ErrNotFound) {
					break
				}
				if err != nil {
					t.Fatalf("Get(k%02d): %v", i, err)
				}
				seen++
			}
			for i := seen; i < n; i++ {
				if s.Has([]byte(fmt.Sprintf("k%02d", i))) {
					t.Fatalf("key k%02d present after k%02d was missing: recovery left a gap", i, seen)
				}
			}

			// Values must be correct, not merely present.
			for i := 0; i < seen; i++ {
				got, err := s.Get([]byte(fmt.Sprintf("k%02d", i)))
				if err != nil {
					t.Fatal(err)
				}
				if want := fmt.Sprintf("v%02d", i); string(got) != want {
					t.Errorf("k%02d = %q, want %q", i, got, want)
				}
			}
		})
	}
}

// After recovering from a torn tail, the store must be writable again — and the
// new record must not land after the garbage.
func TestWriteAfterTornTailRecovery(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	for i := 0; i < 5; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%d", i)), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	path := filepath.Join(dir, DataFile)
	full, _ := os.ReadFile(path)
	// Chop 3 bytes off the last record.
	if err := os.WriteFile(path, full[:len(full)-3], 0o644); err != nil {
		t.Fatal(err)
	}

	s2 := open(t, dir)
	if err := s2.Put([]byte("after"), []byte("recovery")); err != nil {
		t.Fatal(err)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}

	s3 := open(t, dir)
	defer s3.Close()
	got, err := s3.Get([]byte("after"))
	if err != nil {
		t.Fatalf("write after recovery did not survive reopen: %v", err)
	}
	if string(got) != "recovery" {
		t.Errorf("got %q, want %q", got, "recovery")
	}
	if s3.Has([]byte("k4")) {
		t.Error("k4 was torn and should not have survived")
	}
}

// Corruption in the middle of the log truncates from there — everything after a
// bad checksum is unreachable, which is the honest and safe reading.
func TestMidLogCorruptionTruncates(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	for i := 0; i < 10; i++ {
		if err := s.Put([]byte(fmt.Sprintf("k%d", i)), []byte("value")); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	path := filepath.Join(dir, DataFile)
	full, _ := os.ReadFile(path)
	mid := len(full) / 2
	full[mid] ^= 0xff
	if err := os.WriteFile(path, full, 0o644); err != nil {
		t.Fatal(err)
	}

	s2 := open(t, dir)
	defer s2.Close()
	if s2.Stats().Keys == 10 {
		t.Error("all 10 keys survived a corrupted log; the checksum was not enforced")
	}
	if s2.Stats().Keys == 0 {
		t.Error("no keys survived; records before the corruption should be intact")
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
	if s.Stats().Keys != 0 {
		t.Error("fresh store is not empty")
	}
}

func TestLargeValue(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	big := bytes.Repeat([]byte("x"), 1<<20)
	if err := s.Put([]byte("big"), big); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2 := open(t, dir)
	defer s2.Close()
	got, err := s2.Get([]byte("big"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, big) {
		t.Errorf("large value corrupted: got %d bytes, want %d", len(got), len(big))
	}
}

func BenchmarkPutSync(b *testing.B) {
	s, err := Open(b.TempDir(), Options{Sync: true})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	val := bytes.Repeat([]byte("v"), 100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Put([]byte(fmt.Sprintf("key%d", i)), val); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPutNoSync(b *testing.B) {
	s, err := Open(b.TempDir(), Options{Sync: false})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	val := bytes.Repeat([]byte("v"), 100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Put([]byte(fmt.Sprintf("key%d", i)), val); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGet(b *testing.B) {
	s, err := Open(b.TempDir(), Options{Sync: false})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	val := bytes.Repeat([]byte("v"), 100)
	const n = 10000
	for i := 0; i < n; i++ {
		if err := s.Put([]byte(fmt.Sprintf("key%d", i)), val); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Get([]byte(fmt.Sprintf("key%d", i%n))); err != nil {
			b.Fatal(err)
		}
	}
}
