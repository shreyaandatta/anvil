// Package store implements Anvil's Tier 0 storage engine: an append-only log
// on disk with an in-memory index from key to file offset (the Bitcask model).
//
// The durability contract, stated so that it can be tested:
//
//	A Put or Delete that returns nil has been fsynced to the log and will
//	survive process death.
//
// That holds only when the store was opened with Sync: true. With Sync: false
// a write is durable when the OS decides it is, which is a legitimate mode to
// offer and a dishonest one to leave unstated.
//
// Known Tier 0 limits, all deliberate: the whole keyspace must fit in memory,
// the log grows without bound because nothing compacts it, and there is a
// single log file rather than a memtable/SSTable hierarchy. Tier 1 addresses
// the second and third.
package anvil

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/shreyaandatta/anvil/internal/record"
)

// DataFile is the name of the log inside the store directory.
const DataFile = "anvil.data"

var (
	// ErrNotFound means the key is not present.
	ErrNotFound = errors.New("anvil: key not found")
	// ErrClosed means the store has already been closed.
	ErrClosed = errors.New("anvil: store closed")
)

// Options configures a store.
type Options struct {
	// Sync fsyncs the log before every write returns. This is what makes the
	// durability contract in the package doc true. Turning it off makes writes
	// dramatically faster and the contract false.
	Sync bool
}

// DefaultOptions is durable by default. A store that loses acknowledged writes
// unless you opt in to safety has the default the wrong way round.
func DefaultOptions() Options {
	return Options{Sync: true}
}

// entry locates one live record in the log.
type entry struct {
	offset int64
	size   int32
}

// Store is an embedded key-value store.
type Store struct {
	mu   sync.RWMutex
	dir  string
	f    *os.File
	opts Options

	index map[string]entry
	off   int64  // offset at which the next record will be written
	seq   uint64 // monotonic sequence number of the last write
	dead  int64  // bytes belonging to superseded records, for future compaction

	closed bool
}

// Open opens or creates a store in dir, replaying the log to rebuild the index.
//
// If the process previously died mid-append, the trailing partial record is
// discarded and the file truncated to the last whole record. That is a normal
// recovery, not an error.
func Open(dir string, opts Options) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("anvil: create dir: %w", err)
	}

	path := filepath.Join(dir, DataFile)
	created := false
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		created = true
	}

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("anvil: open log: %w", err)
	}

	s := &Store{
		dir:   dir,
		f:     f,
		opts:  opts,
		index: make(map[string]entry),
	}

	// Creating a file is not durable until the *directory* is fsynced. Syncing
	// only the file leaves a store that can vanish entirely on power loss —
	// the most commonly missed step in hobby storage engines.
	if created {
		if err := syncDir(dir); err != nil {
			f.Close()
			return nil, err
		}
	}

	if err := s.replay(); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}

// replay rebuilds the index by scanning the log from the start, and truncates
// any torn tail left behind by a crash.
func (s *Store) replay() error {
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("anvil: seek: %w", err)
	}
	r := bufio.NewReaderSize(s.f, 1<<16)

	var off int64
	for {
		rec, n, err := record.Read(r)
		if err == io.EOF {
			break
		}
		if errors.Is(err, record.ErrTorn) || errors.Is(err, record.ErrBadOp) {
			// The tail is not trustworthy. Everything before this offset is.
			if truncErr := s.f.Truncate(off); truncErr != nil {
				return fmt.Errorf("anvil: truncate torn tail: %w", truncErr)
			}
			if syncErr := s.f.Sync(); syncErr != nil {
				return fmt.Errorf("anvil: sync after truncate: %w", syncErr)
			}
			break
		}
		if err != nil {
			return fmt.Errorf("anvil: replay at offset %d: %w", off, err)
		}

		key := string(rec.Key)
		if prev, ok := s.index[key]; ok {
			s.dead += int64(prev.size)
		}
		switch rec.Op {
		case record.OpPut:
			s.index[key] = entry{offset: off, size: int32(n)}
		case record.OpDelete:
			delete(s.index, key)
			s.dead += int64(n) // the tombstone is itself garbage once applied
		}

		if rec.Seq > s.seq {
			s.seq = rec.Seq
		}
		off += int64(n)
	}

	s.off = off
	return nil
}

