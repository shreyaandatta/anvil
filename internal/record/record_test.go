package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	cases := []Record{
		{Seq: 1, Op: OpPut, Key: []byte("a"), Value: []byte("1")},
		{Seq: 2, Op: OpDelete, Key: []byte("a")},
		{Seq: 3, Op: OpPut, Key: []byte("key with spaces"), Value: bytes.Repeat([]byte("x"), 4096)},
		{Seq: 4, Op: OpPut, Key: []byte("empty-value"), Value: nil},
		{Seq: 5, Op: OpPut, Key: []byte("\x00\xff binary"), Value: []byte("\x00\x01\x02")},
	}

	for _, want := range cases {
		buf, err := Encode(want)
		if err != nil {
			t.Fatalf("Encode(%q): %v", want.Key, err)
		}
		if len(buf) != want.Size() {
			t.Errorf("Size() = %d, encoded %d bytes", want.Size(), len(buf))
		}

		got, err := Decode(buf)
		if err != nil {
			t.Fatalf("Decode(%q): %v", want.Key, err)
		}
		if got.Seq != want.Seq || got.Op != want.Op {
			t.Errorf("header mismatch: got seq=%d op=%d, want seq=%d op=%d", got.Seq, got.Op, want.Seq, want.Op)
		}
		if !bytes.Equal(got.Key, want.Key) {
			t.Errorf("key: got %q, want %q", got.Key, want.Key)
		}
		if !bytes.Equal(got.Value, want.Value) {
			t.Errorf("value for %q: got %d bytes, want %d", want.Key, len(got.Value), len(want.Value))
		}
	}
}

func TestEmptyKeyRejected(t *testing.T) {
	if _, err := Encode(Record{Seq: 1, Op: OpPut, Key: nil, Value: []byte("v")}); err == nil {
		t.Fatal("Encode accepted an empty key")
	}
}

// A record truncated at every possible length must be reported as torn, never
// silently decoded as something shorter. This is the property recovery depends
// on: a crash can cut the log at any byte offset, not just convenient ones.
func TestTruncationAtEveryOffsetIsTorn(t *testing.T) {
	full, err := Encode(Record{Seq: 7, Op: OpPut, Key: []byte("hello"), Value: []byte("world")})
	if err != nil {
		t.Fatal(err)
	}

	for cut := 0; cut < len(full); cut++ {
		_, _, err := Read(bytes.NewReader(full[:cut]))
		if cut == 0 {
			if err != io.EOF {
				t.Errorf("cut=0: got %v, want io.EOF", err)
			}
			continue
		}
		if !errors.Is(err, ErrTorn) {
			t.Errorf("cut=%d: got %v, want ErrTorn", cut, err)
		}
	}
}

// A single flipped bit anywhere in the body must fail the checksum.
func TestBitFlipDetected(t *testing.T) {
	full, err := Encode(Record{Seq: 9, Op: OpPut, Key: []byte("checksum"), Value: []byte("me")})
	if err != nil {
		t.Fatal(err)
	}

	for i := HeaderSize; i < len(full); i++ {
		corrupt := append([]byte(nil), full...)
		corrupt[i] ^= 0x01
		if _, err := Decode(corrupt); !errors.Is(err, ErrTorn) {
			t.Errorf("flipped byte %d: got %v, want ErrTorn", i, err)
		}
	}
}

// A corrupt length field must not become a huge allocation.
func TestAbsurdLengthRejected(t *testing.T) {
	var hdr [HeaderSize]byte
	binary.LittleEndian.PutUint32(hdr[0:4], 0xdeadbeef)
	binary.LittleEndian.PutUint32(hdr[4:8], 0xffffffff)

	if _, _, err := Read(bytes.NewReader(hdr[:])); !errors.Is(err, ErrTorn) {
		t.Fatalf("got %v, want ErrTorn", err)
	}
}

func TestUnknownOpRejected(t *testing.T) {
	full, err := Encode(Record{Seq: 1, Op: OpPut, Key: []byte("k"), Value: []byte("v")})
	if err != nil {
		t.Fatal(err)
	}
	// Rewrite the op byte to something invalid and repair the checksum, so the
	// record is well-formed but semantically wrong.
	body := full[HeaderSize:]
	body[8] = 42
	fixChecksum(full)

	if _, err := Decode(full); !errors.Is(err, ErrBadOp) {
		t.Fatalf("got %v, want ErrBadOp", err)
	}
}

func TestReadSequence(t *testing.T) {
	var buf bytes.Buffer
	for i := 1; i <= 3; i++ {
		enc, err := Encode(Record{Seq: uint64(i), Op: OpPut, Key: []byte{byte('a' + i)}, Value: []byte("v")})
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(enc)
	}

	r := bytes.NewReader(buf.Bytes())
	for i := 1; i <= 3; i++ {
		rec, n, err := Read(r)
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
		if rec.Seq != uint64(i) {
			t.Errorf("record %d: seq = %d", i, rec.Seq)
		}
		if n != rec.Size() {
			t.Errorf("record %d: consumed %d, size %d", i, n, rec.Size())
		}
	}
	if _, _, err := Read(r); err != io.EOF {
		t.Errorf("after last record: got %v, want io.EOF", err)
	}
}

func fixChecksum(full []byte) {
	body := full[HeaderSize:]
	binary.LittleEndian.PutUint32(full[0:4], crc32.ChecksumIEEE(body))
}
