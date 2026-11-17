// Package anvil implements an embedded LSM-tree key-value store.
//
// The durability contract, stated so that it can be tested:
//
//	A Put or Delete that returns nil has been fsynced to the write-ahead log
//	and will survive process death.
//
// That holds when the store is opened with Sync: true, which is the default.
// With Sync: false a write is durable when the OS decides it is, which is a
// legitimate mode to offer and a dishonest one to leave unstated.
//
// # Shape
//
// Writes go to the write-ahead log and then into a sorted in-memory memtable.
// When the memtable passes its size threshold it is written out as an SSTable —
// sorted, immutable, with its own Bloom filter — and the log is truncated.
// Reads consult the memtable first, then each SSTable newest to oldest, and
// stop at the first table that knows the key.
//
// # Ordering, which is the whole game
//
// A flush must make the SSTable durable *before* the log is truncated. Do it the
// other way round and a crash in between loses everything the log was holding.
// Doing it in this order can leave the same data in both places after a crash,
// which is harmless: replay puts it in the memtable, and the memtable wins.
//
// Anvil prefers a recoverable duplicate to an unrecoverable gap, every time.
package anvil

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/shreyaandatta/anvil/events"
	"github.com/shreyaandatta/anvil/internal/memtable"
	"github.com/shreyaandatta/anvil/internal/record"
	"github.com/shreyaandatta/anvil/internal/sstable"
	"github.com/shreyaandatta/anvil/internal/vfs"
)

// WALFile is the name of the write-ahead log inside the store directory.
const WALFile = "anvil.wal"

const sstExt = ".sst"

var (
	// ErrNotFound means the key is not present.
	ErrNotFound = errors.New("anvil: key not found")
	// ErrClosed means the store has already been closed.
	ErrClosed = errors.New("anvil: store closed")
)

// Options configures a store.
type Options struct {
	// Sync fsyncs the log before every write returns. This is what makes the
	// durability contract in the package doc true.
	Sync bool

	// MemtableSize is the threshold in bytes of key and value payload at which
	// the memtable is flushed to an SSTable. Zero means the default.
	MemtableSize int64

	// Events, if set, receives instrumentation events for the visualizer. Emit
	// never blocks: when the bus is full, events are dropped and counted, so a
	// slow or absent viewer cannot slow down a write. Nil disables it.
	Events *events.Bus

	// FS is the filesystem the store lives on. Nil means the real one. The
	// power-loss suite passes a filesystem that drops whatever was not fsynced.
	FS vfs.FS
}

// DefaultMemtableSize is the flush threshold when none is given.
const DefaultMemtableSize = 4 << 20

// DefaultOptions is durable by default. A store that loses acknowledged writes
// unless you opt in to safety has the default the wrong way round.
func DefaultOptions() Options {
	return Options{Sync: true, MemtableSize: DefaultMemtableSize}
}

// Store is an embedded LSM key-value store.
type Store struct {
	mu   sync.RWMutex
	dir  string
	opts Options

	fs     vfs.FS
	wal    vfs.File
	walOff int64

	mem *memtable.Table

	// tables holds the SSTables newest first, which is also the order a read
	// must consult them in.
	tables []*sstable.Reader
	nextID uint64

	seq     uint64
	flushes int
	closed  bool

	// Bytes written this session, for measuring write amplification.
	loggedBytes int64 // appended to the write-ahead log
	tableBytes  int64 // written into SSTables

	ev *events.Bus

	// infoMu guards info, the cache behind Tables. Tables are immutable, so a
	// description computed once stays true for as long as the file exists.
	infoMu sync.Mutex
	info   map[string]TableInfo
}

// Open opens or creates a store in dir.
//
// It loads every SSTable it finds, then replays the write-ahead log into a fresh
// memtable. If the process previously died mid-append, the trailing partial
// record is discarded and the log truncated to the last whole record — a normal
// recovery, not an error.
func Open(dir string, opts Options) (*Store, error) {
	if opts.MemtableSize <= 0 {
		opts.MemtableSize = DefaultMemtableSize
	}
	fsys := opts.FS
	if fsys == nil {
		fsys = vfs.OS
	}
	if err := fsys.MkdirAll(dir); err != nil {
		return nil, fmt.Errorf("anvil: create dir: %w", err)
	}

	s := &Store{
		dir:  dir,
		fs:   fsys,
		opts: opts,
		mem:  memtable.New(),
		ev:   opts.Events,
	}

	if err := s.openTables(); err != nil {
		return nil, err
	}

	path := filepath.Join(dir, WALFile)
	created := false
	if _, err := fsys.Stat(path); errors.Is(err, os.ErrNotExist) {
		created = true
	}
	f, err := fsys.OpenFile(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		s.closeTables()
		return nil, fmt.Errorf("anvil: open wal: %w", err)
	}
	s.wal = f

	// Creating a file is not durable until the directory is fsynced. Syncing
	// only the file leaves a store that can vanish entirely on power loss.
	if created {
		if err := s.syncDir(); err != nil {
			f.Close()
			s.closeTables()
			return nil, err
		}
	}

	if err := s.replayWAL(); err != nil {
		f.Close()
		s.closeTables()
		return nil, err
	}
	return s, nil
}

