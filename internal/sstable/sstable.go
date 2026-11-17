// Package sstable implements Anvil's on-disk sorted string table.
//
// An SSTable is written once, in ascending key order, and never modified. That
// immutability is what makes the rest of an LSM tree tractable: readers need no
// locks, a file is either complete or absent, and compaction is a pure function
// from old files to new ones.
//
// Layout:
//
//	[data block 0]        entries, sorted, ~4 KB each
//	[data block 1]
//	...
//	[bloom block]         one filter over every key in the file
//	[index block]         first key of each data block -> offset
//	[footer]              fixed 40 bytes, read first
//
// The footer is last and fixed-size so a reader can seek to end-40 and find
// everything else from there. Each block carries a trailing CRC32 over its
// payload; a block that fails it is reported rather than silently returning
// whatever the bytes happened to decode to.
package sstable

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"

	"github.com/shreyaandatta/anvil/internal/bloom"
	"github.com/shreyaandatta/anvil/internal/vfs"
)

const (
	// blockSize is the target size of a data block. Blocks are the unit of
	// read: finding one key means reading the whole block that could contain
	// it, so this trades read amplification against index size.
	blockSize = 4 << 10

	footerSize = 40
	magic      = uint64(0x414E56494C000001) // "ANVIL" + format version
)

// ErrCorrupt means a block failed its checksum or the file is not an SSTable.
var ErrCorrupt = errors.New("sstable: corrupt")

// Entry is one record in the table.
type Entry struct {
	Key     []byte
	Value   []byte
	Deleted bool
}

// ---------------------------------------------------------------- writer

// Writer builds an SSTable. Keys must be added in ascending order.
type Writer struct {
	fs   vfs.FS
	f    vfs.File
	path string
	tmp  string

	block   []byte // current data block under construction
	first   []byte // first key of the current block
	last    []byte // last key added, to enforce ordering
	offset  uint64 // file offset where the current block will start
	index   []indexEntry
	filter  *bloom.Filter
	count   int
	closed  bool
	aborted bool
}

type indexEntry struct {
	firstKey []byte
	offset   uint64
	length   uint32
}

// TmpSuffix is appended to the filename of a table that is still being written.
//
// A reader must never see a half-written SSTable, so the writer builds the file
// under this suffix and renames it into place only once it is complete and
// fsynced. rename is atomic on POSIX, which turns "the file might be partial"
// into "the file exists or it does not".
//
// The consequence for recovery: any file left with this suffix is debris from a
// crash and can be deleted. Whatever it held is still in the write-ahead log,
// because the log is only truncated after the rename.
const TmpSuffix = ".tmp"

// NewWriter creates an SSTable at path.
//
// expectedKeys sizes the Bloom filter. It comes from the memtable being
// flushed, which already knows exactly how many keys it holds.
func NewWriter(path string, expectedKeys int) (*Writer, error) {
	return NewWriterFS(vfs.OS, path, expectedKeys)
}

// NewWriterFS is NewWriter on a given filesystem.
func NewWriterFS(fsys vfs.FS, path string, expectedKeys int) (*Writer, error) {
	tmp := path + TmpSuffix
	f, err := fsys.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return nil, fmt.Errorf("sstable: create: %w", err)
	}
	return &Writer{
		fs:     fsys,
		f:      f,
		path:   path,
		tmp:    tmp,
		filter: bloom.New(expectedKeys, 0.01),
	}, nil
}

// Add appends one entry. Keys must arrive in ascending order and must not
// repeat — the memtable guarantees both, and violating them would produce a
// file whose binary search silently misses keys.
func (w *Writer) Add(key, value []byte, deleted bool) error {
	if w.last != nil && bytes.Compare(key, w.last) <= 0 {
		return fmt.Errorf("sstable: keys out of order: %q after %q", key, w.last)
	}
	w.last = append([]byte(nil), key...)

	if w.first == nil {
		w.first = append([]byte(nil), key...)
	}

	var hdr [9]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(key)))
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(value)))
	if deleted {
		hdr[8] = 1
	}
	w.block = append(w.block, hdr[:]...)
	w.block = append(w.block, key...)
	w.block = append(w.block, value...)

	w.filter.Add(key)
	w.count++

	if len(w.block) >= blockSize {
		return w.flushBlock()
	}
	return nil
}

func (w *Writer) flushBlock() error {
	if len(w.block) == 0 {
		return nil
	}
	payload := appendCRC(w.block)
	if _, err := w.f.WriteAt(payload, int64(w.offset)); err != nil {
		return fmt.Errorf("sstable: write block: %w", err)
	}
	w.index = append(w.index, indexEntry{
		firstKey: w.first,
		offset:   w.offset,
		length:   uint32(len(payload)),
	})
	w.offset += uint64(len(payload))
	w.block = w.block[:0]
	w.first = nil
	return nil
}

