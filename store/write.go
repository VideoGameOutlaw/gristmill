package store

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"strings"
	"sync/atomic"

	"github.com/VideoGameOutlaw/gristmill/erasure"
	"github.com/VideoGameOutlaw/gristmill/vfs"
)

// --- writes ---
//
// A write stages a complete copy (shard files and xl.meta) in a temporary
// directory on every placement drive, all drives at once, and syncs it.
// Then each drive commits in three renames, each followed by a sync of the
// object directory:
//
//  1. the staged data directory moves into the object directory under a
//     fresh name (invisible: no xl.meta names it yet);
//  2. the current xl.meta, if any, is renamed to xl.meta.prev;
//  3. the staged xl.meta is renamed to xl.meta.
//
// Only when the write quorum has committed does each drive delete
// xl.meta.prev and the old data directory. A drive's xl.meta therefore
// never names a data directory that is not complete on that drive, and a
// write that stops at any point leaves on every drive either the old
// version (as xl.meta or xl.meta.prev, with its data) or the new one, so
// the old version keeps its k copies until the new one has k+1.

// PutOptions are optional checks and attributes of a PUT.
type PutOptions struct {
	ContentType string
	UserMeta    map[string]string
	// ContentMD5 and ContentSHA256, when set, must match the body or the
	// write is abandoned with ErrBadDigest.
	ContentMD5    []byte
	ContentSHA256 []byte
	// IfNoneMatchAny fails the PUT with ErrPreconditionFailed if the object
	// exists.
	IfNoneMatchAny bool
}

// staged is one drive's temporary copy of a new version.
type staged struct {
	drive     vfs.FS
	tmp       string
	ok        bool
	committed bool
}

func (s *Store) newStaging(dist []int) []*staged {
	id := hexID(randomID())
	out := make([]*staged, len(dist))
	parallel(len(dist), func(i int) {
		st := &staged{drive: s.drives[dist[i]], tmp: tmpDir + "/" + id}
		st.ok = mkdirScratch(st.drive, st.tmp+"/data") == nil
		out[i] = st
	})
	return out
}

// mkdirScratch creates a staging directory. Its entry need not survive a
// power cut: staging is cleared at start-up, and the data directory inside
// is synced before it is renamed into place. Drives that can skip the
// directory syncs for that (vfs.Dir) do.
func mkdirScratch(d vfs.FS, path string) error {
	if sd, ok := d.(interface{ MkdirAllScratch(string) error }); ok {
		return sd.MkdirAllScratch(path)
	}
	return d.MkdirAll(path)
}

func cleanup(sts []*staged) {
	parallel(len(sts), func(i int) {
		if sts[i] != nil {
			sts[i].drive.RemoveAll(sts[i].tmp)
		}
	})
}

// asyncWriter hands writes to a goroutine so that one slow drive does not
// hold up the encoder or the other drives. Write copies the buffer; the
// first error is reported by a later Write and by Finish.
type asyncWriter struct {
	f      vfs.File
	ch     chan []byte
	done   chan struct{}
	failed atomic.Bool
	err    error
}

func newAsyncWriter(f vfs.File) *asyncWriter {
	a := &asyncWriter{f: f, ch: make(chan []byte, 4), done: make(chan struct{})}
	go func() {
		defer close(a.done)
		for b := range a.ch {
			if a.err != nil {
				continue
			}
			if _, err := f.Write(b); err != nil {
				a.err = err
				a.failed.Store(true)
			}
		}
	}()
	return a
}

var errAsyncFailed = errors.New("store: earlier write to this drive failed")

func (a *asyncWriter) Write(p []byte) (int, error) {
	if a.failed.Load() {
		return 0, errAsyncFailed
	}
	a.ch <- append([]byte(nil), p...)
	return len(p), nil
}

// Finish waits for queued writes, then syncs and closes the file.
func (a *asyncWriter) Finish() error {
	close(a.ch)
	<-a.done
	err := a.err
	if err == nil {
		err = a.f.Sync()
	}
	if cerr := a.f.Close(); err == nil {
		err = cerr
	}
	return err
}