// openTables finds every SSTable in the directory and opens it. Filenames are
// zero-padded ids, so sorting them descending puts the newest first — which is
// the order reads must walk them in.
func (s *Store) openTables() error {
	names, err := s.fs.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("anvil: read dir: %w", err)
	}

	var ids []uint64
	for _, name := range names {
		// Debris from a crash partway through a flush. Whatever it held is
		// still in the write-ahead log — the log is truncated only after the
		// table is renamed into place — so deleting it loses nothing.
		//
		// Leaving it would be worse than untidy: the store would try to open a
		// half-written table on every start and refuse to come up at all.
		if strings.HasSuffix(name, sstExt+sstable.TmpSuffix) {
			s.fs.Remove(filepath.Join(s.dir, name))
			continue
		}
		if !strings.HasSuffix(name, sstExt) {
			continue
		}
		id, err := strconv.ParseUint(strings.TrimSuffix(name, sstExt), 10, 64)
		if err != nil {
			continue // not one of ours
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })

	for _, id := range ids {
		r, err := sstable.OpenFS(s.fs, filepath.Join(s.dir, tableName(id)))
		if err != nil {
			s.closeTables()
			return fmt.Errorf("anvil: open table %d: %w", id, err)
		}
		s.tables = append(s.tables, r)
		if id >= s.nextID {
			s.nextID = id + 1
		}
	}
	return nil
}

func tableName(id uint64) string { return fmt.Sprintf("%06d%s", id, sstExt) }

// replayWAL rebuilds the memtable and truncates any torn tail.
func (s *Store) replayWAL() error {
	size, err := s.wal.Size()
	if err != nil {
		return fmt.Errorf("anvil: size of wal: %w", err)
	}
	r := bufio.NewReaderSize(io.NewSectionReader(s.wal, 0, size), 1<<16)

	var off int64
	var replayed int
	for {
		rec, n, err := record.Read(r)
		if err == io.EOF {
			break
		}
		if errors.Is(err, record.ErrTorn) || errors.Is(err, record.ErrBadOp) {
			// The tail is not trustworthy. Everything before this offset is.
			if truncErr := s.wal.Truncate(off); truncErr != nil {
				return fmt.Errorf("anvil: truncate torn tail: %w", truncErr)
			}
			if syncErr := s.wal.Sync(); syncErr != nil {
				return fmt.Errorf("anvil: sync after truncate: %w", syncErr)
			}
			s.ev.Emit(events.Event{Kind: events.WALTruncate, Bytes: off})
			break
		}
		if err != nil {
			return fmt.Errorf("anvil: replay at offset %d: %w", off, err)
		}

		switch rec.Op {
		case record.OpPut:
			s.mem.Put(rec.Key, rec.Value)
		case record.OpDelete:
			s.mem.Delete(rec.Key)
		}
		if rec.Seq > s.seq {
			s.seq = rec.Seq
		}
		off += int64(n)
		replayed++
	}

	s.walOff = off
	s.ev.Emit(events.Event{Kind: events.WALReplay, Count: replayed, Bytes: off, Seq: s.seq})
	return nil
}

// Put sets key to value.
func (s *Store) Put(key, value []byte) error {
	if len(key) == 0 {
		return errors.New("anvil: empty key")
	}
	return s.write(record.OpPut, key, value)
}

// Delete removes key.
//
// This writes a tombstone rather than erasing anything. The key may also live in
// an SSTable below, and only a record saying "this is gone" can hide it — drop
// the tombstone and the old value comes back.
func (s *Store) Delete(key []byte) error {
	if len(key) == 0 {
		return errors.New("anvil: empty key")
	}
	return s.write(record.OpDelete, key, nil)
}