// Close writes the bloom filter, index and footer, fsyncs, and closes the file.
func (w *Writer) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true

	if err := w.flushBlock(); err != nil {
		return err
	}

	bloomOff := w.offset
	bloomBuf := appendCRC(w.filter.Encode())
	if _, err := w.f.WriteAt(bloomBuf, int64(bloomOff)); err != nil {
		return fmt.Errorf("sstable: write bloom: %w", err)
	}
	w.offset += uint64(len(bloomBuf))

	indexOff := w.offset
	indexBuf := appendCRC(w.encodeIndex())
	if _, err := w.f.WriteAt(indexBuf, int64(indexOff)); err != nil {
		return fmt.Errorf("sstable: write index: %w", err)
	}
	w.offset += uint64(len(indexBuf))

	var footer [footerSize]byte
	binary.LittleEndian.PutUint64(footer[0:8], bloomOff)
	binary.LittleEndian.PutUint64(footer[8:16], uint64(len(bloomBuf)))
	binary.LittleEndian.PutUint64(footer[16:24], indexOff)
	binary.LittleEndian.PutUint64(footer[24:32], uint64(len(indexBuf)))
	binary.LittleEndian.PutUint64(footer[32:40], magic)
	if _, err := w.f.WriteAt(footer[:], int64(w.offset)); err != nil {
		return fmt.Errorf("sstable: write footer: %w", err)
	}

	// The file must be durable before anything points at it. A manifest or a
	// truncated WAL referring to an SSTable that is still in the page cache is
	// how an LSM tree loses data that it believed was safely flushed.
	if err := w.f.Sync(); err != nil {
		return fmt.Errorf("sstable: sync: %w", err)
	}
	if err := w.f.Close(); err != nil {
		return fmt.Errorf("sstable: close: %w", err)
	}

	// Only now does the table become visible under its real name. Before this
	// line a crash leaves debris that recovery deletes; after it, a complete
	// table. There is no offset at which it leaves something in between.
	if err := w.fs.Rename(w.tmp, w.path); err != nil {
		return fmt.Errorf("sstable: publish: %w", err)
	}
	return nil
}

// Abort closes and removes a partially written table.
func (w *Writer) Abort() {
	if w.closed || w.aborted {
		return
	}
	w.aborted = true
	w.f.Close()
	w.fs.Remove(w.tmp)
}

// Count reports how many entries have been added.
func (w *Writer) Count() int { return w.count }

func (w *Writer) encodeIndex() []byte {
	buf := make([]byte, 4, 4+len(w.index)*32)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(w.index)))
	for _, e := range w.index {
		var hdr [4]byte
		binary.LittleEndian.PutUint32(hdr[:], uint32(len(e.firstKey)))
		buf = append(buf, hdr[:]...)
		buf = append(buf, e.firstKey...)

		var tail [12]byte
		binary.LittleEndian.PutUint64(tail[0:8], e.offset)
		binary.LittleEndian.PutUint32(tail[8:12], e.length)
		buf = append(buf, tail[:]...)
	}
	return buf
}

// ---------------------------------------------------------------- reader

// Reader reads an SSTable. It is safe for concurrent use.
type Reader struct {
	f      vfs.File
	index  []indexEntry
	filter *bloom.Filter
	path   string
}

// Open opens an SSTable, loading its index and Bloom filter into memory.
func Open(path string) (*Reader, error) { return OpenFS(vfs.OS, path) }

// OpenFS is Open on a given filesystem.
func OpenFS(fsys vfs.FS, path string) (*Reader, error) {
	f, err := fsys.OpenFile(path, os.O_RDONLY)
	if err != nil {
		return nil, fmt.Errorf("sstable: open: %w", err)
	}
	size, err := f.Size()
	if err != nil {
		f.Close()
		return nil, err
	}
	if size < footerSize {
		f.Close()
		return nil, fmt.Errorf("%w: file shorter than footer", ErrCorrupt)
	}

	var footer [footerSize]byte
	if _, err := f.ReadAt(footer[:], size-footerSize); err != nil {
		f.Close()
		return nil, fmt.Errorf("sstable: read footer: %w", err)
	}
	if binary.LittleEndian.Uint64(footer[32:40]) != magic {
		f.Close()
		return nil, fmt.Errorf("%w: bad magic", ErrCorrupt)
	}

	bloomOff := binary.LittleEndian.Uint64(footer[0:8])
	bloomLen := binary.LittleEndian.Uint64(footer[8:16])
	indexOff := binary.LittleEndian.Uint64(footer[16:24])
	indexLen := binary.LittleEndian.Uint64(footer[24:32])

	bloomBuf, err := readBlock(f, bloomOff, uint32(bloomLen))
	if err != nil {
		f.Close()
		return nil, err
	}
	filter, err := bloom.Decode(bloomBuf)
	if err != nil {
		f.Close()
		return nil, err
	}

	indexBuf, err := readBlock(f, indexOff, uint32(indexLen))
	if err != nil {
		f.Close()
		return nil, err
	}
	index, err := decodeIndex(indexBuf)
	if err != nil {
		f.Close()
		return nil, err
	}

	return &Reader{f: f, index: index, filter: filter, path: path}, nil
}

