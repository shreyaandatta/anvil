package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/bloom"
	_ "modernc.org/sqlite"

	"github.com/shreyaandatta/anvil"
)

// engine is the least a key-value store has to do to be benchmarked.
type engine interface {
	Put(key, value []byte) error
	// Get reports whether the key was found.
	Get(key []byte) (bool, error)
	// Scan visits up to limit pairs in key order starting at start, and
	// returns how many it saw.
	Scan(start []byte, limit int) (int, error)
	// WrittenBytes is everything written to disk this session, or -1 if the
	// engine does not say.
	WrittenBytes() int64
	// Settle lets background work finish, so disk usage is a fair reading.
	Settle() error
	// DiskBytes is the space the data occupies once settled.
	DiskBytes(dir string) int64
	Close() error
}

type opener struct {
	name string
	// about is one line on how the engine is configured, for the report.
	about string
	open  func(dir string, durable bool) (engine, error)
}

var engines = []opener{
	{
		name:  "Anvil",
		about: "this repository; 4 MB memtable, Bloom filter per table, no compaction, no block cache",
		open:  openAnvil,
	},
	{
		name:  "Pebble",
		about: "github.com/cockroachdb/pebble " + pebbleVersion + "; default options plus a 10-bit Bloom filter on every level and a 256 MB block cache",
		open:  openPebble,
	},
	{
		name:  "SQLite",
		about: "modernc.org/sqlite " + sqliteVersion + " (pure Go build of SQLite); WITHOUT ROWID table, WAL journal, 256 MB page cache, one statement per transaction",
		open:  openSQLite,
	},
}

// ---------------------------------------------------------------- Anvil

type anvilEngine struct{ s *anvil.Store }

func openAnvil(dir string, durable bool) (engine, error) {
	opts := anvil.DefaultOptions()
	opts.Sync = durable
	s, err := anvil.Open(dir, opts)
	if err != nil {
		return nil, err
	}
	return &anvilEngine{s}, nil
}

func (e *anvilEngine) Put(k, v []byte) error { return e.s.Put(k, v) }