func (s *Store) write(op record.Op, key, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}

	s.seq++
	buf, err := record.Encode(record.Record{Seq: s.seq, Op: op, Key: key, Value: value})
	if err != nil {
		s.seq--
		return err
	}

	n, err := s.wal.WriteAt(buf, s.walOff)
	if err != nil {
		return fmt.Errorf("anvil: write wal: %w", err)
	}
	if s.opts.Sync {
		if err := s.wal.Sync(); err != nil {
			return fmt.Errorf("anvil: sync wal: %w", err)
		}
	}
	s.walOff += int64(n)
	s.loggedBytes += int64(n)

	// The write is durable now. Only after that does it become visible.
	switch op {
	case record.OpPut:
		s.mem.Put(key, value)
	case record.OpDelete:
		s.mem.Delete(key)
	}

	if s.ev.Enabled() {
		name := "put"
		if op == record.OpDelete {
			name = "del"
		}
		s.ev.Emit(events.Event{Kind: events.WALAppend, Seq: s.seq, Key: string(key), Op: name, Bytes: int64(n)})
		s.ev.Emit(events.Event{Kind: events.MemtableWrite, Seq: s.seq, Key: string(key), Op: name, Bytes: s.mem.Bytes(), Count: s.mem.Len()})
	}

	if s.mem.Bytes() >= s.opts.MemtableSize {
		return s.flushLocked()
	}
	return nil
}

// flushLocked writes the memtable out as an SSTable and truncates the log.
//
// The order here is the load-bearing part. See the package doc.
func (s *Store) flushLocked() error {
	if s.mem.Len() == 0 {
		return nil
	}

	id := s.nextID
	path := filepath.Join(s.dir, tableName(id))
	s.ev.Emit(events.Event{Kind: events.MemtableFlush, Count: s.mem.Len(), Bytes: s.mem.Bytes(), Table: tableName(id)})
	w, err := sstable.NewWriterFS(s.fs, path, s.mem.Len())
	if err != nil {
		return err
	}
	entries := s.mem.Scan()
	for _, e := range entries {
		if err := w.Add(e.Key, e.Value, e.Deleted); err != nil {
			w.Abort()
			return err
		}
	}
	// Close fsyncs the table.
	if err := w.Close(); err != nil {
		w.Abort()
		return err
	}
	// And the directory, or the file's existence is not durable.
	if err := s.syncDir(); err != nil {
		return err
	}

	r, err := sstable.OpenFS(s.fs, path)
	if err != nil {
		return fmt.Errorf("anvil: reopen flushed table: %w", err)
	}

	// Only now, with the table durable and readable, is the log expendable.
	if err := s.wal.Truncate(0); err != nil {
		r.Close()
		return fmt.Errorf("anvil: truncate wal: %w", err)
	}
	if err := s.wal.Sync(); err != nil {
		r.Close()
		return fmt.Errorf("anvil: sync wal after truncate: %w", err)
	}

	s.tables = append([]*sstable.Reader{r}, s.tables...)
	s.nextID = id + 1
	s.walOff = 0
	s.mem = memtable.New()
	s.flushes++
	size, _ := s.fs.Stat(path)
	s.tableBytes += size

	if s.ev.Enabled() {
		s.ev.Emit(events.Event{
			Kind: events.SSTableCreated, Table: tableName(id), Bytes: size, Count: w.Count(),
			First: string(entries[0].Key), Last: string(entries[len(entries)-1].Key),
		})
	}
	return nil
}

// Flush writes the current memtable out as an SSTable, even if it has not
// reached the size threshold.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return s.flushLocked()
}

// Get returns the value for key, or ErrNotFound.
func (s *Store) Get(key []byte) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrClosed
	}

	// The memtable holds the newest version of everything it knows about.
	if val, deleted, found := s.mem.Get(key); found {
		s.traceRead(key, "memtable", deleted)
		if deleted {
			return nil, ErrNotFound
		}
		return append([]byte(nil), val...), nil
	}

	// Then the tables, newest first. The first table that knows the key wins —
	// including when what it knows is a tombstone, which is what stops an older
	// table's value from resurfacing.
	for _, t := range s.tables {
		// Asking the filter twice costs a few hashes, and only when someone is
		// watching. It is what lets the visualizer show a probe stopping early.
		if s.ev.Enabled() && !t.MayContain(key) {
			s.ev.Emit(events.Event{Kind: events.BloomReject, Key: string(key), Table: filepath.Base(t.Path())})
			continue
		}
		val, deleted, found, err := t.Get(key)
		if err != nil {
			return nil, err
		}
		if found {
			s.traceRead(key, filepath.Base(t.Path()), deleted)
			if deleted {
				return nil, ErrNotFound
			}
			return val, nil
		}
		// The filter said "maybe" and the disk said no: a false positive, or a
		// key outside the table's blocks. Either way a block read was paid for.
		if s.ev.Enabled() {
			s.ev.Emit(events.Event{Kind: events.ProbeMiss, Key: string(key), Table: filepath.Base(t.Path())})
		}
	}
	s.traceRead(key, "miss", false)
	return nil, ErrNotFound
}