// Get looks up key.
//
// found reports whether this table knows about the key; deleted reports whether
// what it knows is a tombstone. A caller walking several tables newest-first
// must stop at the first found, tombstone or not.
func (r *Reader) Get(key []byte) (value []byte, deleted, found bool, err error) {
	if !r.filter.MayContain(key) {
		return nil, false, false, nil
	}
	if len(r.index) == 0 {
		return nil, false, false, nil
	}

	// Rightmost block whose first key is <= the key we want.
	i := sort.Search(len(r.index), func(i int) bool {
		return bytes.Compare(r.index[i].firstKey, key) > 0
	}) - 1
	if i < 0 {
		return nil, false, false, nil
	}

	buf, err := readBlock(r.f, r.index[i].offset, r.index[i].length)
	if err != nil {
		return nil, false, false, err
	}
	for off := 0; off+9 <= len(buf); {
		keyLen := int(binary.LittleEndian.Uint32(buf[off : off+4]))
		valLen := int(binary.LittleEndian.Uint32(buf[off+4 : off+8]))
		del := buf[off+8] == 1
		off += 9
		if off+keyLen+valLen > len(buf) {
			return nil, false, false, fmt.Errorf("%w: block entry overruns block", ErrCorrupt)
		}
		k := buf[off : off+keyLen]
		switch bytes.Compare(k, key) {
		case 0:
			v := append([]byte(nil), buf[off+keyLen:off+keyLen+valLen]...)
			return v, del, true, nil
		case 1:
			// Entries are sorted, so we have passed where it would be.
			return nil, false, false, nil
		}
		off += keyLen + valLen
	}
	return nil, false, false, nil
}

// Scan returns every entry in key order. Used by tests and, later, compaction.
func (r *Reader) Scan() ([]Entry, error) {
	var out []Entry
	for _, ie := range r.index {
		buf, err := readBlock(r.f, ie.offset, ie.length)
		if err != nil {
			return nil, err
		}
		for off := 0; off+9 <= len(buf); {
			keyLen := int(binary.LittleEndian.Uint32(buf[off : off+4]))
			valLen := int(binary.LittleEndian.Uint32(buf[off+4 : off+8]))
			del := buf[off+8] == 1
			off += 9
			if off+keyLen+valLen > len(buf) {
				return nil, fmt.Errorf("%w: block entry overruns block", ErrCorrupt)
			}
			out = append(out, Entry{
				Key:     append([]byte(nil), buf[off:off+keyLen]...),
				Value:   append([]byte(nil), buf[off+keyLen:off+keyLen+valLen]...),
				Deleted: del,
			})
			off += keyLen + valLen
		}
	}
	return out, nil
}

// MayContain asks the table's Bloom filter about key. False is certain: the
// table does not hold it. True only means it might.
func (r *Reader) MayContain(key []byte) bool { return r.filter.MayContain(key) }

// Blocks reports how many data blocks the table has.
func (r *Reader) Blocks() int { return len(r.index) }

// Path returns the file the table was opened from.
func (r *Reader) Path() string { return r.path }

// Close releases the file handle.
func (r *Reader) Close() error { return r.f.Close() }

// ---------------------------------------------------------------- helpers

func appendCRC(payload []byte) []byte {
	out := make([]byte, len(payload)+4)
	copy(out, payload)
	binary.LittleEndian.PutUint32(out[len(payload):], crc32.ChecksumIEEE(payload))
	return out
}

func readBlock(f io.ReaderAt, offset uint64, length uint32) ([]byte, error) {
	if length < 4 {
		return nil, fmt.Errorf("%w: block shorter than its checksum", ErrCorrupt)
	}
	buf := make([]byte, length)
	if _, err := f.ReadAt(buf, int64(offset)); err != nil {
		return nil, fmt.Errorf("sstable: read block at %d: %w", offset, err)
	}
	payload := buf[:len(buf)-4]
	want := binary.LittleEndian.Uint32(buf[len(buf)-4:])
	if crc32.ChecksumIEEE(payload) != want {
		return nil, fmt.Errorf("%w: block at %d failed checksum", ErrCorrupt, offset)
	}
	return payload, nil
}

