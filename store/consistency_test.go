package store

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VideoGameOutlaw/gristmill/vfs"
)

// With more than m copies of an object gone while every drive answers, the
// object is damaged, not absent: reads must fail with a quorum error, never
// "no such key", and a listing must not pretend the bucket is complete.
func TestDamagedObjectIsNotMissing(t *testing.T) {
	s, mems := memStore(t, 6, 4, 2, 64)
	put(t, s, "kept", []byte("still here"))
	put(t, s, "damaged", bytes.Repeat([]byte("grain "), 50))
	dir, _ := escapeKey("damaged")
	for _, d := range s.place("mill", "damaged")[:3] {
		mems[d].RemoveAll("mill/" + dir)
	}
	if _, _, err := s.GetObject("mill", "damaged"); !errors.Is(err, ErrReadQuorum) || errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("GET of a damaged object: %v", err)
	}
	if _, err := s.StatObject("mill", "damaged"); !errors.Is(err, ErrReadQuorum) {
		t.Fatalf("HEAD of a damaged object: %v", err)
	}
	res, err := s.ListObjects("mill", "", "", "", 100)
	if err != nil || len(res.Objects) != 1 || res.Objects[0].Key != "kept" || res.Unreadable != 1 {
		t.Fatalf("listing with a damaged object: %+v %v", res, err)
	}
	// Healing cannot repair it and must not delete what is left.
	if _, err := s.HealObject("mill", "damaged", true); !errors.Is(err, ErrReadQuorum) {
		t.Fatalf("heal: %v", err)
	}
	if _, err := s.StatObject("mill", "damaged"); !errors.Is(err, ErrReadQuorum) {
		t.Fatalf("after heal: %v", err)
	}
	if err := s.DeleteBucket("mill"); !errors.Is(err, ErrBucketNotEmpty) {
		t.Fatalf("delete bucket holding a damaged object: %v", err)
	}
	// A DELETE replaces it; then it is gone for good.
	if err := s.DeleteObject("mill", "damaged"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StatObject("mill", "damaged"); !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("after delete: %v", err)
	}
	// Drives that do not answer are different: the listing itself fails.
	for _, d := range s.place("mill", "kept")[:3] {
		mems[d].SetOffline(true)
	}
	if _, err := s.ListObjects("mill", "", "", "", 100); !errors.Is(err, ErrReadQuorum) {
		t.Fatalf("listing with 3 drives offline: %v", err)
	}
}

var errCrash = errors.New("crashed")

// crashFS stops every change to every drive sharing budget once budget
// changes have been made, as if the process died at that point. Reads keep
// working; nothing a dead process would do afterwards reaches the drives.
type crashFS struct {
	vfs.FS
	budget *atomic.Int64
}

func (c crashFS) tick() error {
	if c.budget.Add(-1) < 0 {
		return errCrash
	}
	return nil
}

func (c crashFS) MkdirAll(p string) error {
	if err := c.tick(); err != nil {
		return err
	}
	return c.FS.MkdirAll(p)
}

func (c crashFS) Create(p string) (vfs.File, error) {
	if err := c.tick(); err != nil {
		return nil, err
	}
	f, err := c.FS.Create(p)
	if err != nil {
		return nil, err
	}
	return crashFile{f, c}, nil
}

func (c crashFS) Rename(a, b string) error {
	if err := c.tick(); err != nil {
		return err
	}
	return c.FS.Rename(a, b)
}

func (c crashFS) RemoveAll(p string) error {
	if err := c.tick(); err != nil {
		return err
	}
	return c.FS.RemoveAll(p)
}

type crashFile struct {
	vfs.File
	c crashFS
}

func (f crashFile) Write(p []byte) (int, error) {
	if err := f.c.tick(); err != nil {
		return 0, err
	}
	return f.File.Write(p)
}

func (f crashFile) Sync() error {
	if err := f.c.tick(); err != nil {
		return err
	}
	return f.File.Sync()
}

