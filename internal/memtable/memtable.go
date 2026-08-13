// Package memtable implements Anvil's in-memory write buffer as a skip list.
//
// A skip list is a sorted structure with O(log n) search built from ordinary
// linked lists: each node appears at level 0, and with probability p also at
// level 1, level 2, and so on. Searching walks the highest level until it would
// overshoot, drops a level, and repeats — so the tall sparse levels act as
// express lanes over the dense bottom one.
//
// The reason it is here rather than a balanced tree: writes never rebalance, so
// there is no rotation to make concurrent readers unsafe, and iteration in key
// order is just a walk of level 0. Sorted iteration is what makes flushing to an
// SSTable a single linear pass.
package memtable

import (
	"bytes"
	"math/rand"
)

const (
	maxLevel   = 12
	branchProb = 0.25
)

type node struct {
	key     []byte
	val     []byte
	deleted bool
	next    []*node
}

// Table is a sorted in-memory key-value buffer.
//
// It is not safe for concurrent use; the store above it holds the lock.
type Table struct {
	head  *node
	level int
	rnd   *rand.Rand

	count int
	bytes int64
}

// New returns an empty memtable.
func New() *Table {
	return &Table{
		head:  &node{next: make([]*node, maxLevel)},
		level: 1,
		// Deterministic by default: a fixed seed makes the structure
		// reproducible in tests, and the level distribution does not need to be
		// unpredictable, only random-ish.
		rnd: rand.New(rand.NewSource(0xA57A17)),
	}
}

func (t *Table) randomLevel() int {
	lvl := 1
	for lvl < maxLevel && t.rnd.Float64() < branchProb {
		lvl++
	}
	return lvl
}

// Put inserts or overwrites key.
func (t *Table) Put(key, val []byte) { t.set(key, val, false) }

// Delete records a tombstone for key.
//
// The tombstone is a real entry, not a removal. A key deleted here may still
// exist in an SSTable below, and only a record saying "this is gone" can hide
// it. Removing the entry instead would resurrect the old value.
func (t *Table) Delete(key []byte) { t.set(key, nil, true) }

func (t *Table) set(key, val []byte, deleted bool) {
	var prev [maxLevel]*node
	x := t.head
	for i := t.level - 1; i >= 0; i-- {
		for x.next[i] != nil && bytes.Compare(x.next[i].key, key) < 0 {
			x = x.next[i]
		}
		prev[i] = x
	}

	// Overwrite in place if the key is already present.
	if cur := x.next[0]; cur != nil && bytes.Equal(cur.key, key) {
		t.bytes += int64(len(val)) - int64(len(cur.val))
		cur.val = val
		cur.deleted = deleted
		return
	}

	lvl := t.randomLevel()
	if lvl > t.level {
		for i := t.level; i < lvl; i++ {
			prev[i] = t.head
		}
		t.level = lvl
	}

	n := &node{
		key:     append([]byte(nil), key...),
		val:     append([]byte(nil), val...),
		deleted: deleted,
		next:    make([]*node, lvl),
	}
	for i := 0; i < lvl; i++ {
		n.next[i] = prev[i].next[i]
		prev[i].next[i] = n
	}

	t.count++
	t.bytes += int64(len(key) + len(val))
}

// Get looks up key.
//
// found reports whether the memtable knows anything about the key at all;
// deleted reports whether what it knows is a tombstone. The caller must not
// fall through to older data when found is true and deleted is true — that is
// exactly the case the tombstone exists to stop.
func (t *Table) Get(key []byte) (val []byte, deleted, found bool) {
	x := t.head
	for i := t.level - 1; i >= 0; i-- {
		for x.next[i] != nil && bytes.Compare(x.next[i].key, key) < 0 {
			x = x.next[i]
		}
	}
	if n := x.next[0]; n != nil && bytes.Equal(n.key, key) {
		return n.val, n.deleted, true
	}
	return nil, false, false
}

// Entry is one memtable record, in key order.
type Entry struct {
	Key     []byte
	Value   []byte
	Deleted bool
}

// Scan returns every entry in ascending key order, tombstones included.
func (t *Table) Scan() []Entry {
	out := make([]Entry, 0, t.count)
	for n := t.head.next[0]; n != nil; n = n.next[0] {
		out = append(out, Entry{Key: n.key, Value: n.val, Deleted: n.deleted})
	}
	return out
}

// Len reports the number of distinct keys held.
func (t *Table) Len() int { return t.count }

// Bytes reports the approximate size of the held keys and values. It drives the
// flush decision, so it deliberately ignores skip-list pointer overhead — the
// threshold is a tuning knob, not an accounting statement.
func (t *Table) Bytes() int64 { return t.bytes }
