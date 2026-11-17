package vfs

import (
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Fault is an in-memory filesystem that can lose power.
//
// It keeps two pictures of every file and of the directory: what a running
// process sees, and what has actually been made durable. A write changes only
// the first. File.Sync copies a file's contents into the second; SyncDir does
// the same for creations, renames and removals. Crash throws the first picture
// away and keeps the second, which is what a real disk does when the power
// goes.
//
// It models one flat set of paths, which is all the engine uses.
type Fault struct {
	mu sync.Mutex

	live    map[string]*inode // what the process sees
	durable map[string]*inode // the directory as of the last SyncDir
	dirLog  []dirOp           // directory changes since then, in order

	ops    int  // operations that change something, so far
	failAt int  // power fails as operation number failAt begins; 0 means never
	dead   bool // power has failed; everything errors until Crash

	rng *rand.Rand

	// DropFileSync and DropDirSync turn the corresponding call into a no-op
	// that still reports success. They stand in for an engine that forgot to
	// fsync, so the suite can prove that it would notice.
	DropFileSync bool
	DropDirSync  bool

	// Syncs and DirSyncs count the calls the engine made, dropped or not.
	Syncs    int
	DirSyncs int
}

type inode struct {
	data    []byte // contents as the process sees them
	durable []byte // contents as of the last Sync
}

type dirOp struct {
	kind     byte // 'c' create, 'r' rename, 'd' remove
	name, to string
	ino      *inode
}

// NewFault returns an empty filesystem. The seed drives the choices Crash
// makes in Torn mode and how much of a write lands when power fails inside it.
func NewFault(seed uint64) *Fault {
	return &Fault{
		live:    map[string]*inode{},
		durable: map[string]*inode{},
		rng:     rand.New(rand.NewPCG(seed, 0x9E3779B97F4A7C15)),
	}
}

// FailAt arranges for power to fail as the n-th changing operation from now
// begins. Operations are writes, syncs, truncates, creations, renames and
// removals. Zero cancels it.
func (f *Fault) FailAt(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n <= 0 {
		f.failAt = 0
		return
	}
	f.failAt = f.ops + n
}

// Ops reports how many changing operations have run.
func (f *Fault) Ops() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ops
}

// Dead reports whether power has failed and Crash has not been called yet.
func (f *Fault) Dead() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dead
}

// step counts one changing operation and reports whether it may proceed.
// Callers hold f.mu.
func (f *Fault) step() error {
	if f.dead {
		return ErrPowerLoss
	}
	f.ops++
	if f.failAt != 0 && f.ops >= f.failAt {
		f.dead = true
		return ErrPowerLoss
	}
	return nil
}

// CrashMode says how much unsynced state survives a crash.
type CrashMode int

const (
	// LoseAll keeps exactly what was fsynced and nothing else. It is the
	// harshest legal outcome and the one that exposes a missing fsync.
	LoseAll CrashMode = iota
	// Torn keeps what was fsynced plus a random part of what was not: some
	// leading run of the unsynced directory changes, and a random prefix of
	// each file's unsynced appended bytes. Real disks do this, and it is what
	// produces half-written records.
	Torn
)

// Crash cuts the power, if it has not failed already, and turns the
// filesystem into what would be found on disk afterwards. Files open before
// the crash must not be used again.
func (f *Fault) Crash(mode CrashMode) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// The directory: everything that was synced, plus, in Torn mode, some
	// leading part of what was not. A journal replays in order, so it is a
	// prefix that survives, never an arbitrary subset.
	dir := make(map[string]*inode, len(f.durable))
	for name, ino := range f.durable {
		dir[name] = ino
	}
	keep := 0
	if mode == Torn && len(f.dirLog) > 0 {
		keep = f.rng.IntN(len(f.dirLog) + 1)
	}
	for _, op := range f.dirLog[:keep] {
		applyDirOp(dir, op)
	}

	// The contents: what was synced, plus, in Torn mode, a prefix of any bytes
	// appended since. Anything other than a pure append falls back to the
	// synced contents, since which pages of an overwrite land is anyone's guess
	// and the engine never overwrites in place anyway.
	seen := map[*inode]bool{}
	for _, ino := range dir {
		if seen[ino] {
			continue
		}
		seen[ino] = true
		kept := ino.durable
		if mode == Torn && len(ino.data) > len(ino.durable) && string(ino.data[:len(ino.durable)]) == string(ino.durable) {
			extra := f.rng.IntN(len(ino.data) - len(ino.durable) + 1)
			kept = ino.data[:len(ino.durable)+extra]
		}
		ino.data = append([]byte(nil), kept...)
		ino.durable = append([]byte(nil), kept...)
	}

	// Whatever is on disk after a crash is, by definition, durable.
	f.live = dir
	f.durable = make(map[string]*inode, len(dir))
	for name, ino := range dir {
		f.durable[name] = ino
	}
	f.dirLog = nil
	f.dead = false
	f.failAt = 0
}

func applyDirOp(dir map[string]*inode, op dirOp) {
	switch op.kind {
	case 'c':
		dir[op.name] = op.ino
	case 'r':
		delete(dir, op.name)
		dir[op.to] = op.ino
	case 'd':
		delete(dir, op.name)
	}
}

