package vfs

import (
	"fmt"
	"io"
	"math/rand"
	"strings"
	"sync"
	"syscall"
)

// Mem is an in-memory drive with fault injection. The zero value is not
// usable; call NewMem.
type Mem struct {
	mu    sync.Mutex
	files map[string]*memData
	dirs  map[string]bool

	offline bool
	// space is the number of bytes that may still be written, or -1.
	space int64
	torn  bool
}

type memData struct{ b []byte }

// NewMem returns an empty, healthy in-memory drive.
func NewMem() *Mem {
	return &Mem{files: map[string]*memData{}, dirs: map[string]bool{"": true}, space: -1}
}

// SetOffline makes every operation fail with ErrOffline (true) or restores
// the drive with its contents (false).
func (m *Mem) SetOffline(v bool) { m.mu.Lock(); m.offline = v; m.mu.Unlock() }

// SetSpace limits the bytes that can still be written; -1 is unlimited.
// A write that does not fit stores what fits and fails with ENOSPC.
func (m *Mem) SetSpace(n int64) { m.mu.Lock(); m.space = n; m.mu.Unlock() }

// SetTorn makes writes silently keep only the first half of each buffer
// while reporting success, like a drive that lies about completed writes.
func (m *Mem) SetTorn(v bool) { m.mu.Lock(); m.torn = v; m.mu.Unlock() }

// Wipe empties the drive, as if it had been replaced, and brings it online.
func (m *Mem) Wipe() {
	m.mu.Lock()
	m.files = map[string]*memData{}
	m.dirs = map[string]bool{"": true}
	m.offline, m.torn, m.space = false, false, -1
	m.mu.Unlock()
}

// Heal clears every fault flag but keeps the contents.
func (m *Mem) Heal() {
	m.mu.Lock()
	m.offline, m.torn, m.space = false, false, -1
	m.mu.Unlock()
}

// FlipBit flips one bit of one non-empty file whose path contains match,
// chosen by r. It returns the path, or "" if no file matched.
func (m *Mem) FlipBit(r *rand.Rand, match string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cands []string
	for _, p := range sortedKeys(m.files) {
		if strings.Contains(p, match) && len(m.files[p].b) > 0 {
			cands = append(cands, p)
		}
	}
	if len(cands) == 0 {
		return ""
	}
	p := cands[r.Intn(len(cands))]
	pos := r.Intn(len(m.files[p].b) * 8)
	// Copy first: readers that opened the file earlier keep their view.
	nb := append([]byte(nil), m.files[p].b...)
	nb[pos/8] ^= 1 << (pos % 8)
	m.files[p] = &memData{nb}
	return p
}

// Files returns every file path on the drive, sorted.
func (m *Mem) Files() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return sortedKeys(m.files)
}

func (m *Mem) check() error {
	if m.offline {
		return ErrOffline
	}
	return nil
}

// MkdirAll implements FS.
func (m *Mem) MkdirAll(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(); err != nil {
		return err
	}
	for p := clean(path); ; p = parent(p) {
		if _, ok := m.files[p]; ok {
			return fmt.Errorf("vfs: %s is a file", p)
		}
		m.dirs[p] = true
		if p == "" {
			return nil
		}
	}
}

type memFile struct {
	m    *Mem
	path string
	d    *memData
}

func (f *memFile) Write(p []byte) (int, error) {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	if err := f.m.check(); err != nil {
		return 0, err
	}
	if f.m.files[f.path] != f.d {
		return 0, fmt.Errorf("vfs: %s was removed", f.path)
	}
	keep := p
	if f.m.torn {
		keep = p[:len(p)/2]
	}
	if f.m.space >= 0 && int64(len(keep)) > f.m.space {
		f.d.b = append(f.d.b, keep[:f.m.space]...)
		f.m.space = 0
		return 0, syscall.ENOSPC
	}
	if f.m.space >= 0 {
		f.m.space -= int64(len(keep))
	}
	f.d.b = append(f.d.b, keep...)
	return len(p), nil
}

func (f *memFile) Sync() error {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	return f.m.check()
}

func (f *memFile) Close() error { return nil }

