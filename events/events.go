// Package events is the engine's instrumentation stream: what the visualizer
// watches.
//
// One rule governs everything here: instrumentation is never in the hot path.
// Emit never blocks. Events go into a bounded buffer, and when the buffer is
// full the event is dropped and counted. A write must never wait for a
// visualizer to keep up, because the moment it can, you are no longer measuring
// the database. You are measuring the database plus whoever is watching it.
//
// The cost of that rule is that the stream is lossy under load. Dropped tells
// you how lossy, so a viewer can say so instead of quietly showing a partial
// picture as if it were the whole one.
package events

import (
	"sync/atomic"
	"time"
)

// Kind names what happened.
type Kind string

// Event kinds. The engine emits the Tier 1 kinds today. The compaction kinds
// are reserved for Tier 2, so the visualizer can be built against them first.
const (
	WALAppend      Kind = "wal_append"      // a record was appended (and synced, if Sync)
	WALReplay      Kind = "wal_replay"      // recovery replayed the log on open
	WALTruncate    Kind = "wal_truncate"    // recovery cut a torn tail off the log
	MemtableWrite  Kind = "memtable_write"  // a put or tombstone became visible
	MemtableFlush  Kind = "memtable_flush"  // the memtable started flushing
	SSTableCreated Kind = "sstable_created" // a table was durably published
	SSTableRemoved Kind = "sstable_removed" // a table was deleted (compaction)
	BloomReject    Kind = "bloom_reject"    // a filter answered "no" without touching disk
	ProbeMiss      Kind = "probe_miss"      // a filter said "maybe", the table was read, the key was not there
	Read           Kind = "read"            // a Get finished; Detail says where it was answered
	CompactStart   Kind = "compaction_start"
	CompactEnd     Kind = "compaction_end"
)

// Event is one thing that happened. Fields that do not apply are left zero and
// omitted from the JSON.
type Event struct {
	Kind Kind      `json:"kind"`
	Time time.Time `json:"t"`

	Seq    uint64   `json:"seq,omitempty"`    // sequence number of the write
	Key    string   `json:"key,omitempty"`    // the key involved
	Op     string   `json:"op,omitempty"`     // "put" or "del"
	Bytes  int64    `json:"bytes,omitempty"`  // payload or file size
	Count  int      `json:"count,omitempty"`  // records replayed, keys flushed, ...
	Table  string   `json:"table,omitempty"`  // SSTable file name
	Tables []string `json:"tables,omitempty"` // inputs to a compaction
	Detail string   `json:"detail,omitempty"` // free-form, e.g. where a read was answered
	First  string   `json:"first,omitempty"`  // smallest key in a table
	Last   string   `json:"last,omitempty"`   // largest key in a table
}

// Bus is a bounded, drop-when-full event channel.
//
// A nil *Bus is valid and every method on it is a no-op, so the engine can call
// Emit unconditionally when it has no subscriber.
type Bus struct {
	ch      chan Event
	dropped atomic.Uint64
	emitted atomic.Uint64
	closed  atomic.Bool
}

// DefaultSize is the buffer used when NewBus is given zero.
const DefaultSize = 4096

// NewBus returns a bus that buffers up to size events.
func NewBus(size int) *Bus {
	if size <= 0 {
		size = DefaultSize
	}
	return &Bus{ch: make(chan Event, size)}
}

// Emit offers an event to the bus. It never blocks. If the buffer is full the
// event is dropped and counted.
func (b *Bus) Emit(e Event) {
	if b == nil || b.closed.Load() {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	select {
	case b.ch <- e:
		b.emitted.Add(1)
	default:
		b.dropped.Add(1)
	}
}

// Enabled reports whether anyone could be listening. Call sites use it to skip
// building an event at all (converting a key to a string allocates) when
// nobody is.
func (b *Bus) Enabled() bool { return b != nil && !b.closed.Load() }

// C returns the channel to read events from.
func (b *Bus) C() <-chan Event {
	if b == nil {
		return nil
	}
	return b.ch
}

// Dropped returns how many events were thrown away because the buffer was full.
func (b *Bus) Dropped() uint64 {
	if b == nil {
		return 0
	}
	return b.dropped.Load()
}

// Emitted returns how many events made it into the buffer.
func (b *Bus) Emitted() uint64 {
	if b == nil {
		return 0
	}
	return b.emitted.Load()
}

// Close stops the bus accepting events. It does not close the channel, because
// an Emit racing with Close would then panic on a send to a closed channel.
// Readers should stop on their own signal rather than on channel close.
func (b *Bus) Close() {
	if b == nil {
		return
	}
	b.closed.Store(true)
}