// ---------------------------------------------------------------- FS

func (f *Fault) MkdirAll(dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dead {
		return ErrPowerLoss
	}
	return nil
}

func (f *Fault) OpenFile(name string, flag int) (File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dead {
		return nil, ErrPowerLoss
	}
	ino, ok := f.live[name]
	if !ok {
		if flag&os.O_CREATE == 0 {
			return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrNotExist}
		}
		if err := f.step(); err != nil {
			return nil, err
		}
		ino = &inode{}
		f.live[name] = ino
		f.dirLog = append(f.dirLog, dirOp{kind: 'c', name: name, ino: ino})
	} else if flag&os.O_TRUNC != 0 && len(ino.data) > 0 {
		if err := f.step(); err != nil {
			return nil, err
		}
		ino.data = nil
	}
	return &faultFile{fs: f, ino: ino, name: name}, nil
}

func (f *Fault) Rename(oldName, newName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	ino, ok := f.live[oldName]
	if !ok {
		return &os.PathError{Op: "rename", Path: oldName, Err: os.ErrNotExist}
	}
	delete(f.live, oldName)
	f.live[newName] = ino
	f.dirLog = append(f.dirLog, dirOp{kind: 'r', name: oldName, to: newName, ino: ino})
	return nil
}

func (f *Fault) Remove(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	if _, ok := f.live[name]; !ok {
		return &os.PathError{Op: "remove", Path: name, Err: os.ErrNotExist}
	}
	delete(f.live, name)
	f.dirLog = append(f.dirLog, dirOp{kind: 'd', name: name})
	return nil
}

func (f *Fault) ReadDir(dir string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dead {
		return nil, ErrPowerLoss
	}
	prefix := strings.TrimSuffix(dir, string(filepath.Separator)) + string(filepath.Separator)
	var names []string
	for name := range f.live {
		if rest, ok := strings.CutPrefix(name, prefix); ok && !strings.ContainsRune(rest, filepath.Separator) {
			names = append(names, rest)
		}
	}
	sort.Strings(names)
	return names, nil
}

func (f *Fault) Stat(name string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dead {
		return 0, ErrPowerLoss
	}
	ino, ok := f.live[name]
	if !ok {
		return 0, &os.PathError{Op: "stat", Path: name, Err: os.ErrNotExist}
	}
	return int64(len(ino.data)), nil
}

func (f *Fault) SyncDir(dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.step(); err != nil {
		return err
	}
	f.DirSyncs++
	if f.DropDirSync {
		return nil
	}
	f.durable = make(map[string]*inode, len(f.live))
	for name, ino := range f.live {
		f.durable[name] = ino
	}
	f.dirLog = nil
	return nil
}

// Files lists every path the process can currently see, for assertions.
func (f *Fault) Files() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := make([]string, 0, len(f.live))
	for name := range f.live {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ---------------------------------------------------------------- File

type faultFile struct {
	fs     *Fault
	ino    *inode
	name   string
	closed bool
}

func (h *faultFile) ReadAt(p []byte, off int64) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.fs.dead {
		return 0, ErrPowerLoss
	}
	if h.closed {
		return 0, os.ErrClosed
	}
	if off >= int64(len(h.ino.data)) {
		return 0, io.EOF
	}
	n := copy(p, h.ino.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (h *faultFile) WriteAt(p []byte, off int64) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.closed {
		return 0, os.ErrClosed
	}
	if err := h.fs.step(); err != nil {
		// Power failed during this write. Some leading part of it may have
		// reached the page cache first; whether any of that survives is then
		// up to Crash. This is where torn records come from.
		if h.fs.dead && len(p) > 0 {
			h.write(p[:h.fs.rng.IntN(len(p)+1)], off)
		}
		return 0, err
	}
	h.write(p, off)
	return len(p), nil
}

func (h *faultFile) write(p []byte, off int64) {
	end := int(off) + len(p)
	if end > len(h.ino.data) {
		grown := make([]byte, end)
		copy(grown, h.ino.data)
		h.ino.data = grown
	}
	copy(h.ino.data[off:], p)
}

func (h *faultFile) Sync() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.closed {
		return os.ErrClosed
	}
	if err := h.fs.step(); err != nil {
		return err
	}
	h.fs.Syncs++
	if h.fs.DropFileSync {
		return nil
	}
	h.ino.durable = append([]byte(nil), h.ino.data...)
	return nil
}

func (h *faultFile) Truncate(size int64) error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.closed {
		return os.ErrClosed
	}
	if err := h.fs.step(); err != nil {
		return err
	}
	if size < 0 || size > int64(len(h.ino.data)) {
		return fmt.Errorf("vfs: truncate %s to %d: out of range", h.name, size)
	}
	h.ino.data = h.ino.data[:size:size]
	return nil
}

func (h *faultFile) Size() (int64, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if h.fs.dead {
		return 0, ErrPowerLoss
	}
	return int64(len(h.ino.data)), nil
}

func (h *faultFile) Close() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	h.closed = true
	return nil
}
