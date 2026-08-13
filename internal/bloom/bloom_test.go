package bloom

import (
	"fmt"
	"testing"
)

// The only property that must never fail: a key that was added is always
// reported as maybe-present. A false negative would silently lose data.
func TestNoFalseNegatives(t *testing.T) {
	f := New(1000, 0.01)
	keys := make([][]byte, 1000)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("key-%d", i))
		f.Add(keys[i])
	}
	for i, k := range keys {
		if !f.MayContain(k) {
			t.Fatalf("false negative on key %d (%q)", i, k)
		}
	}
}

// False positives are allowed but must stay near the requested rate, or the
// filter is not buying the disk reads it claims to.
func TestFalsePositiveRateNearTarget(t *testing.T) {
	for _, target := range []float64{0.01, 0.05} {
		const n = 5000
		f := New(n, target)
		for i := 0; i < n; i++ {
			f.Add([]byte(fmt.Sprintf("present-%d", i)))
		}

		fp := 0
		const trials = 20000
		for i := 0; i < trials; i++ {
			if f.MayContain([]byte(fmt.Sprintf("absent-%d", i))) {
				fp++
			}
		}
		rate := float64(fp) / trials
		// Allow 3x headroom: the estimate is asymptotic and double hashing
		// perturbs it slightly.
		if rate > target*3 {
			t.Errorf("target %.3f: measured false-positive rate %.4f (%d/%d)", target, rate, fp, trials)
		}
		t.Logf("target %.3f -> measured %.4f, %d bytes for %d keys", target, rate, f.Bits(), n)
	}
}

func TestEmptyFilterHasNoMembers(t *testing.T) {
	f := New(100, 0.01)
	found := 0
	for i := 0; i < 1000; i++ {
		if f.MayContain([]byte(fmt.Sprintf("k%d", i))) {
			found++
		}
	}
	if found != 0 {
		t.Errorf("empty filter matched %d keys", found)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	f := New(500, 0.01)
	for i := 0; i < 500; i++ {
		f.Add([]byte(fmt.Sprintf("k%d", i)))
	}

	g, err := Decode(f.Encode())
	if err != nil {
		t.Fatal(err)
	}
	if g.k != f.k || g.Bits() != f.Bits() {
		t.Fatalf("shape differs after round trip: k %d/%d, bits %d/%d", g.k, f.k, g.Bits(), f.Bits())
	}
	for i := 0; i < 500; i++ {
		k := []byte(fmt.Sprintf("k%d", i))
		if !g.MayContain(k) {
			t.Fatalf("decoded filter lost key %q", k)
		}
	}
	// And it must agree with the original on absent keys too, not just present
	// ones — otherwise the bitset was reconstructed wrongly.
	for i := 0; i < 2000; i++ {
		k := []byte(fmt.Sprintf("absent%d", i))
		if f.MayContain(k) != g.MayContain(k) {
			t.Fatalf("filters disagree on %q", k)
		}
	}
}

func TestDecodeRejectsGarbage(t *testing.T) {
	if _, err := Decode([]byte{1, 2}); err == nil {
		t.Error("Decode accepted a short buffer")
	}
	if _, err := Decode([]byte{7, 99, 0, 0, 0, 1, 2}); err == nil {
		t.Error("Decode accepted a length mismatch")
	}
}

func TestDegenerateSizes(t *testing.T) {
	for _, n := range []int{0, 1, 2} {
		f := New(n, 0.01)
		f.Add([]byte("x"))
		if !f.MayContain([]byte("x")) {
			t.Errorf("n=%d: lost the only key", n)
		}
	}
}

func BenchmarkMayContain(b *testing.B) {
	f := New(10000, 0.01)
	for i := 0; i < 10000; i++ {
		f.Add([]byte(fmt.Sprintf("key%d", i)))
	}
	key := []byte("key5000")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f.MayContain(key)
	}
}