// Create implements FS.
func (m *Mem) Create(path string) (File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(); err != nil {
		return nil, err
	}
	p := clean(path)
	if !m.dirs[parent(p)] {
		return nil, notExist("create", path)
	}
	if m.dirs[p] {
		return nil, fmt.Errorf("vfs: %s is a directory", p)
	}
	d := &memData{}
	m.files[p] = d
	return &memFile{m: m, path: p, d: d}, nil
}

type memReader struct {
	m *Mem
	b []byte
}

func (r memReader) ReadAt(p []byte, off int64) (int, error) {
	r.m.mu.Lock()
	err := r.m.check()
	r.m.mu.Unlock()
	if err != nil {
		return 0, err
	}
	if off >= int64(len(r.b)) {
		return 0, io.EOF
	}
	n := copy(p, r.b[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r memReader) Size() int64  { return int64(len(r.b)) }
func (r memReader) Close() error { return nil }

// Open implements FS. The reader sees the file as it was when opened.
func (m *Mem) Open(path string) (Reader, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(); err != nil {
		return nil, err
	}
	d, ok := m.files[clean(path)]
	if !ok {
		return nil, notExist("open", path)
	}
	return memReader{m, d.b[:len(d.b):len(d.b)]}, nil
}

// ReadFile implements FS.
func (m *Mem) ReadFile(path string) ([]byte, error) {
	r, err := m.Open(path)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), r.(memReader).b...), nil
}

// SyncDir implements FS. Everything in memory is "durable" at once.
func (m *Mem) SyncDir(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(); err != nil {
		return err
	}
	if !m.dirs[clean(path)] {
		return notExist("syncdir", path)
	}
	return nil
}

// Rename implements FS.
func (m *Mem) Rename(oldpath, newpath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(); err != nil {
		return err
	}
	o, n := clean(oldpath), clean(newpath)
	if !m.dirs[parent(n)] {
		return notExist("rename", newpath)
	}
	if d, ok := m.files[o]; ok {
		if m.dirs[n] {
			return fmt.Errorf("vfs: %s is a directory", n)
		}
		delete(m.files, o)
		m.files[n] = d
		return nil
	}
	if !m.dirs[o] || o == "" {
		return notExist("rename", oldpath)
	}
	if _, ok := m.files[n]; ok || m.dirs[n] {
		return fmt.Errorf("vfs: rename %s: target exists", n)
	}
	if strings.HasPrefix(n+"/", o+"/") {
		return fmt.Errorf("vfs: rename %s into itself", o)
	}
	for _, p := range sortedKeys(m.dirs) {
		if p == o || strings.HasPrefix(p, o+"/") {
			delete(m.dirs, p)
			m.dirs[n+p[len(o):]] = true
		}
	}
	for _, p := range sortedKeys(m.files) {
		if strings.HasPrefix(p, o+"/") {
			m.files[n+p[len(o):]] = m.files[p]
			delete(m.files, p)
		}
	}
	return nil
}

// RemoveAll implements FS.
func (m *Mem) RemoveAll(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(); err != nil {
		return err
	}
	p := clean(path)
	delete(m.files, p)
	for f := range m.files {
		if p == "" || strings.HasPrefix(f, p+"/") {
			delete(m.files, f)
		}
	}
	for d := range m.dirs {
		if d != "" && (d == p || p == "" || strings.HasPrefix(d, p+"/")) {
			delete(m.dirs, d)
		}
	}
	return nil
}

// ReadDir implements FS.
func (m *Mem) ReadDir(path string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(); err != nil {
		return nil, err
	}
	p := clean(path)
	if !m.dirs[p] {
		return nil, notExist("readdir", path)
	}
	pre := p + "/"
	if p == "" {
		pre = ""
	}
	seen := map[string]bool{}
	add := func(x string) {
		if strings.HasPrefix(x, pre) && x != p {
			rest := x[len(pre):]
			if i := strings.IndexByte(rest, '/'); i >= 0 {
				rest = rest[:i]
			}
			if rest != "" {
				seen[rest] = true
			}
		}
	}
	for f := range m.files {
		add(f)
	}
	for d := range m.dirs {
		add(d)
	}
	return sortedKeys(seen), nil
}
