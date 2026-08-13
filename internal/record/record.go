// Package record defines Anvil's on-disk record format and the encode/decode
// routines for it.
//
// Layout of one record:
//
//	+---------+---------+--------------------------------------------+
//	| crc32   | len     | body (len bytes)                           |
//	| 4 bytes | 4 bytes |                                            |
//	+---------+---------+--------------------------------------------+
//
//	body:
//	+---------+---------+---------+---------+-------+-------+
//	| seq     | op      | keylen  | vallen  | key   | value |
//	| 8 bytes | 1 byte  | 4 bytes | 4 bytes | ...   | ...   |
//	+---------+---------+---------+---------+-------+-------+
//
// The checksum covers the body only. It is not decoration: it is the sole
// mechanism by which recovery distinguishes a record that was fully written
// from one that was half-written when the process died. See ErrTorn.
package record

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// HeaderSize is the fixed prefix before the body: crc32 + len.
const HeaderSize = 8

// bodyHeaderSize is the fixed prefix inside the body: seq + op + keylen + vallen.
const bodyHeaderSize = 17

// MaxRecordSize caps how large a single record may be. Recovery reads a length
// straight off disk, and a corrupt length field would otherwise become an
// enormous allocation before the checksum ever gets a chance to reject it.
const MaxRecordSize = 64 << 20

// Op is the kind of mutation a record represents.
type Op uint8

const (
	// OpPut sets a key to a value.
	OpPut Op = 0
	// OpDelete is a tombstone. The key's value is not stored.
	OpDelete Op = 1
)

var (
	// ErrTorn means the record is incomplete — the file ended partway through
	// it, or its checksum did not match. Either way the tail is not
	// trustworthy and recovery should truncate here. This is the expected
	// outcome of a crash mid-append, not a bug.
	ErrTorn = errors.New("anvil: torn record")

	// ErrBadOp means the op byte was neither put nor delete.
	ErrBadOp = errors.New("anvil: unknown op")
)

// Record is one logical mutation.
type Record struct {
	Seq   uint64
	Op    Op
	Key   []byte
	Value []byte
}

// Size reports the encoded size of the record in bytes.
func (r Record) Size() int {
	return HeaderSize + bodyHeaderSize + len(r.Key) + len(r.Value)
}

// Encode serialises the record into a freshly allocated buffer.
func Encode(r Record) ([]byte, error) {
	if len(r.Key) == 0 {
		return nil, errors.New("anvil: empty key")
	}
	size := r.Size()
	if size > MaxRecordSize {
		return nil, fmt.Errorf("anvil: record of %d bytes exceeds max %d", size, MaxRecordSize)
	}

	buf := make([]byte, size)
	body := buf[HeaderSize:]

	binary.LittleEndian.PutUint64(body[0:8], r.Seq)
	body[8] = byte(r.Op)
	binary.LittleEndian.PutUint32(body[9:13], uint32(len(r.Key)))
	binary.LittleEndian.PutUint32(body[13:17], uint32(len(r.Value)))
	copy(body[bodyHeaderSize:], r.Key)
	copy(body[bodyHeaderSize+len(r.Key):], r.Value)

	binary.LittleEndian.PutUint32(buf[0:4], crc32.ChecksumIEEE(body))
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(body)))
	return buf, nil
}

// Decode parses a complete encoded record. buf must be exactly one record.
func Decode(buf []byte) (Record, error) {
	if len(buf) < HeaderSize+bodyHeaderSize {
		return Record{}, ErrTorn
	}
	want := binary.LittleEndian.Uint32(buf[0:4])
	bodyLen := binary.LittleEndian.Uint32(buf[4:8])
	if int(bodyLen) != len(buf)-HeaderSize {
		return Record{}, ErrTorn
	}
	body := buf[HeaderSize:]
	if crc32.ChecksumIEEE(body) != want {
		return Record{}, ErrTorn
	}
	return decodeBody(body)
}

func decodeBody(body []byte) (Record, error) {
	if len(body) < bodyHeaderSize {
		return Record{}, ErrTorn
	}
	keyLen := binary.LittleEndian.Uint32(body[9:13])
	valLen := binary.LittleEndian.Uint32(body[13:17])
	if int(bodyHeaderSize)+int(keyLen)+int(valLen) != len(body) {
		return Record{}, ErrTorn
	}

	op := Op(body[8])
	if op != OpPut && op != OpDelete {
		return Record{}, ErrBadOp
	}

	key := make([]byte, keyLen)
	copy(key, body[bodyHeaderSize:bodyHeaderSize+keyLen])

	var val []byte
	if valLen > 0 {
		val = make([]byte, valLen)
		copy(val, body[bodyHeaderSize+keyLen:])
	}

	return Record{
		Seq:   binary.LittleEndian.Uint64(body[0:8]),
		Op:    op,
		Key:   key,
		Value: val,
	}, nil
}

// Read consumes exactly one record from r and reports how many bytes it used.
//
// It distinguishes three endings, and the difference matters to recovery:
//
//   - io.EOF with n == 0: a clean end of file. Every record was whole.
//   - ErrTorn: the file ended partway through a record, or the checksum
//     failed. The process died mid-append. Truncate at this offset.
//   - any other error: real I/O trouble; do not truncate.
func Read(r io.Reader) (Record, int, error) {
	var hdr [HeaderSize]byte
	n, err := io.ReadFull(r, hdr[:])
	if err == io.EOF {
		return Record{}, 0, io.EOF
	}
	if err == io.ErrUnexpectedEOF {
		return Record{}, n, ErrTorn
	}
	if err != nil {
		return Record{}, n, err
	}

	want := binary.LittleEndian.Uint32(hdr[0:4])
	bodyLen := binary.LittleEndian.Uint32(hdr[4:8])
	if bodyLen < bodyHeaderSize || int(bodyLen) > MaxRecordSize {
		// A plausible-looking header made of garbage. Treat it as a torn tail
		// rather than trusting the length enough to allocate for it.
		return Record{}, HeaderSize, ErrTorn
	}

	body := make([]byte, bodyLen)
	bn, err := io.ReadFull(r, body)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return Record{}, HeaderSize + bn, ErrTorn
	}
	if err != nil {
		return Record{}, HeaderSize + bn, err
	}

	if crc32.ChecksumIEEE(body) != want {
		return Record{}, HeaderSize + bn, ErrTorn
	}

	rec, err := decodeBody(body)
	if err != nil {
		return Record{}, HeaderSize + bn, err
	}
	return rec, HeaderSize + bn, nil
}