// crashRun sets up v1 of "k" on 4+2, lets op run with a budget of changes,
// restarts the store on the same drives and checks that "k" reads as one of
// want (absent for none), then heals and checks full redundancy. It returns
// how many changes op made when not stopped.
func crashRun(t *testing.T, budget int64, op func(s *Store) error, want ...string) int64 {
	t.Helper()
	var b atomic.Int64
	b.Store(1 << 40)
	mems := make([]*vfs.Mem, 6)
	drives := make([]vfs.FS, 6)
	for i := range mems {
		mems[i] = vfs.NewMem()
		drives[i] = crashFS{mems[i], &b}
	}
	cfg := Config{Drives: drives, K: 4, M: 2, BlockSize: 64, MinPartSize: 100}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.MakeBucket("mill")
	put(t, s, "k", bytes.Repeat([]byte("old "), 60))
	start := int64(1 << 40)
	if budget >= 0 {
		start = budget
	}
	b.Store(start)
	opErr := op(s)
	used := start - b.Load()
	b.Store(1 << 40)
	s2, err := New(cfg) // restart: leftover staging is cleared
	if err != nil {
		t.Fatal(err)
	}
	read := func() string {
		data, _, err := s2.GetObject("mill", "k")
		if errors.Is(err, ErrNoSuchKey) {
			return absent
		}
		if err != nil {
			t.Fatalf("crash after %d changes (op: %v): read: %v", budget, opErr, err)
		}
		return string(data)
	}
	got := read()
	ok := false
	for _, w := range want {
		ok = ok || got == w
	}
	if !ok {
		t.Fatalf("crash after %d changes: read %.20q, want one of %d values", budget, got, len(want))
	}
	if rep := s2.HealAll(true); rep.Failed > 0 {
		t.Fatalf("crash after %d changes: heal failed", budget)
	}
	if after := read(); after != got {
		t.Fatalf("crash after %d changes: healing changed the value", budget)
	}
	checkRedundancy(t, s2, mems, []string{"k"}, map[string][]string{"k": {got}})
	return used
}

// A crash at any point of an overwrite, a delete or a multipart completion
// leaves the old or the new version readable, never neither, and healing
// then restores full redundancy.
func TestCrashDuringCommit(t *testing.T) {
	old := strings.Repeat("old ", 60)
	newer := strings.Repeat("new!", 70)
	p1, p2 := bytes.Repeat([]byte("p1"), 60), []byte("tail")
	ops := map[string]struct {
		op   func(s *Store) error
		want []string
	}{
		"put": {func(s *Store) error {
			_, err := s.PutObject("mill", "k", strings.NewReader(newer), PutOptions{})
			return err
		}, []string{old, newer}},
		"delete": {func(s *Store) error { return s.DeleteObject("mill", "k") }, []string{old, absent}},
		"complete": {func(s *Store) error {
			id, err := s.NewMultipartUpload("mill", "k", PutOptions{})
			if err != nil {
				return err
			}
			var cps []CompletePart
			for i, p := range [][]byte{p1, p2} {
				e, err := s.PutObjectPart("mill", "k", id, i+1, bytes.NewReader(p), PutOptions{})
				if err != nil {
					return err
				}
				cps = append(cps, CompletePart{i + 1, e})
			}
			_, err = s.CompleteMultipartUpload("mill", "k", id, cps)
			return err
		}, []string{old, string(p1) + string(p2)}},
	}
	for name, c := range ops {
		total := crashRun(t, -1, c.op, c.want...)
		for budget := int64(0); budget <= total; budget++ {
			crashRun(t, budget, c.op, c.want...)
		}
		t.Logf("%s: crashed at each of %d points", name, total+1)
	}
}

