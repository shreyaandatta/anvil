package anvil

import "path/filepath"

// TableInfo describes one SSTable. It exists for tools that look at the store
// from outside: the visualizer, the CLI and the benchmarks.
type TableInfo struct {
	Name       string `json:"name"`
	Bytes      int64  `json:"bytes"`
	Blocks     int    `json:"blocks"`
	Entries    int    `json:"entries"`    // records in the file, tombstones included
	Tombstones int    `json:"tombstones"` // how many of those are deletes
	First      string `json:"first"`      // smallest key
	Last       string `json:"last"`       // largest key
}

// Tables describes every SSTable, newest first: the order a read walks them.
//
// The first call for a table reads the whole file to count it. Tables never
// change once written, so the answer is cached until the file is gone.
func (s *Store) Tables() ([]TableInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrClosed
	}

	s.infoMu.Lock()
	defer s.infoMu.Unlock()
	if s.info == nil {
		s.info = map[string]TableInfo{}
	}

	out := make([]TableInfo, 0, len(s.tables))
	live := make(map[string]bool, len(s.tables))
	for _, t := range s.tables {
		name := filepath.Base(t.Path())
		live[name] = true
		ti, ok := s.info[name]
		if !ok {
			ti = TableInfo{Name: name, Blocks: t.Blocks()}
			if size, err := s.fs.Stat(t.Path()); err == nil {
				ti.Bytes = size
			}
			it := t.Iter()
			for it.Next() {
				e := it.Entry()
				if ti.Entries == 0 {
					ti.First = string(e.Key)
				}
				ti.Last = string(e.Key)
				ti.Entries++
				if e.Deleted {
					ti.Tombstones++
				}
			}
			if err := it.Err(); err != nil {
				return nil, err
			}
			s.info[name] = ti
		}
		out = append(out, ti)
	}
	// Forget tables that no longer exist, so the cache cannot grow for ever
	// once compaction starts deleting files.
	for name := range s.info {
		if !live[name] {
			delete(s.info, name)
		}
	}
	return out, nil
}

// MemtableLimit returns the flush threshold the store was opened with.
func (s *Store) MemtableLimit() int64 { return s.opts.MemtableSize }

// Dir returns the directory the store lives in.
func (s *Store) Dir() string { return s.dir }

// MemEntry is one key buffered in the memtable.
type MemEntry struct {
	Key     string `json:"k"`
	Deleted bool   `json:"d,omitempty"`
}

// MemEntries lists up to limit keys held by the memtable, in key order. Zero
// or less means all of them.
func (s *Store) MemEntries(limit int) []MemEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil
	}
	entries := s.mem.Scan()
	if limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}
	out := make([]MemEntry, len(entries))
	for i, e := range entries {
		out[i] = MemEntry{Key: string(e.Key), Deleted: e.Deleted}
	}
	return out
}
