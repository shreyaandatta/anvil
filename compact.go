package anvil

import "errors"

// ErrNotImplemented is returned by Tier 2 features that are not written yet.
var ErrNotImplemented = errors.New("anvil: not implemented yet")

// Compact merges SSTables to reclaim space and bound read cost.
//
// Not written yet. This is the Tier 2 core, and by DESIGN.md §2 it is written
// by hand. compact_test.go holds the contract; every test there skips while
// this returns ErrNotImplemented, and runs the moment it doesn't.
//
// What the contract tests expect when Compact returns nil:
//
//   - Every live key still reads back its newest value, before and after a
//     reopen. A deleted key stays deleted.
//   - Fewer tables than before when there were at least two.
//   - Shadowed versions are gone, so overwriting one key across many flushes
//     no longer costs a copy per flush on disk.
//   - Every .sst file on disk is one the store has open: no orphaned inputs,
//     no published outputs the store forgot.
//   - Writes and reads keep working afterwards.
//
// Questions to settle before writing it (an interviewer will ask every one):
//
//   - When can a tombstone be dropped? Only when no older table below the
//     output could still hold the key. Get that wrong and deleted keys come
//     back (TestCompactionDoesNotResurrectDeletes).
//   - What is the crash-safe order? New table durable, then the switch-over
//     made atomic (MANIFEST + rename CURRENT), then inputs deleted. What does
//     recovery do if the process dies between each pair of steps?
//   - What happens to s.tables ordering? Reads rely on newest-first.
//
// Two things the surrounding tools rely on:
//
//   - Do every file operation through s.fs (and s.syncDir), never the os
//     package directly. That is what lets the power-loss suite
//     (powerloss_test.go) cut the power in the middle of a compaction and
//     drop whatever was not fsynced. It calls Compact already.
//   - Emit events.CompactStart (with Tables set to the inputs),
//     events.SSTableCreated, events.SSTableRemoved and events.CompactEnd via
//     s.ev. The visualizer animates compaction from exactly those.
func (s *Store) Compact() error {
	return ErrNotImplemented
}
