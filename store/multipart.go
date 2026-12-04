package store

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/VideoGameOutlaw/gristmill/vfs"
)

// Multipart uploads live under .gristmill/multipart/<upload id>/ on the
// object's placement drives: upload.json names the bucket and key, and each
// uploaded part is an erasure-coded shard file part.<n> with a small JSON
// sidecar part.<n>.json. Completing an upload renames the part files into
// a new data directory of the object, so no data is copied.

type uploadInfo struct {
	Bucket, Key string
	ContentType string
	UserMeta    map[string]string
}

type partInfo struct {
	Number int
	Size   int64
	ETag   string // hex MD5 of the part
}

var uploadIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// NewMultipartUpload starts an upload and returns its id.
func (s *Store) NewMultipartUpload(bucket, key string, opt PutOptions) (string, error) {
	if _, err := escapeKey(key); err != nil {
		return "", err
	}
	if !s.BucketExists(bucket) {
		return "", ErrNoSuchBucket
	}
	id := hexID(randomID())
	b, _ := json.Marshal(uploadInfo{Bucket: bucket, Key: key, ContentType: opt.ContentType, UserMeta: opt.UserMeta})
	ok := 0
	for _, d := range s.place(bucket, key) {
		dr := s.drives[d]
		if dr.MkdirAll(mpDir+"/"+id) == nil && vfs.WriteFile(dr, mpDir+"/"+id+"/upload.json", b) == nil {
			ok++
		}
	}
	if ok < s.WriteQuorum() {
		s.removeUpload(bucket, key, id)
		return "", ErrWriteQuorum
	}
	return id, nil
}

// upload checks that k placement drives know the upload for this object.
func (s *Store) upload(bucket, key, id string) (*uploadInfo, error) {
	if !uploadIDRE.MatchString(id) {
		return nil, ErrNoSuchUpload
	}
	var found *uploadInfo
	n := 0
	for _, d := range s.place(bucket, key) {
		b, err := s.drives[d].ReadFile(mpDir + "/" + id + "/upload.json")
		if err != nil {
			continue
		}
		var u uploadInfo
		if json.Unmarshal(b, &u) == nil && u.Bucket == bucket && u.Key == key {
			found = &u
			n++
		}
	}
	if n < s.k {
		return nil, ErrNoSuchUpload
	}
	return found, nil
}

func (s *Store) removeUpload(bucket, key, id string) {
	for _, d := range s.place(bucket, key) {
		s.drives[d].RemoveAll(mpDir + "/" + id)
	}
}

// PutObjectPart uploads part n (1 to 10000) and returns its ETag.
func (s *Store) PutObjectPart(bucket, key, id string, n int, r io.Reader, opt PutOptions) (string, error) {
	if n < 1 || n > maxParts {
		return "", ErrInvalidPart
	}
	if _, err := s.upload(bucket, key, id); err != nil {
		return "", err
	}
	// The part is staged without the object's lock (a slow upload must not
	// hold up other keys); only moving it into the upload takes the lock.
	sts := s.newStaging(s.place(bucket, key))
	var sh hash.Hash
	if opt.ContentSHA256 != nil {
		sh = sha256.New()
	}
	size, sum, err := s.encodePart(sts, n, r, sh)
	if err != nil {
		cleanup(sts)
		return "", err
	}
	if (opt.ContentMD5 != nil && string(opt.ContentMD5) != string(sum)) ||
		(sh != nil && string(sh.Sum(nil)) != string(opt.ContentSHA256)) {
		cleanup(sts)
		return "", ErrBadDigest
	}
	etag := hex.EncodeToString(sum)
	pb, _ := json.Marshal(partInfo{Number: n, Size: size, ETag: etag})
	parallel(len(sts), func(i int) {
		if sts[i].ok && vfs.WriteFile(sts[i].drive, sts[i].tmp+"/part.json", pb) != nil {
			sts[i].ok = false
		}
	})
	l := s.lock(bucket, key)
	l.Lock()
	defer l.Unlock()
	if _, err := s.upload(bucket, key, id); err != nil {
		cleanup(sts)
		return "", err
	}
	var committed atomic.Int64
	if countOK(sts) >= s.WriteQuorum() {
		parallel(len(sts), func(i int) {
			st := sts[i]
			if !st.ok {
				return
			}
			dst := fmt.Sprintf("%s/%s/part.%d", mpDir, id, n)
			if st.drive.Rename(fmt.Sprintf("%s/data/part.%d", st.tmp, n), dst) == nil &&
				st.drive.Rename(st.tmp+"/part.json", dst+".json") == nil &&
				st.drive.SyncDir(mpDir+"/"+id) == nil {
				committed.Add(1)
			}
		})
	}
	cleanup(sts)
	if committed.Load() < int64(s.WriteQuorum()) {
		return "", ErrWriteQuorum
	}
	return etag, nil
}

// CompletePart is one entry of a CompleteMultipartUpload request.
type CompletePart struct {
	Number int
	ETag   string
}

// MultipartETag is S3's ETag for a multipart object: the hex MD5 of the
// concatenated binary MD5s of the parts, then "-" and the part count.
func MultipartETag(partMD5s [][]byte) string {
	h := md5.New()
	for _, p := range partMD5s {
		h.Write(p)
	}
	return fmt.Sprintf("%s-%d", hex.EncodeToString(h.Sum(nil)), len(partMD5s))
}

