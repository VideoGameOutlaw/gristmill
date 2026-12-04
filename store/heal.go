package store

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/VideoGameOutlaw/gristmill/erasure"
	"github.com/VideoGameOutlaw/gristmill/vfs"
)

// HealResult reports what healing one object did.
type HealResult struct {
	// Repaired lists the shard positions rewritten (shard files and/or
	// xl.meta).
	Repaired []int
	// Offline counts placement drives that could not be reached.
	Offline int
	// Purged is set when delete markers (and whatever older debris was
	// under them) were removed from every drive.
	Purged bool
}

// HealObject checks every placement drive of an object and rewrites what is
// missing, stale or corrupt. With deep set, every block checksum of every
// shard file is verified (this is the scrubber); otherwise only presence and
// length are checked.
func (s *Store) HealObject(bucket, key string, deep bool) (HealResult, error) {
	var res HealResult
	dir, err := escapeKey(key)
	if err != nil {
		return res, err
	}
	s.buckets.RLock()
	defer s.buckets.RUnlock()
	if !s.BucketExists(bucket) {
		return res, ErrNoSuchBucket
	}
	l := s.lock(bucket, key)
	l.Lock()
	defer l.Unlock()
	ms, err := s.readMetas(bucket, key)
	if err != nil {
		return res, err
	}
	for _, on := range ms.online {
		if !on {
			res.Offline++
		}
	}
	objDir := bucket + "/" + dir
	v, _, err := s.pick(ms)
	if errors.Is(err, ErrReadQuorum) {
		// Including errDangling: what is left cannot be decoded, but it is
		// not removed either; a DELETE or PUT of the key replaces it.
		return res, err
	}
	if v == nil {
		// Nothing but delete markers and debris. With every drive
		// answering, none of it can ever reach quorum: remove it.
		if res.Offline == 0 && ms.unknown == 0 {
			for _, d := range ms.dist {
				s.drives[d].RemoveAll(objDir)
			}
			res.Purged = true
		}
		return res, nil
	}
	dec, err := erasure.NewDecoder(erasure.Layout{K: v.K, M: v.M, BlockSize: v.BlockSize})
	if err != nil {
		return res, err
	}
	dd := hexID(v.DataDir)
	partPath := func(objDir, data string, n int) string { return fmt.Sprintf("%s/%s/part.%d", objDir, data, n) }

	// Classify every reachable drive. A source has the chosen version (as
	// its current or previous xl.meta) and intact shards; a healthy drive
	// is a source whose current xl.meta is that version. A source that is
	// not healthy (a write stopped half way) needs only its xl.meta
	// rewritten; any other drive needs its shards rebuilt too.
	healthy := make([]bool, len(ms.dist))
	source := make([]bool, len(ms.dist))
	var targets, rebuild []int
	for i, d := range ms.dist {
		if !ms.online[i] {
			continue
		}
		ok := ms.holds(i, v)
		if ok && !v.Deleted {
			for _, p := range v.Parts {
				if !s.shardOK(s.drives[d], partPath(objDir, dd, p.Number), dec, p.Size, deep) {
					ok = false
					break
				}
			}
		}
		source[i] = ok
		healthy[i] = ok && ms.metas[i] != nil && ms.metas[i].sameVersion(v)
		if !healthy[i] {
			targets = append(targets, i)
			if !ok {
				rebuild = append(rebuild, i)
			}
		}
	}

	if len(targets) > 0 {
		sts := make([]*staged, len(ms.dist))
		id := hexID(randomID())
		for _, t := range targets {
			st := &staged{drive: s.drives[ms.dist[t]], tmp: tmpDir + "/" + id}
			st.ok = mkdirScratch(st.drive, st.tmp+"/data") == nil
			sts[t] = st
		}
		if !v.Deleted && len(rebuild) > 0 {
			for _, p := range v.Parts {
				readers := make([]io.ReaderAt, len(ms.dist))
				for i, d := range ms.dist {
					if source[i] {
						if r, err := s.drives[d].Open(partPath(objDir, dd, p.Number)); err == nil {
							readers[i] = r
							defer r.Close()
						}
					}
				}
				ws := make([]io.Writer, len(ms.dist))
				files := make([]vfs.File, len(ms.dist))
				var live []int
				for _, t := range rebuild {
					if !sts[t].ok {
						continue
					}
					f, err := sts[t].drive.Create(fmt.Sprintf("%s/data/part.%d", sts[t].tmp, p.Number))
					if err != nil {
						sts[t].ok = false
						continue
					}
					ws[t], files[t] = f, f
					live = append(live, t)
				}
				if err := dec.Rebuild(readers, p.Size, live, ws); err != nil {
					for _, t := range targets {
						sts[t].drive.RemoveAll(sts[t].tmp)
					}
					return res, fmt.Errorf("heal %s/%s: %w", bucket, key, ErrReadQuorum)
				}
				for _, t := range live {
					if files[t].Sync() != nil || files[t].Close() != nil {
						sts[t].ok = false
					}
				}
			}
		}
		for _, t := range targets {
			st := sts[t]
			if st.ok {
				c := *v
				c.Index = t
				c.Dist = ms.dist
				b, err := c.Encode()
				withData := !v.Deleted && !source[t]
				if withData {
					// A damaged copy of the same data directory is in the way.
					st.drive.RemoveAll(objDir + "/" + dd)
				}
				if err == nil && vfs.WriteFile(st.drive, st.tmp+"/"+metaFile, b) == nil && commit(st, objDir, v, withData) {
					res.Repaired = append(res.Repaired, t)
					healthy[t] = true
				}
			}
			st.drive.RemoveAll(st.tmp)
		}
	}
	// Old versions and debris go only from drives that now hold the
	// chosen version as their current one.
	for i, d := range ms.dist {
		if healthy[i] {
			gcObjectDir(s.drives[d], objDir, dd)
		}
	}

	// A delete marker on every drive can go, and with it the object.
	if v.Deleted && res.Offline == 0 {
		all := true
		for _, h := range healthy {
			all = all && h
		}
		if all {
			for _, d := range ms.dist {
				s.drives[d].RemoveAll(objDir)
			}
			res.Purged = true
		}
	}
	return res, nil
}