func (e *anvilEngine) Get(k []byte) (bool, error) {
	_, err := e.s.Get(k)
	if errors.Is(err, anvil.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (e *anvilEngine) Scan(start []byte, limit int) (int, error) {
	n := 0
	err := e.s.Scan(start, nil, func(_, _ []byte) bool {
		n++
		return n < limit
	})
	return n, err
}

func (e *anvilEngine) WrittenBytes() int64 {
	st := e.s.Stats()
	return st.BytesLogged + st.BytesTabled
}

func (e *anvilEngine) Settle() error { return e.s.Flush() }

func (e *anvilEngine) DiskBytes(dir string) int64 { return dirSize(dir) }
func (e *anvilEngine) Close() error               { return e.s.Close() }

// ---------------------------------------------------------------- Pebble

type pebbleEngine struct {
	db    *pebble.DB
	wo    *pebble.WriteOptions
	cache *pebble.Cache
}

// cacheBytes is given to Pebble and to SQLite. Their defaults (8 MB and 2 MB)
// are sized for embedding in something small, and leaving them there would
// hand Anvil a win it did not earn: Anvil has no cache of its own, but every
// byte it reads comes from the operating system's page cache, which on this
// machine holds the whole data set.
const cacheBytes = 256 << 20

func openPebble(dir string, durable bool) (engine, error) {
	cache := pebble.NewCache(cacheBytes)
	opts := &pebble.Options{Cache: cache}
	opts.Levels = make([]pebble.LevelOptions, 7)
	for i := range opts.Levels {
		opts.Levels[i].FilterPolicy = bloom.FilterPolicy(10)
	}
	db, err := pebble.Open(dir, opts)
	if err != nil {
		cache.Unref()
		return nil, err
	}
	wo := pebble.NoSync
	if durable {
		wo = pebble.Sync
	}
	return &pebbleEngine{db: db, wo: wo, cache: cache}, nil
}

func (e *pebbleEngine) Put(k, v []byte) error { return e.db.Set(k, v, e.wo) }

func (e *pebbleEngine) Get(k []byte) (bool, error) {
	_, closer, err := e.db.Get(k)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, closer.Close()
}

func (e *pebbleEngine) Scan(start []byte, limit int) (int, error) {
	it, err := e.db.NewIter(nil)
	if err != nil {
		return 0, err
	}
	n := 0
	for ok := it.SeekGE(start); ok && n < limit; ok = it.Next() {
		_, _ = it.Key(), it.Value()
		n++
	}
	return n, it.Close()
}

func (e *pebbleEngine) WrittenBytes() int64 {
	m := e.db.Metrics()
	total := m.WAL.BytesWritten
	for _, l := range m.Levels {
		total += l.BytesFlushed + l.BytesCompacted
	}
	return int64(total)
}

// Settle flushes the memtable and waits until Pebble has stopped compacting,
// so that the disk usage read afterwards is its steady state rather than a
// snapshot of work in progress.
//
// "Stopped" means no compaction running and none started for a while.
// EstimatedDebt is not used: it is an estimate against level size targets and
// need not reach zero on a store this small.
func (e *pebbleEngine) Settle() error {
	if err := e.db.Flush(); err != nil {
		return err
	}
	last := int64(-1)
	quiet := 0
	for i := 0; i < 12000; i++ { // up to a minute
		m := e.db.Metrics()
		if m.Compact.NumInProgress == 0 && m.Compact.Count == last {
			if quiet++; quiet >= 40 { // 200 ms with nothing new
				return nil
			}
		} else {
			quiet = 0
		}
		last = m.Compact.Count
		sleepMS(5)
	}
	fmt.Fprintln(os.Stderr, "  (pebble was still compacting after a minute; its disk usage is a snapshot)")
	return nil
}

// DiskBytes counts Pebble's tables and its live log. It leaves out the log
// files Pebble keeps around to recycle: they are a fixed overhead of a few
// megabytes, and counting them would overstate Pebble's space use on a store
// this small.
func (e *pebbleEngine) DiskBytes(string) int64 {
	m := e.db.Metrics()
	total := int64(m.WAL.Size)
	for _, l := range m.Levels {
		total += l.Size
	}
	return total
}

func (e *pebbleEngine) Close() error {
	err := e.db.Close()
	e.cache.Unref()
	return err
}

// ---------------------------------------------------------------- SQLite

type sqliteEngine struct {
	db             *sql.DB
	put, get, scan *sql.Stmt
	checkpoint     *sql.Stmt
	scanK, scanV   []byte
}

func openSQLite(dir string, durable bool) (engine, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "bench.db"))
	if err != nil {
		return nil, err
	}
	// One connection: SQLite has one writer, and a pool would only add a
	// mutex to every call.
	db.SetMaxOpenConns(1)

	pragmas := []string{"PRAGMA journal_mode=WAL", fmt.Sprintf("PRAGMA cache_size=-%d", cacheBytes/1024)}
	if durable {
		// fullfsync asks macOS for F_FULLFSYNC, which is what Go's File.Sync
		// (and so Anvil and Pebble) already issue there. Without it SQLite
		// would be doing a cheaper, weaker sync and the comparison would
		// flatter it.
		pragmas = append(pragmas, "PRAGMA synchronous=FULL", "PRAGMA fullfsync=ON")
	} else {
		pragmas = append(pragmas, "PRAGMA synchronous=OFF")
	}
	pragmas = append(pragmas, "CREATE TABLE IF NOT EXISTS kv (k BLOB PRIMARY KEY, v BLOB NOT NULL) WITHOUT ROWID")
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", p, err)
		}
	}

	e := &sqliteEngine{db: db}
	prep := func(q string) *sql.Stmt {
		if err != nil {
			return nil
		}
		var st *sql.Stmt
		st, err = db.Prepare(q)
		return st
	}
	e.put = prep("INSERT INTO kv (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v")
	e.get = prep("SELECT v FROM kv WHERE k = ?")
	e.scan = prep("SELECT k, v FROM kv WHERE k >= ? ORDER BY k LIMIT ?")
	e.checkpoint = prep("PRAGMA wal_checkpoint(TRUNCATE)")
	if err != nil {
		db.Close()
		return nil, err
	}
	return e, nil
}

func (e *sqliteEngine) Put(k, v []byte) error {
	_, err := e.put.Exec(k, v)
	return err
}

func (e *sqliteEngine) Get(k []byte) (bool, error) {
	var v sql.RawBytes
	rows, err := e.get.Query(k)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return false, rows.Err()
	}
	return true, rows.Scan(&v)
}

func (e *sqliteEngine) Scan(start []byte, limit int) (int, error) {
	rows, err := e.scan.Query(start, limit)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	var k, v sql.RawBytes
	for rows.Next() {
		if err := rows.Scan(&k, &v); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

// SQLite does not report how many bytes it has written.
func (e *sqliteEngine) WrittenBytes() int64 { return -1 }

func (e *sqliteEngine) Settle() error {
	rows, err := e.checkpoint.Query()
	if err != nil {
		return err
	}
	return rows.Close()
}

func (e *sqliteEngine) DiskBytes(dir string) int64 { return dirSize(dir) }

func (e *sqliteEngine) Close() error { return e.db.Close() }