// encodePart erasure-codes r into tmp/data/part.<n> on every staged drive,
// marking failed drives. It returns the byte count and MD5.
func (s *Store) encodePart(sts []*staged, n int, r io.Reader, extra hash.Hash) (int64, []byte, error) {
	enc, err := erasure.NewEncoder(erasure.Layout{K: s.k, M: s.m, BlockSize: s.blockSize})
	if err != nil {
		return 0, nil, err
	}
	aws := make([]*asyncWriter, len(sts))
	ws := make([]io.Writer, len(sts))
	parallel(len(sts), func(i int) {
		st := sts[i]
		if !st.ok {
			return
		}
		f, err := st.drive.Create(fmt.Sprintf("%s/data/part.%d", st.tmp, n))
		if err != nil {
			st.ok = false
			return
		}
		aws[i] = newAsyncWriter(f)
	})
	for i, a := range aws {
		if a != nil {
			ws[i] = a
		}
	}
	h := md5.New()
	src := io.TeeReader(r, h)
	if extra != nil {
		src = io.TeeReader(src, extra)
	}
	size, errs, rerr := enc.Encode(src, ws)
	parallel(len(sts), func(i int) {
		if aws[i] != nil && (aws[i].Finish() != nil || errs[i] != nil) {
			sts[i].ok = false
		}
	})
	return size, h.Sum(nil), rerr
}

// stageMeta writes xl.meta into each good staging directory.
func stageMeta(sts []*staged, m *Meta) {
	parallel(len(sts), func(i int) {
		st := sts[i]
		if !st.ok {
			return
		}
		c := *m
		c.Index = i
		b, err := c.Encode()
		if err != nil || vfs.WriteFile(st.drive, st.tmp+"/"+metaFile, b) != nil {
			st.ok = false
		}
	})
}

