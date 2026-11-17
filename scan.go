package anvil

import (
	"bytes"
	"container/heap"
	"sort"

	"github.com/shreyaandatta/anvil/internal/memtable"
	"github.com/shreyaandatta/anvil/internal/sstable"
)

// Scan calls fn for every live key in [start, end), in ascending key order,
// until fn returns false. A nil start means "from the first key"; a nil end
// means "to the last".
//
// It is a k-way merge over the memtable and every SSTable. Each source is
// already sorted, so the merge only ever holds one entry per source, and it
// reads one block per table at a time rather than loading the store.
//
// When several sources hold the same key, the newest one decides: the memtable
// beats every table, and a newer table beats an older one. That is the same
// precedence Get uses. A tombstone decides too: it hides the key and every
// older copy of it.
//
// The key and value passed to fn are valid only for the duration of the call.
// Scan holds the store's read lock while it runs, so fn must not write to the
// store.
func (s *Store) Scan(start, end []byte, fn func(key, value []byte) bool) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ErrClosed
	}

	h := make(mergeHeap, 0, len(s.tables)+1)

	// Rank 0 is the memtable; tables follow newest first. A lower rank is
	// newer, and newer wins a tie on the key.
	mem := s.mem.Scan()
	i := 0
	if len(start) > 0 {
		i = sort.Search(len(mem), func(i int) bool { return bytes.Compare(mem[i].Key, start) >= 0 })
	}
	if src := (&memSource{entries: mem, i: i}); src.next() {
		h = append(h, &mergeItem{src: src, rank: 0})
	}
	for n, t := range s.tables {
		it := t.Iter()
		it.Seek(start)
		src := &tableSource{it: it}
		if src.next() {
			h = append(h, &mergeItem{src: src, rank: n + 1})
		} else if err := it.Err(); err != nil {
			return err
		}
	}
	heap.Init(&h)

	var last []byte // the key most recently decided, by whichever source was newest
	for h.Len() > 0 {
		top := h[0]
		e := top.src.entry()

		if len(end) > 0 && bytes.Compare(e.key, end) >= 0 {
			return nil // every remaining key is at least this large
		}

		// The first time a key surfaces it comes from the newest source that
		// holds it, because rank breaks ties. Later copies are older: skip.
		if last == nil || !bytes.Equal(e.key, last) {
			last = append(last[:0], e.key...)
			if !e.deleted {
				if !fn(e.key, e.value) {
					return nil
				}
			}
		}

		if top.src.next() {
			heap.Fix(&h, 0)
		} else {
			if err := top.src.err(); err != nil {
				return err
			}
			heap.Pop(&h)
		}
	}
	return nil
}

type mergeEntry struct {
	key, value []byte
	deleted    bool
}

type mergeSource interface {
	next() bool
	entry() mergeEntry
	err() error
}

type memSource struct {
	entries []memtable.Entry
	i       int
	cur     mergeEntry
}

func (m *memSource) next() bool {
	if m.i >= len(m.entries) {
		return false
	}
	e := m.entries[m.i]
	m.cur = mergeEntry{key: e.Key, value: e.Value, deleted: e.Deleted}
	m.i++
	return true
}
func (m *memSource) entry() mergeEntry { return m.cur }
func (m *memSource) err() error        { return nil }

type tableSource struct{ it *sstable.Iterator }

func (t *tableSource) next() bool { return t.it.Next() }
func (t *tableSource) entry() mergeEntry {
	e := t.it.Entry()
	return mergeEntry{key: e.Key, value: e.Value, deleted: e.Deleted}
}
func (t *tableSource) err() error { return t.it.Err() }

type mergeItem struct {
	src  mergeSource
	rank int
}

// mergeHeap orders sources by their current key, then by recency.
type mergeHeap []*mergeItem

func (h mergeHeap) Len() int { return len(h) }
func (h mergeHeap) Less(i, j int) bool {
	if c := bytes.Compare(h[i].src.entry().key, h[j].src.entry().key); c != 0 {
		return c < 0
	}
	return h[i].rank < h[j].rank
}
func (h mergeHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *mergeHeap) Push(x any)   { *h = append(*h, x.(*mergeItem)) }
func (h *mergeHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}