// Put sets key to value.
func (s *Store) Put(key, value []byte) error {
	if len(key) == 0 {
		return errors.New("anvil: empty key")
	}
	return s.append(record.OpPut, key, value)
}

// Delete removes key. Deleting a key that is not present is not an error, but
// it still writes a tombstone — recovery has to learn about the delete too.
func (s *Store) Delete(key []byte) error {
	if len(key) == 0 {
		return errors.New("anvil: empty key")
	}
	return s.append(record.OpDelete, key, nil)
}

func (s *Store) append(op record.Op, key, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}

	s.seq++
	buf, err := record.Encode(record.Record{
		Seq:   s.seq,
		Op:    op,
		Key:   key,
		Value: value,
	})
	if err != nil {
		s.seq--
		return err
	}

	n, err := s.f.WriteAt(buf, s.off)
	if err != nil {
		// The write may have landed partially. Roll the offset back so the next
		// append overwrites the fragment; the checksum would reject it on
		// replay anyway, but leaving garbage in the middle of the log would
		// truncate everything after it.
		return fmt.Errorf("anvil: write: %w", err)
	}

	if s.opts.Sync {
		if err := s.f.Sync(); err != nil {
			return fmt.Errorf("anvil: sync: %w", err)
		}
	}

	k := string(key)
	if prev, ok := s.index[k]; ok {
		s.dead += int64(prev.size)
	}
	switch op {
	case record.OpPut:
		s.index[k] = entry{offset: s.off, size: int32(n)}
	case record.OpDelete:
		delete(s.index, k)
		s.dead += int64(n)
	}
	s.off += int64(n)
	return nil
}

// Get returns the value for key, or ErrNotFound.
//
// The returned slice is a copy and is safe for the caller to retain.
func (s *Store) Get(key []byte) ([]byte, error) {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, ErrClosed
	}
	e, ok := s.index[string(key)]
	f := s.f
	s.mu.RUnlock()

	if !ok {
		return nil, ErrNotFound
	}

	buf := make([]byte, e.size)
	if _, err := f.ReadAt(buf, e.offset); err != nil {
		return nil, fmt.Errorf("anvil: read at %d: %w", e.offset, err)
	}
	rec, err := record.Decode(buf)
	if err != nil {
		return nil, fmt.Errorf("anvil: decode at %d: %w", e.offset, err)
	}
	if rec.Op == record.OpDelete {
		return nil, ErrNotFound
	}
	return rec.Value, nil
}

// Has reports whether key is present, without reading the value off disk.
func (s *Store) Has(key []byte) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.index[string(key)]
	return ok
}

// Keys returns every live key. Order is unspecified — Tier 0 has no sorted
// structure, which is exactly what Tier 1's memtable exists to fix.
func (s *Store) Keys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([]string, 0, len(s.index))
	for k := range s.index {
		keys = append(keys, k)
	}
	return keys
}

// Stats describes the store's current shape.
type Stats struct {
	Keys      int
	LiveBytes int64
	DeadBytes int64
	LogBytes  int64
	Seq       uint64
}

// Stats returns a snapshot of the store's counters.
func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var live int64
	for _, e := range s.index {
		live += int64(e.size)
	}
	return Stats{
		Keys:      len(s.index),
		LiveBytes: live,
		DeadBytes: s.dead,
		LogBytes:  s.off,
		Seq:       s.seq,
	}
}

// Close syncs and closes the store.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if err := s.f.Sync(); err != nil {
		s.f.Close()
		return fmt.Errorf("anvil: sync on close: %w", err)
	}
	return s.f.Close()
}

// syncDir fsyncs a directory so that files created inside it are durable.
//
// On macOS, Go's File.Sync issues F_FULLFSYNC rather than plain fsync, so it
// really does push through the drive's write cache. On Linux, fsync alone is
// the correct call here.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("anvil: open dir for sync: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("anvil: sync dir: %w", err)
	}
	return nil
}