// traceRead emits where a Get was answered: "memtable", a table name, or
// "miss". A tombstone answer is marked, since it ends the search too.
func (s *Store) traceRead(key []byte, where string, tombstone bool) {
	if !s.ev.Enabled() {
		return
	}
	op := ""
	if tombstone {
		op = "del"
	}
	s.ev.Emit(events.Event{Kind: events.Read, Key: string(key), Detail: where, Op: op})
}

// Has reports whether key is present.
func (s *Store) Has(key []byte) bool {
	_, err := s.Get(key)
	return err == nil
}

// Keys returns every live key in ascending order.
//
// This merges the memtable with every SSTable, so it costs a full scan of the
// store. It exists for tests and small stores; Tier 2's iterators will make it
// cheap.
func (s *Store) Keys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Walk newest to oldest and keep only the first opinion about each key,
	// which is the same precedence rule Get uses.
	type verdict struct{ deleted bool }
	seen := map[string]verdict{}

	for _, e := range s.mem.Scan() {
		seen[string(e.Key)] = verdict{deleted: e.Deleted}
	}
	for _, t := range s.tables {
		entries, err := t.Scan()
		if err != nil {
			continue
		}
		for _, e := range entries {
			if _, ok := seen[string(e.Key)]; ok {
				continue
			}
			seen[string(e.Key)] = verdict{deleted: e.Deleted}
		}
	}

	out := make([]string, 0, len(seen))
	for k, v := range seen {
		if !v.deleted {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Count returns the number of live keys. Same cost as Keys.
func (s *Store) Count() int { return len(s.Keys()) }

// Stats describes the store's current shape. Every field here is cheap; the
// live key count is not, so it lives on Count instead.
type Stats struct {
	MemKeys  int   // keys buffered in the memtable, tombstones included
	MemBytes int64 // payload held by the memtable
	Tables   int   // SSTables on disk
	SSTBytes int64 // total size of those tables
	WALBytes int64 // unflushed log
	Flushes  int   // flushes performed this session
	Seq      uint64

	// Session totals, for write amplification: bytes written to disk divided
	// by the bytes of keys and values the caller asked to store.
	BytesLogged int64 // appended to the write-ahead log
	BytesTabled int64 // written into SSTables

	EventsDropped uint64 // instrumentation events lost to a full buffer
}

// Stats returns a snapshot of the store's counters.
func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var sstBytes int64
	for _, t := range s.tables {
		if size, err := s.fs.Stat(t.Path()); err == nil {
			sstBytes += size
		}
	}
	return Stats{
		MemKeys:  s.mem.Len(),
		MemBytes: s.mem.Bytes(),
		Tables:   len(s.tables),
		SSTBytes: sstBytes,
		WALBytes: s.walOff,
		Flushes:  s.flushes,
		Seq:      s.seq,

		BytesLogged: s.loggedBytes,
		BytesTabled: s.tableBytes,

		EventsDropped: s.ev.Dropped(),
	}
}

// Close syncs and closes the store.
//
// The memtable is deliberately not flushed: the log already holds it durably,
// and replaying on next open is both simpler and one less thing to get wrong on
// a path that runs during shutdown.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	var firstErr error
	if err := s.wal.Sync(); err != nil {
		firstErr = fmt.Errorf("anvil: sync on close: %w", err)
	}
	if err := s.wal.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	s.closeTables()
	return firstErr
}

func (s *Store) closeTables() {
	for _, t := range s.tables {
		t.Close()
	}
	s.tables = nil
}

// syncDir fsyncs the store directory so that files created, renamed or removed
// inside it are durable. Syncing a file does not do this.
func (s *Store) syncDir() error {
	if err := s.fs.SyncDir(s.dir); err != nil {
		return fmt.Errorf("anvil: %w", err)
	}
	return nil
}