func decodeIndex(buf []byte) ([]indexEntry, error) {
	if len(buf) < 4 {
		return nil, fmt.Errorf("%w: short index", ErrCorrupt)
	}
	n := int(binary.LittleEndian.Uint32(buf[0:4]))
	off := 4
	out := make([]indexEntry, 0, n)
	for i := 0; i < n; i++ {
		if off+4 > len(buf) {
			return nil, fmt.Errorf("%w: index truncated", ErrCorrupt)
		}
		keyLen := int(binary.LittleEndian.Uint32(buf[off : off+4]))
		off += 4
		if off+keyLen+12 > len(buf) {
			return nil, fmt.Errorf("%w: index entry truncated", ErrCorrupt)
		}
		key := append([]byte(nil), buf[off:off+keyLen]...)
		off += keyLen
		out = append(out, indexEntry{
			firstKey: key,
			offset:   binary.LittleEndian.Uint64(buf[off : off+8]),
			length:   binary.LittleEndian.Uint32(buf[off+8 : off+12]),
		})
		off += 12
	}
	return out, nil
}

// ---------------------------------------------------------------- iterator

// Iterator walks a table in key order, one data block in memory at a time.
//
// Scan loads a whole table at once, which is fine for a test and wrong for a
// range read over a large store. The iterator reads a block only when it steps
// into it.
type Iterator struct {
	r     *Reader
	block int // index of the block held in buf
	buf   []byte
	off   int
	cur   Entry
	err   error
}

// Iter returns an iterator positioned before the first entry.
func (r *Reader) Iter() *Iterator { return &Iterator{r: r, block: -1} }

// Seek positions the iterator so that the next call to Next yields the first
// entry whose key is >= key. A nil key means the start of the table.
func (it *Iterator) Seek(key []byte) {
	it.buf, it.off, it.err = nil, 0, nil
	if len(key) == 0 || len(it.r.index) == 0 {
		it.block = -1
		return
	}
	// Rightmost block whose first key is <= key; the answer cannot start
	// earlier than that. If every block starts after key, begin at the top.
	i := sort.Search(len(it.r.index), func(i int) bool {
		return bytes.Compare(it.r.index[i].firstKey, key) > 0
	}) - 1
	if i < 0 {
		it.block = -1
		return
	}
	if !it.load(i) {
		return
	}
	// Step past the entries below key inside that block.
	for it.off < len(it.buf) {
		save := it.off
		e, ok := it.decode()
		if !ok {
			return
		}
		if bytes.Compare(e.Key, key) >= 0 {
			it.off = save
			return
		}
	}
}

func (it *Iterator) load(i int) bool {
	ie := it.r.index[i]
	buf, err := readBlock(it.r.f, ie.offset, ie.length)
	if err != nil {
		it.err = err
		return false
	}
	it.block, it.buf, it.off = i, buf, 0
	return true
}

func (it *Iterator) decode() (Entry, bool) {
	buf := it.buf
	if it.off+9 > len(buf) {
		it.err = fmt.Errorf("%w: block entry header overruns block", ErrCorrupt)
		return Entry{}, false
	}
	keyLen := int(binary.LittleEndian.Uint32(buf[it.off : it.off+4]))
	valLen := int(binary.LittleEndian.Uint32(buf[it.off+4 : it.off+8]))
	del := buf[it.off+8] == 1
	off := it.off + 9
	if off+keyLen+valLen > len(buf) {
		it.err = fmt.Errorf("%w: block entry overruns block", ErrCorrupt)
		return Entry{}, false
	}
	it.off = off + keyLen + valLen
	return Entry{Key: buf[off : off+keyLen], Value: buf[off+keyLen : off+keyLen+valLen], Deleted: del}, true
}

// Next advances to the next entry and reports whether there is one. It returns
// false at the end of the table and on error; Err tells the two apart.
func (it *Iterator) Next() bool {
	if it.err != nil {
		return false
	}
	for it.buf == nil || it.off >= len(it.buf) {
		next := it.block + 1
		if next >= len(it.r.index) {
			return false
		}
		if !it.load(next) {
			return false
		}
	}
	e, ok := it.decode()
	if !ok {
		return false
	}
	it.cur = e
	return true
}

// Entry returns the current entry. Its slices point into the block buffer and
// are valid only until the next call to Next or Seek; copy them to keep them.
func (it *Iterator) Entry() Entry { return it.cur }

// Err returns the first error the iterator hit, if any.
func (it *Iterator) Err() error { return it.err }

// FirstKey returns the smallest key in the table, or nil if it is empty.
func (r *Reader) FirstKey() []byte {
	if len(r.index) == 0 {
		return nil
	}
	return r.index[0].firstKey
}