// shardOK checks a shard file: present with the right length, and with deep
// set every block checksum.
func (s *Store) shardOK(d vfs.FS, path string, dec *erasure.Decoder, size int64, deep bool) bool {
	r, err := d.Open(path)
	if err != nil {
		return false
	}
	defer r.Close()
	if r.Size() != dec.L.ShardFileSize(size) {
		return false
	}
	if !deep {
		return true
	}
	return dec.VerifyShard(r, size)
}

// HealReport summarises a pass over every object.
type HealReport struct {
	Objects        int
	ShardsRepaired int
	Purged         int
	Failed         int
	Duration       time.Duration
}

// HealAll recreates missing bucket directories and heals every object
// found on any drive.
func (s *Store) HealAll(deep bool) HealReport {
	start := time.Now()
	var rep HealReport
	for _, b := range s.ListBuckets() {
		s.buckets.RLock()
		exists := s.BucketExists(b)
		if exists {
			for _, d := range s.drives {
				d.MkdirAll(b)
			}
		}
		s.buckets.RUnlock()
		if !exists {
			continue
		}
		for _, k := range s.keys(b) {
			rep.Objects++
			r, err := s.HealObject(b, k, deep)
			if err != nil {
				rep.Failed++
			}
			rep.ShardsRepaired += len(r.Repaired)
			if r.Purged {
				rep.Purged++
			}
		}
	}
	rep.Duration = time.Since(start)
	return rep
}

// StartScrubber runs a deep heal pass every interval until stop is called.
// report, if non-nil, receives each pass's result.
func (s *Store) StartScrubber(interval time.Duration, report func(HealReport)) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				r := s.HealAll(true)
				if report != nil {
					report(r)
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done); wg.Wait() }) }
}