// A new version must win even if the clock now reads earlier than the
// version it replaces (clock set back, or a restart on another clock).
// With m > k a drive set can hold k copies of both, so the timestamps
// decide: on 2+4, an overwrite while 3 drives are offline reaches the
// write quorum of 3, and the 3 stale drives still hold k copies of the
// old version when they return.
func TestClockSetBack(t *testing.T) {
	mems := make([]*vfs.Mem, 6)
	drives := make([]vfs.FS, 6)
	for i := range mems {
		mems[i] = vfs.NewMem()
		drives[i] = mems[i]
	}
	at := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s, _ := New(Config{Drives: drives, K: 2, M: 4, Now: func() time.Time { return at }})
	s.MakeBucket("mill")
	put(t, s, "k", []byte("first"))
	at = at.Add(-time.Hour)
	s2, _ := New(Config{Drives: drives, K: 2, M: 4, Now: func() time.Time { return at }})
	p := s2.place("mill", "k")
	for _, d := range p[:3] {
		mems[d].SetOffline(true)
	}
	put(t, s2, "k", []byte("second"))
	for _, d := range p[:3] {
		mems[d].SetOffline(false)
	}
	if got := string(get(t, s2, "k")); got != "second" {
		t.Fatalf("read %q after an acknowledged overwrite with the clock set back", got)
	}
	for _, d := range p[3:] {
		mems[d].SetOffline(true)
	}
	if err := s2.DeleteObject("mill", "k"); err != nil {
		t.Fatal(err)
	}
	for _, d := range p[3:] {
		mems[d].SetOffline(false)
	}
	if _, err := s2.StatObject("mill", "k"); !errors.Is(err, ErrNoSuchKey) {
		t.Fatalf("delete with the clock set back: %v", err)
	}
}

// gateReader blocks its first Read until release is closed.
type gateReader struct {
	r       io.Reader
	started chan struct{}
	release chan struct{}
	runOnce sync.Once
}

func (g *gateReader) Read(p []byte) (int, error) {
	g.runOnce.Do(func() { close(g.started); <-g.release })
	return g.r.Read(p)
}

// A bucket deleted while a PUT is in flight must not come back with the
// object in it: either the deletion waits and fails (not empty), or the
// PUT fails.
func TestDeleteBucketDuringPut(t *testing.T) {
	s, _ := memStore(t, 6, 4, 2, 64)
	g := &gateReader{r: strings.NewReader("in flight"), started: make(chan struct{}), release: make(chan struct{})}
	putErr := make(chan error)
	go func() {
		_, err := s.PutObject("mill", "k", g, PutOptions{})
		putErr <- err
	}()
	<-g.started
	delErr := make(chan error)
	go func() { delErr <- s.DeleteBucket("mill") }()
	time.Sleep(50 * time.Millisecond) // let the deletion run if it can
	close(g.release)
	pe, de := <-putErr, <-delErr
	exists := s.BucketExists("mill")
	switch {
	case de == nil && (exists || pe == nil):
		t.Fatalf("bucket deleted, but exists=%v and PUT returned %v", exists, pe)
	case de != nil && pe == nil:
		if !errors.Is(de, ErrBucketNotEmpty) || string(get(t, s, "k")) != "in flight" {
			t.Fatalf("delete: %v", de)
		}
	}
}

// Deleting a bucket needs every drive: an offline drive would keep the
// bucket (and objects the others could not see) and bring it back.
func TestDeleteBucketNeedsEveryDrive(t *testing.T) {
	s, mems := memStore(t, 6, 4, 2, 64)
	put(t, s, "k", []byte("grain"))
	p := s.place("mill", "k")
	for _, d := range p[:3] {
		mems[d].SetOffline(true)
	}
	if err := s.DeleteBucket("mill"); err == nil {
		t.Fatal("bucket deleted with 3 drives offline and an object in it")
	}
	for _, d := range p[:3] {
		mems[d].SetOffline(false)
	}
	if string(get(t, s, "k")) != "grain" {
		t.Fatal("object lost")
	}
	s.DeleteObject("mill", "k")
	s.HealAll(false)
	mems[p[0]].SetOffline(true)
	if err := s.DeleteBucket("mill"); !errors.Is(err, ErrWriteQuorum) {
		t.Fatalf("delete with a drive offline: %v", err)
	}
	mems[p[0]].SetOffline(false)
	if err := s.DeleteBucket("mill"); err != nil {
		t.Fatal(err)
	}
	s.HealAll(true)
	if s.BucketExists("mill") {
		t.Fatal("deleted bucket came back")
	}
}