// commit moves a staged version into the object directory (steps 1 to 3
// above). It deletes nothing that belongs to the previous version. Steps 1
// and 2 share one sync: after a crash either may be lost without harm, as
// long as both are durable before step 3 can be.
func commit(st *staged, objDir string, m *Meta, hasData bool) bool {
	d := st.drive
	_, err := d.ReadDir(objDir)
	created := errors.Is(err, fs.ErrNotExist)
	if mkdirScratch(d, objDir) != nil {
		return false
	}
	if hasData {
		data := st.tmp + "/data"
		if d.SyncDir(data) != nil || d.Rename(data, objDir+"/"+hexID(m.DataDir)) != nil {
			return false
		}
	}
	if err := d.Rename(objDir+"/"+metaFile, objDir+"/"+prevMetaFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if d.SyncDir(objDir) != nil || d.Rename(st.tmp+"/"+metaFile, objDir+"/"+metaFile) != nil || d.SyncDir(objDir) != nil {
		return false
	}
	// A new object directory is durable once its parent is synced; until
	// then a power cut loses this drive's copy, which only matters for a
	// write that has not been acknowledged yet.
	return !created || d.SyncDir(objDir[:strings.LastIndexByte(objDir, '/')]) == nil
}

// gcObjectDir removes xl.meta.prev and every data directory other than
// keep. The previous metadata goes first, so that a stop in between leaves
// no xl.meta.prev without its data. The removals are not synced: a power
// cut can undo some of them, leaving an xl.meta.prev older than the current
// version, which healing removes and which only counts if the current
// version has lost its quorum.
func gcObjectDir(d vfs.FS, objDir, keep string) {
	d.RemoveAll(objDir + "/" + prevMetaFile)
	names, _ := d.ReadDir(objDir)
	for _, n := range names {
		if n != metaFile && n != keep {
			d.RemoveAll(objDir + "/" + n)
		}
	}
}

func countOK(sts []*staged) int {
	n := 0
	for _, st := range sts {
		if st.ok {
			n++
		}
	}
	return n
}

// commitAll commits every good staged copy, all drives at once, checks the
// write quorum, and only then removes the previous version's files. The
// caller removes the staging directories.
func (s *Store) commitAll(sts []*staged, objDir string, m *Meta, hasData bool) error {
	if countOK(sts) < s.WriteQuorum() {
		return ErrWriteQuorum
	}
	parallel(len(sts), func(i int) {
		sts[i].committed = sts[i].ok && commit(sts[i], objDir, m, hasData)
	})
	n := 0
	for _, st := range sts {
		if st.committed {
			n++
		}
	}
	if n >= s.WriteQuorum() {
		keep := hexID(m.DataDir)
		parallel(len(sts), func(i int) {
			if sts[i].committed {
				gcObjectDir(sts[i].drive, objDir, keep)
			}
		})
	}
	if n < s.WriteQuorum() {
		// Not acknowledged: put the previous xl.meta back on the drives
		// that committed, so the failed write does not show up later.
		parallel(len(sts), func(i int) {
			if sts[i].committed && rollback(sts[i].drive, objDir) {
				sts[i].committed = false
			}
		})
		return ErrWriteQuorum
	}
	return nil
}

// rollback undoes step 3 and 2 of a commit on one drive. The new data
// directory stays; nothing names it, and healing or the next write
// removes it.
func rollback(d vfs.FS, objDir string) bool {
	err := d.Rename(objDir+"/"+prevMetaFile, objDir+"/"+metaFile)
	if errors.Is(err, fs.ErrNotExist) {
		err = d.RemoveAll(objDir + "/" + metaFile)
	}
	return err == nil && d.SyncDir(objDir) == nil
}

// PutObject stores r as the new version of bucket/key.
func (s *Store) PutObject(bucket, key string, r io.Reader, opt PutOptions) (ObjectInfo, error) {
	dir, err := escapeKey(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	s.buckets.RLock()
	defer s.buckets.RUnlock()
	if !s.BucketExists(bucket) {
		return ObjectInfo{}, ErrNoSuchBucket
	}
	l := s.lock(bucket, key)
	if opt.IfNoneMatchAny {
		// Fail early, before the body is read; checked again below.
		l.RLock()
		err := s.ifNoneMatch(bucket, key, nil)
		l.RUnlock()
		if err != nil {
			return ObjectInfo{}, err
		}
	}
	// The body is staged without holding the object's lock, so a slow
	// upload does not hold up reads and writes of the other keys that
	// share its lock stripe. Placement does not depend on what is stored.
	dist := s.place(bucket, key)
	sts := s.newStaging(dist)
	defer cleanup(sts)
	var sh hash.Hash
	if opt.ContentSHA256 != nil {
		sh = sha256.New()
	}
	size, sum, err := s.encodePart(sts, 1, r, sh)
	if err != nil {
		return ObjectInfo{}, err
	}
	if (opt.ContentMD5 != nil && string(opt.ContentMD5) != string(sum)) ||
		(sh != nil && string(sh.Sum(nil)) != string(opt.ContentSHA256)) {
		return ObjectInfo{}, ErrBadDigest
	}
	l.Lock()
	defer l.Unlock()
	ms, err := s.readMetas(bucket, key)
	if err != nil {
		return ObjectInfo{}, err
	}
	if opt.IfNoneMatchAny {
		if err := s.ifNoneMatch(bucket, key, ms); err != nil {
			return ObjectInfo{}, err
		}
	}
	etag := hex.EncodeToString(sum)
	m := &Meta{VersionID: randomID(), ModTime: s.clock(ms.newest() + 1), Size: size, ETag: etag, ContentType: opt.ContentType,
		UserMeta: opt.UserMeta, K: s.k, M: s.m, BlockSize: s.blockSize, Dist: dist, DataDir: randomID(),
		Parts: []Part{{Number: 1, Size: size, ETag: etag}}}
	stageMeta(sts, m)
	if err := s.commitAll(sts, bucket+"/"+dir, m, true); err != nil {
		return ObjectInfo{}, err
	}
	return infoOf(bucket, key, m), nil
}

// ifNoneMatch fails with ErrPreconditionFailed if the object exists, or
// with the read error if that cannot be decided. ms may be nil.
func (s *Store) ifNoneMatch(bucket, key string, ms *metaSet) error {
	if ms == nil {
		var err error
		if ms, err = s.readMetas(bucket, key); err != nil {
			return err
		}
	}
	_, _, err := s.pick(ms)
	switch {
	case err == nil:
		return ErrPreconditionFailed
	case errors.Is(err, ErrNoSuchKey):
		return nil
	}
	return err
}

// DeleteObject writes a delete marker. Deleting a missing key succeeds.
// An object that cannot be read can still be deleted. Healing removes
// markers once every drive has one.
func (s *Store) DeleteObject(bucket, key string) error {
	dir, err := escapeKey(key)
	if err != nil {
		return err
	}
	s.buckets.RLock()
	defer s.buckets.RUnlock()
	if !s.BucketExists(bucket) {
		return ErrNoSuchBucket
	}
	l := s.lock(bucket, key)
	l.Lock()
	defer l.Unlock()
	ms, err := s.readMetas(bucket, key)
	if err != nil {
		return err
	}
	if _, _, err := s.pick(ms); errors.Is(err, ErrNoSuchKey) {
		return nil
	}
	sts := s.newStaging(ms.dist)
	m := &Meta{VersionID: randomID(), ModTime: s.clock(ms.newest() + 1), Deleted: true, K: s.k, M: s.m, BlockSize: s.blockSize, Dist: ms.dist}
	stageMeta(sts, m)
	err = s.commitAll(sts, bucket+"/"+dir, m, false)
	cleanup(sts)
	return err
}
