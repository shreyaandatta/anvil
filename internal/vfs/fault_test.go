package vfs

import (
	"bytes"
	"errors"
	"os"
	"testing"
)

func mustOpen(t *testing.T, f FS, name string, flag int) File {
	t.Helper()
	h, err := f.OpenFile(name, flag)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	return h
}

func contents(t *testing.T, f FS, name string) ([]byte, bool) {
	t.Helper()
	h, err := f.OpenFile(name, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	size, _ := h.Size()
	buf := make([]byte, size)
	if size > 0 {
		if _, err := h.ReadAt(buf, 0); err != nil {
			t.Fatal(err)
		}
	}
	return buf, true
}

const rw = os.O_RDWR | os.O_CREATE

func TestUnsyncedWritesAreLost(t *testing.T) {
	f := NewFault(1)
	h := mustOpen(t, f, "/d/a", rw)
	f.SyncDir("/d")
	h.WriteAt([]byte("durable"), 0)
	h.Sync()
	h.WriteAt([]byte("-gone"), 7)

	f.Crash(LoseAll)
	if got, ok := contents(t, f, "/d/a"); !ok || string(got) != "durable" {
		t.Fatalf("after crash: %q (exists=%v), want only the synced bytes", got, ok)
	}
}

// The one most hobby engines miss: fsyncing a file does not make the file's
// existence durable. That takes an fsync of the directory.
func TestNewFileVanishesWithoutDirSync(t *testing.T) {
	f := NewFault(1)
	h := mustOpen(t, f, "/d/a", rw)
	h.WriteAt([]byte("synced, but unreachable"), 0)
	h.Sync()

	f.Crash(LoseAll)
	if _, ok := contents(t, f, "/d/a"); ok {
		t.Fatal("a file whose directory was never synced survived a crash")
	}
}

func TestRenameAndRemoveNeedDirSync(t *testing.T) {
	f := NewFault(1)
	h := mustOpen(t, f, "/d/a.tmp", rw)
	h.WriteAt([]byte("x"), 0)
	h.Sync()
	mustOpen(t, f, "/d/old", rw)
	f.SyncDir("/d")

	f.Rename("/d/a.tmp", "/d/a")
	f.Remove("/d/old")
	f.Crash(LoseAll)
	if _, ok := contents(t, f, "/d/a"); ok {
		t.Fatal("an unsynced rename survived")
	}
	if _, ok := contents(t, f, "/d/a.tmp"); !ok {
		t.Fatal("the rename's source should be back")
	}
	if _, ok := contents(t, f, "/d/old"); !ok {
		t.Fatal("an unsynced removal survived")
	}

	f.Rename("/d/a.tmp", "/d/a")
	f.Remove("/d/old")
	f.SyncDir("/d")
	f.Crash(LoseAll)
	if got, ok := contents(t, f, "/d/a"); !ok || string(got) != "x" {
		t.Fatalf("a synced rename was lost: %q, %v", got, ok)
	}
	if _, ok := contents(t, f, "/d/old"); ok {
		t.Fatal("a synced removal was undone")
	}
}

func TestTruncateNeedsSync(t *testing.T) {
	f := NewFault(1)
	h := mustOpen(t, f, "/d/a", rw)
	f.SyncDir("/d")
	h.WriteAt([]byte("0123456789"), 0)
	h.Sync()
	h.Truncate(0)
	f.Crash(LoseAll)
	if got, _ := contents(t, f, "/d/a"); string(got) != "0123456789" {
		t.Fatalf("an unsynced truncate survived: %q", got)
	}

	h = mustOpen(t, f, "/d/a", os.O_RDWR)
	h.Truncate(4)
	h.Sync()
	f.Crash(LoseAll)
	if got, _ := contents(t, f, "/d/a"); string(got) != "0123" {
		t.Fatalf("a synced truncate was lost: %q", got)
	}
}

func TestFailAtStopsEverythingUntilCrash(t *testing.T) {
	f := NewFault(1)
	h := mustOpen(t, f, "/d/a", rw) // operation 1: the create
	f.FailAt(2)
	if _, err := h.WriteAt([]byte("a"), 0); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := h.Sync(); !errors.Is(err, ErrPowerLoss) {
		t.Fatalf("second operation: %v, want power loss", err)
	}
	if !f.Dead() {
		t.Fatal("not dead after the failing operation")
	}
	if _, err := h.WriteAt([]byte("b"), 1); !errors.Is(err, ErrPowerLoss) {
		t.Fatalf("write after power loss: %v", err)
	}
	if _, err := f.ReadDir("/d"); !errors.Is(err, ErrPowerLoss) {
		t.Fatalf("read after power loss: %v", err)
	}
	f.Crash(LoseAll)
	if f.Dead() {
		t.Fatal("still dead after Crash")
	}
	if _, err := f.ReadDir("/d"); err != nil {
		t.Fatalf("after Crash: %v", err)
	}
}

// Torn mode may keep some of what was never synced, but only ever a prefix of
// it, and never less than what was synced.
func TestTornKeepsAPrefixAndNeverLosesSyncedBytes(t *testing.T) {
	sawPartial := false
	for seed := uint64(0); seed < 200; seed++ {
		f := NewFault(seed)
		h := mustOpen(t, f, "/d/a", rw)
		f.SyncDir("/d")
		h.WriteAt([]byte("SYNCED"), 0)
		h.Sync()
		h.WriteAt([]byte("unsynced-tail"), 6)
		f.Crash(Torn)
		got, ok := contents(t, f, "/d/a")
		if !ok {
			t.Fatalf("seed %d: a durable file vanished", seed)
		}
		if !bytes.HasPrefix(got, []byte("SYNCED")) {
			t.Fatalf("seed %d: synced bytes lost: %q", seed, got)
		}
		if !bytes.HasPrefix([]byte("SYNCEDunsynced-tail"), got) {
			t.Fatalf("seed %d: survivor %q is not a prefix of what was written", seed, got)
		}
		if n := len(got); n > 6 && n < 19 {
			sawPartial = true
		}
	}
	if !sawPartial {
		t.Fatal("Torn never produced a half-written tail in 200 seeds")
	}
}

func TestDroppedSyncsStillReportSuccess(t *testing.T) {
	f := NewFault(1)
	f.DropFileSync = true
	h := mustOpen(t, f, "/d/a", rw)
	f.SyncDir("/d")
	h.WriteAt([]byte("x"), 0)
	if err := h.Sync(); err != nil {
		t.Fatal(err)
	}
	f.Crash(LoseAll)
	if got, _ := contents(t, f, "/d/a"); len(got) != 0 {
		t.Fatalf("a dropped fsync still made %q durable", got)
	}
	if f.Syncs != 1 {
		t.Fatalf("Syncs = %d, want the dropped call counted", f.Syncs)
	}
}