// failFS fails renames onto xl.meta while on is set.
type failFS struct {
	vfs.FS
	on *atomic.Bool
}

func (f failFS) Rename(a, b string) error {
	if f.on.Load() && strings.HasSuffix(b, "/"+metaFile) {
		return errors.New("injected rename failure")
	}
	return f.FS.Rename(a, b)
}

// A completion that fails to reach the write quorum leaves the upload
// usable: the client can complete it again, and abort removes everything.
func TestFailedCompletionCanBeRetried(t *testing.T) {
	var on, off atomic.Bool
	mems := make([]*vfs.Mem, 6)
	drives := make([]vfs.FS, 6)
	for i := range mems {
		mems[i] = vfs.NewMem()
		drives[i] = failFS{mems[i], &off}
	}
	s, _ := New(Config{Drives: drives, K: 4, M: 2, BlockSize: 64, MinPartSize: 100})
	s.MakeBucket("mill")
	put(t, s, "k", []byte("old"))
	// Two placement drives will fail to commit: 4 commit, one short of
	// the write quorum of 5.
	for _, d := range s.place("mill", "k")[:2] {
		s.drives[d] = failFS{mems[d], &on}
	}
	id, _ := s.NewMultipartUpload("mill", "k", PutOptions{})
	parts := [][]byte{bytes.Repeat([]byte("a"), 120), []byte("b")}
	var cps []CompletePart
	for i, p := range parts {
		e, err := s.PutObjectPart("mill", "k", id, i+1, bytes.NewReader(p), PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cps = append(cps, CompletePart{i + 1, e})
	}
	on.Store(true)
	if _, err := s.CompleteMultipartUpload("mill", "k", id, cps); !errors.Is(err, ErrWriteQuorum) {
		t.Fatalf("complete with 2 failing drives: %v", err)
	}
	if string(get(t, s, "k")) != "old" {
		t.Fatal("a failed completion changed the object")
	}
	on.Store(false)
	if _, err := s.CompleteMultipartUpload("mill", "k", id, cps); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !bytes.Equal(get(t, s, "k"), bytes.Join(parts, nil)) {
		t.Fatal("content after retry")
	}
	// Abort leaves nothing behind.
	id2, _ := s.NewMultipartUpload("mill", "k", PutOptions{})
	s.PutObjectPart("mill", "k", id2, 1, strings.NewReader("x"), PutOptions{})
	if err := s.AbortMultipartUpload("mill", "k", id2); err != nil {
		t.Fatal(err)
	}
	for i, m := range mems {
		for _, f := range m.Files() {
			if strings.Contains(f, id2) {
				t.Fatalf("drive %d keeps %s after abort", i, f)
			}
		}
	}
}

// Keys that look like paths, including ones that try to climb out, stay
// one directory name inside the bucket on a real file system, and keys
// that differ only in case stay apart even on a case-insensitive one.
func TestKeysStayInsideDrive(t *testing.T) {
	root := t.TempDir()
	drives := make([]vfs.FS, 6)
	for i := range drives {
		p := filepath.Join(root, fmt.Sprintf("drive-%d", i))
		os.MkdirAll(p, 0o755)
		drives[i] = vfs.Dir{Root: p}
	}
	s, err := New(Config{Drives: drives, K: 4, M: 2, BlockSize: 64})
	if err != nil {
		t.Fatal(err)
	}
	s.MakeBucket("mill")
	keys := []string{"../escape", "../../../../../../tmp/gristmill-escape", "/absolute/path", "a\x00b", `..\..\windows`,
		".", "..", "./.gristmill/tmp/x", ".gristmill", "a/../../..", "%2e%2e/x", "Readme", "README", "readme", "x/./y", "x//y"}
	escaped := map[string]bool{}
	for _, k := range keys {
		put(t, s, k, []byte("value of "+k))
		e, _ := escapeKey(k)
		escaped[e] = true
	}
	for _, k := range keys {
		if got := string(get(t, s, k)); got != "value of "+k {
			t.Fatalf("%q read %q", k, got)
		}
	}
	res, err := s.ListObjects("mill", "", "", "", 1000)
	if err != nil || len(res.Objects) != len(keys) {
		t.Fatalf("listed %d of %d keys: %v", len(res.Objects), len(keys), err)
	}
	names, _ := os.ReadDir(root)
	if len(names) != 6 {
		t.Fatalf("something was written next to the drives: %v", names)
	}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(root, p)
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) >= 3 && parts[1] == "mill" && !escaped[parts[2]] {
			t.Errorf("unexpected object directory %s", rel)
		}
		if len(parts) >= 2 && parts[1] != "mill" && parts[1] != sysDir {
			t.Errorf("unexpected path %s", rel)
		}
		return nil
	})
}

