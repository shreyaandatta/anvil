// Package vfs is the seam between the engine and the disk.
//
// The engine does all of its file I/O through the FS interface. In normal use
// that is the operating system. In the power-loss suite it is Fault, an
// in-memory filesystem that remembers which bytes and which directory entries
// were fsynced and throws the rest away when the power "fails".
//
// That is the test SIGKILL cannot do. Killing a process leaves the page cache
// intact, so every write the process made still reaches the disk whether it
// was fsynced or not. Only something below the engine can drop the writes that
// were never synced, and this is that something.
package vfs

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// File is the subset of *os.File the engine uses.
type File interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
	Truncate(size int64) error
	Size() (int64, error)
	Close() error
}

// FS is the subset of the filesystem the engine uses.
type FS interface {
	MkdirAll(dir string) error
	// OpenFile opens name with the given os.O_* flags.
	OpenFile(name string, flag int) (File, error)
	Rename(oldName, newName string) error
	Remove(name string) error
	// ReadDir returns the names of the entries in dir.
	ReadDir(dir string) ([]string, error)
	// Stat returns the size of name, or an error wrapping os.ErrNotExist.
	Stat(name string) (int64, error)
	// SyncDir makes the creations, renames and removals in dir durable.
	// Syncing a file does not do this: a new file whose directory was never
	// synced can vanish on power loss, contents and all.
	SyncDir(dir string) error
}

// OS is the real filesystem.
var OS FS = osFS{}

type osFS struct{}

type osFile struct{ *os.File }

func (f osFile) Size() (int64, error) {
	st, err := f.File.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (osFS) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o755) }

func (osFS) OpenFile(name string, flag int) (File, error) {
	f, err := os.OpenFile(name, flag, 0o644)
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}

func (osFS) Rename(oldName, newName string) error { return os.Rename(oldName, newName) }
func (osFS) Remove(name string) error             { return os.Remove(name) }

func (osFS) ReadDir(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

func (osFS) Stat(name string) (int64, error) {
	st, err := os.Stat(name)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// SyncDir fsyncs a directory so that files created inside it are durable.
//
// On macOS, Go's File.Sync issues F_FULLFSYNC rather than plain fsync, so it
// really does push through the drive's write cache. On Linux, fsync alone is
// the correct call here.
func (osFS) SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open dir for sync: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync dir: %w", err)
	}
	return nil
}

// ErrPowerLoss is returned by every operation on a Fault filesystem once its
// power has failed.
var ErrPowerLoss = errors.New("vfs: power lost")
