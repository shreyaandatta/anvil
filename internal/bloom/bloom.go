// Package bloom implements the Bloom filter Anvil puts in front of every
// SSTable.
//
// The point is to turn most misses into zero disk reads. A read that has to
// consult four SSTables would otherwise cost four seeks to discover the key is
// in none of them; with a filter per table it usually costs none.
//
// False positives cost an unnecessary read and are fine. False negatives would
// silently lose data and are impossible here by construction: every key that
// was added sets its bits, and those bits are never cleared.
package bloom

import (
	"encoding/binary"
	"errors"
	"math"
)

// Filter is an immutable-once-built Bloom filter.
type Filter struct {
	bits []byte
	k    uint8 // number of hash probes per key
}

// New sizes a filter for n keys at approximately the given false-positive rate.
//
// Both are approximate on purpose: the optimum is a smooth curve and rounding
// to whole bits and whole probes costs almost nothing.
func New(n int, fpRate float64) *Filter {
	if n < 1 {
		n = 1
	}
	if fpRate <= 0 || fpRate >= 1 {
		fpRate = 0.01
	}

	// m = -n·ln(p) / (ln2)²  bits;  k = (m/n)·ln2 probes.
	m := int(math.Ceil(-float64(n) * math.Log(fpRate) / (math.Ln2 * math.Ln2)))
	k := int(math.Round(float64(m) / float64(n) * math.Ln2))
	if k < 1 {
		k = 1
	}
	if k > 30 {
		k = 30
	}

	return &Filter{
		bits: make([]byte, (m+7)/8),
		k:    uint8(k),
	}
}

// Add records key in the filter.
func (f *Filter) Add(key []byte) {
	h, delta := probes(key)
	nbits := uint32(len(f.bits) * 8)
	for i := uint8(0); i < f.k; i++ {
		pos := h % nbits
		f.bits[pos/8] |= 1 << (pos % 8)
		h += delta
	}
}

// MayContain reports whether key might be present.
//
// False means definitely absent — that is the useful direction, and it is the
// one this whole package exists to provide.
func (f *Filter) MayContain(key []byte) bool {
	if len(f.bits) == 0 {
		return true
	}
	h, delta := probes(key)
	nbits := uint32(len(f.bits) * 8)
	for i := uint8(0); i < f.k; i++ {
		pos := h % nbits
		if f.bits[pos/8]&(1<<(pos%8)) == 0 {
			return false
		}
		h += delta
	}
	return true
}

// probes derives the two values used for double hashing.
//
// Rather than run k independent hash functions, the i'th probe is h + i·delta
// (the Kirsch-Mitzenmacher trick, and what LevelDB does). One hash, k cheap
// derivations, and the false-positive rate is asymptotically unchanged.
func probes(key []byte) (h, delta uint32) {
	h = fnv1a(key)
	delta = h>>17 | h<<15 // rotate right 17, so the probes decorrelate
	return h, delta
}

func fnv1a(data []byte) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	for _, b := range data {
		h ^= uint32(b)
		h *= prime32
	}
	return h
}

// Encode serialises the filter: k, then the bitset.
func (f *Filter) Encode() []byte {
	out := make([]byte, 5+len(f.bits))
	out[0] = f.k
	binary.LittleEndian.PutUint32(out[1:5], uint32(len(f.bits)))
	copy(out[5:], f.bits)
	return out
}

// Decode parses a filter produced by Encode.
func Decode(buf []byte) (*Filter, error) {
	if len(buf) < 5 {
		return nil, errors.New("bloom: short buffer")
	}
	n := binary.LittleEndian.Uint32(buf[1:5])
	if int(n) != len(buf)-5 {
		return nil, errors.New("bloom: length mismatch")
	}
	bits := make([]byte, n)
	copy(bits, buf[5:])
	return &Filter{bits: bits, k: buf[0]}, nil
}

// Bits reports the size of the bitset in bytes.
func (f *Filter) Bits() int { return len(f.bits) }