// CompleteMultipartUpload assembles the listed parts into the object.
func (s *Store) CompleteMultipartUpload(bucket, key, id string, parts []CompletePart) (ObjectInfo, error) {
	dir, err := escapeKey(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	u, err := s.upload(bucket, key, id)
	if err != nil {
		return ObjectInfo{}, err
	}
	if len(parts) == 0 {
		return ObjectInfo{}, ErrInvalidPart
	}
	s.buckets.RLock()
	defer s.buckets.RUnlock()
	if !s.BucketExists(bucket) {
		return ObjectInfo{}, ErrNoSuchBucket
	}
	l := s.lock(bucket, key)
	l.Lock()
	defer l.Unlock()
	// The upload may have been completed or aborted while this call
	// waited for the lock.
	if _, err := s.upload(bucket, key, id); err != nil {
		return ObjectInfo{}, err
	}
	ms, err := s.readMetas(bucket, key)
	if err != nil {
		return ObjectInfo{}, err
	}
	dist := ms.dist
	// For each requested part, which drives hold it with the right ETag.
	has := make([][]bool, len(parts))
	var metaParts []Part
	var sums [][]byte
	var total int64
	for pi := 1; pi < len(parts); pi++ {
		if parts[pi].Number <= parts[pi-1].Number {
			return ObjectInfo{}, ErrInvalidPartOrder
		}
	}
	for pi, cp := range parts {
		want := strings.Trim(cp.ETag, `"`)
		has[pi] = make([]bool, len(dist))
		var info *partInfo
		n := 0
		for i, d := range dist {
			b, err := s.drives[d].ReadFile(fmt.Sprintf("%s/%s/part.%d.json", mpDir, id, cp.Number))
			var p partInfo
			if err != nil || json.Unmarshal(b, &p) != nil || p.ETag != want || p.Number != cp.Number {
				continue
			}
			has[pi][i] = true
			info = &p
			n++
		}
		if n < s.k {
			return ObjectInfo{}, ErrInvalidPart
		}
		if pi < len(parts)-1 && info.Size < s.minPart {
			return ObjectInfo{}, ErrEntityTooSmall
		}
		sum, _ := hex.DecodeString(info.ETag)
		sums = append(sums, sum)
		metaParts = append(metaParts, Part{Number: cp.Number, Size: info.Size, ETag: info.ETag})
		total += info.Size
	}
	m := &Meta{VersionID: randomID(), ModTime: s.clock(ms.newest() + 1), Size: total, ETag: MultipartETag(sums),
		ContentType: u.ContentType, UserMeta: u.UserMeta, K: s.k, M: s.m, BlockSize: s.blockSize,
		Dist: dist, DataDir: randomID(), Parts: metaParts}
	// Only drives holding every part take part in the commit; healing
	// fills in the others afterwards.
	tmpID := hexID(randomID())
	sts := make([]*staged, len(dist))
	for i, d := range dist {
		st := &staged{drive: s.drives[d], tmp: tmpDir + "/" + tmpID, ok: true}
		for pi := range parts {
			st.ok = st.ok && has[pi][i]
		}
		sts[i] = st
	}
	if countOK(sts) < s.WriteQuorum() {
		return ObjectInfo{}, ErrWriteQuorum
	}
	objDir := bucket + "/" + dir
	parallel(len(sts), func(i int) {
		st := sts[i]
		if !st.ok {
			return
		}
		if mkdirScratch(st.drive, st.tmp+"/data") != nil {
			st.ok = false
			return
		}
		for _, cp := range parts {
			src := fmt.Sprintf("%s/%s/part.%d", mpDir, id, cp.Number)
			if st.drive.Rename(src, fmt.Sprintf("%s/data/part.%d", st.tmp, cp.Number)) != nil {
				st.ok = false
				return
			}
		}
	})
	stageMeta(sts, m)
	if err := s.commitAll(sts, objDir, m, true); err != nil {
		// Put the parts back where they were on every drive that did not
		// commit, so the client can retry the completion.
		dd := hexID(m.DataDir)
		parallel(len(sts), func(i int) {
			st := sts[i]
			if st.committed {
				return
			}
			for _, cp := range parts {
				dst := fmt.Sprintf("%s/%s/part.%d", mpDir, id, cp.Number)
				for _, src := range []string{fmt.Sprintf("%s/data/part.%d", st.tmp, cp.Number), fmt.Sprintf("%s/%s/part.%d", objDir, dd, cp.Number)} {
					if st.drive.Rename(src, dst) == nil {
						break
					}
				}
			}
			st.drive.RemoveAll(st.tmp)
		})
		return ObjectInfo{}, err
	}
	cleanup(sts)
	s.removeUpload(bucket, key, id)
	return infoOf(bucket, key, m), nil
}

// AbortMultipartUpload discards an upload and its parts.
func (s *Store) AbortMultipartUpload(bucket, key, id string) error {
	l := s.lock(bucket, key)
	l.Lock()
	defer l.Unlock()
	if _, err := s.upload(bucket, key, id); err != nil {
		// Partly removed uploads still get cleaned up.
		if uploadIDRE.MatchString(id) {
			s.removeUpload(bucket, key, id)
		}
		return err
	}
	s.removeUpload(bucket, key, id)
	return nil
}
