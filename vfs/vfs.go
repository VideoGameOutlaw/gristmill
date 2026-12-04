// Package vfs is the small file-system interface a drive offers the store,
// with a directory-backed implementation and an in-memory one that can
// inject faults: full disks, torn writes, silent bit flips, and drives that
// disappear or come back empty.
package vfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// ErrOffline is returned by every operation on a drive that has gone away.
var ErrOffline = errors.New("vfs: drive offline")

// File is a file opened for writing.
type File interface {
	io.Writer
	Sync() error
	Close() error
}

// Reader is a file opened for reading.
type Reader interface {
	io.ReaderAt
	Size() int64
	Close() error
}

// FS is one drive. Paths are slash-separated and relative to the drive root.
type FS interface {
	MkdirAll(path string) error
	// Create creates or truncates a file; its parent must exist.
	Create(path string) (File, error)
	Open(path string) (Reader, error)
	ReadFile(path string) ([]byte, error)
	// Rename moves a file or directory. A file may replace a file; a
	// directory may only move to a name that does not exist. The rename
	// is durable only after SyncDir of the target's parent.
	Rename(oldpath, newpath string) error
	// SyncDir makes the entries of a directory (files created, renamed
	// or removed in it) survive a power cut.
	SyncDir(path string) error
	RemoveAll(path string) error
	// ReadDir lists the names in a directory, sorted.
	ReadDir(path string) ([]string, error)
}

// WriteFile creates path with data and syncs it.
func WriteFile(d FS, path string, data []byte) error {
	f, err := d.Create(path)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Dir is a drive backed by a directory of the host file system.
type Dir struct{ Root string }

func (d Dir) p(path string) string { return filepath.Join(d.Root, filepath.FromSlash(path)) }

// MkdirAll implements FS. The parent of every directory it creates is
// synced, so the new directories survive a power cut.
func (d Dir) MkdirAll(path string) error {
	p := d.p(path)
	if st, err := os.Stat(p); err == nil && st.IsDir() {
		return nil
	}
	// Find the deepest ancestor that exists; everything below it is new.
	top := p
	for {
		up := filepath.Dir(top)
		if up == top {
			break
		}
		if _, err := os.Stat(up); err == nil {
			break
		}
		top = up
	}
	if err := os.MkdirAll(p, 0o755); err != nil {
		return err
	}
	for q := p; ; q = filepath.Dir(q) {
		if err := syncDir(filepath.Dir(q)); err != nil {
			return err
		}
		if q == top || filepath.Dir(q) == q {
			return nil
		}
	}
}

// MkdirAllScratch is MkdirAll without the syncs, for scratch directories
// whose loss in a power cut does not matter (the store's staging area,
// which it clears at start-up anyway).
func (d Dir) MkdirAllScratch(path string) error { return os.MkdirAll(d.p(path), 0o755) }

// syncDir makes a directory's entries durable. File systems that cannot
// sync a directory (EINVAL, ENOTSUP) are let through.
func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	return nil
}

// Create implements FS.
func (d Dir) Create(path string) (File, error) {
	return os.OpenFile(d.p(path), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
}

type osReader struct {
	*os.File
	size int64
}

func (r osReader) Size() int64 { return r.size }

// Open implements FS.
func (d Dir) Open(path string) (Reader, error) {
	f, err := os.Open(d.p(path))
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return osReader{f, st.Size()}, nil
}

// ReadFile implements FS.
func (d Dir) ReadFile(path string) ([]byte, error) { return os.ReadFile(d.p(path)) }

// Rename implements FS.
func (d Dir) Rename(oldpath, newpath string) error { return os.Rename(d.p(oldpath), d.p(newpath)) }

// SyncDir implements FS. On macOS Sync is F_FULLFSYNC, which also flushes
// the drive's write cache.
func (d Dir) SyncDir(path string) error { return syncDir(d.p(path)) }

// RemoveAll implements FS.
func (d Dir) RemoveAll(path string) error { return os.RemoveAll(d.p(path)) }

// ReadDir implements FS.
func (d Dir) ReadDir(path string) ([]string, error) {
	es, err := os.ReadDir(d.p(path))
	if err != nil {
		return nil, err
	}
	names := make([]string, len(es))
	for i, e := range es {
		names[i] = e.Name()
	}
	return names, nil
}

// clean normalises a slash path for the in-memory drive.
func clean(p string) string { return strings.Trim(p, "/") }

func parent(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

func notExist(op, path string) error { return &fs.PathError{Op: op, Path: path, Err: fs.ErrNotExist} }

// sortedKeys returns the map's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