// countFS counts shard files open at the same time.
type countFS struct {
	vfs.FS
	open, peak *atomic.Int64
}

type countReader struct {
	vfs.Reader
	c      countFS
	closed atomic.Bool
}

func (c countFS) Open(p string) (vfs.Reader, error) {
	r, err := c.FS.Open(p)
	if err != nil {
		return nil, err
	}
	n := c.open.Add(1)
	for {
		old := c.peak.Load()
		if n <= old || c.peak.CompareAndSwap(old, n) {
			break
		}
	}
	return &countReader{Reader: r, c: c}, nil
}

func (r *countReader) Close() error {
	if !r.closed.Swap(true) {
		r.c.open.Add(-1)
	}
	return r.Reader.Close()
}

// Reading an object of many parts must not open every part's shard files
// at once: 10,000 parts would need 60,000 files on 4+2.
func TestManyPartsBoundOpenFiles(t *testing.T) {
	var open, peak atomic.Int64
	drives := make([]vfs.FS, 6)
	for i := range drives {
		drives[i] = countFS{vfs.NewMem(), &open, &peak}
	}
	s, _ := New(Config{Drives: drives, K: 4, M: 2, BlockSize: 64, MinPartSize: 1})
	s.MakeBucket("mill")
	id, _ := s.NewMultipartUpload("mill", "many", PutOptions{})
	var cps []CompletePart
	var whole []byte
	var sums [][]byte
	for n := 1; n <= 100; n++ {
		p := []byte(fmt.Sprintf("part %03d;", n))
		e, err := s.PutObjectPart("mill", "many", id, n, bytes.NewReader(p), PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		sum := md5.Sum(p)
		sums = append(sums, sum[:])
		whole = append(whole, p...)
		cps = append(cps, CompletePart{n, e})
	}
	info, err := s.CompleteMultipartUpload("mill", "many", id, cps)
	if err != nil || info.ETag != MultipartETag(sums) {
		t.Fatal(err, info.ETag)
	}
	peak.Store(0)
	if !bytes.Equal(get(t, s, "many"), whole) {
		t.Fatal("content")
	}
	if p := peak.Load(); p > 6 || open.Load() != 0 {
		t.Fatalf("%d shard files open at once, %d left open", p, open.Load())
	}
}

// A slow upload must not block reads of other keys that happen to share
// its lock stripe, and a PUT of the same key completes after it.
func TestSlowUploadDoesNotBlockOtherKeys(t *testing.T) {
	s, _ := memStore(t, 6, 4, 2, 64)
	other := ""
	for i := 0; other == ""; i++ {
		if k := fmt.Sprint("other-", i); s.lock("mill", k) == s.lock("mill", "slow") {
			other = k
		}
	}
	put(t, s, other, []byte("readable"))
	g := &gateReader{r: strings.NewReader("slow body"), started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error)
	go func() {
		_, err := s.PutObject("mill", "slow", g, PutOptions{})
		done <- err
	}()
	<-g.started
	got := make(chan string)
	go func() {
		b, _, _ := s.GetObject("mill", other)
		got <- string(b)
	}()
	select {
	case v := <-got:
		if v != "readable" {
			t.Fatalf("read %q", v)
		}
	case <-time.After(5 * time.Second):
		close(g.release)
		<-done
		t.Fatal("a GET of another key waited for a slow upload")
	}
	close(g.release)
	if err := <-done; err != nil || string(get(t, s, "slow")) != "slow body" {
		t.Fatal(err)
	}
}
