// Package store is an erasure-coded object store over a set of drives.
//
// Every object is split by package erasure into k data and m parity shard
// files, placed on k+m distinct drives chosen by a consistent-hash ring.
// Each of those drives also holds a copy of the object's metadata
// (xl.meta). Writes go to a temporary directory on every drive, are synced,
// and are then renamed into place; a write succeeds when at least the write
// quorum of drives committed it. Reads choose the newest version that k
// drives agree on and decode it, skipping shards whose checksums fail.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VideoGameOutlaw/gristmill/erasure"
	"github.com/VideoGameOutlaw/gristmill/placement"
	"github.com/VideoGameOutlaw/gristmill/vfs"
)

// Errors returned by the store. The S3 layer maps them to S3 error codes.
var (
	ErrNoSuchBucket       = errors.New("no such bucket")
	ErrBucketExists       = errors.New("bucket already exists")
	ErrBucketNotEmpty     = errors.New("bucket not empty")
	ErrInvalidBucketName  = errors.New("invalid bucket name")
	ErrNoSuchKey          = errors.New("no such key")
	ErrInvalidKey         = errors.New("invalid or too long key")
	ErrReadQuorum         = errors.New("not enough drives agree to read")
	ErrWriteQuorum        = errors.New("not enough drives to write")
	ErrBadDigest          = errors.New("content digest mismatch")
	ErrPreconditionFailed = errors.New("precondition failed")
	ErrNoSuchUpload       = errors.New("no such upload")
	ErrInvalidPart        = errors.New("invalid part")
	ErrInvalidPartOrder   = errors.New("parts not in ascending order")
	ErrEntityTooSmall     = errors.New("part smaller than the minimum")
)

const (
	sysDir   = ".gristmill"
	tmpDir   = sysDir + "/tmp"
	mpDir    = sysDir + "/multipart"
	metaFile = "xl.meta"
)

// Config configures a store.
type Config struct {
	Drives []vfs.FS
	// IDs name the drives on the placement ring; default "drive-<i>".
	IDs       []string
	K, M      int
	BlockSize int64 // default erasure.DefaultBlockSize
	// MinPartSize is the smallest allowed multipart part except the last;
	// S3 uses 5 MiB, which is the default.
	MinPartSize int64
	Now         func() time.Time
}

// Store is safe for concurrent use. Operations on one object are serialised
// by a striped lock; nothing coordinates with other processes.
type Store struct {
	drives    []vfs.FS
	ring      *placement.Ring
	k, m      int
	blockSize int64
	minPart   int64
	now       func() time.Time

	clockMu  sync.Mutex
	lastTime int64
	locks    [256]sync.RWMutex
	// buckets is held shared by every object write and exclusively by
	// bucket creation and deletion, so a write in flight cannot recreate
	// a bucket directory that is being deleted.
	buckets sync.RWMutex
}

// New opens a store. It clears leftover temporary files on every drive that
// is reachable.
func New(c Config) (*Store, error) {
	if c.K < 1 || c.M < 0 || c.K+c.M > len(c.Drives) || c.K+c.M > 256 {
		return nil, fmt.Errorf("store: %d+%d needs at least %d drives, have %d", c.K, c.M, c.K+c.M, len(c.Drives))
	}
	ids := c.IDs
	if ids == nil {
		for i := range c.Drives {
			ids = append(ids, fmt.Sprintf("drive-%d", i))
		}
	}
	ring, err := placement.New(ids)
	if err != nil {
		return nil, err
	}
	s := &Store{drives: c.Drives, ring: ring, k: c.K, m: c.M, blockSize: c.BlockSize, minPart: c.MinPartSize, now: c.Now}
	if s.blockSize == 0 {
		s.blockSize = erasure.DefaultBlockSize
	}
	if s.minPart == 0 {
		s.minPart = 5 << 20
	}
	if s.now == nil {
		s.now = time.Now
	}
	for _, d := range s.drives {
		d.RemoveAll(tmpDir)
		d.MkdirAll(tmpDir)
		d.MkdirAll(mpDir)
	}
	return s, nil
}

// K returns the number of data shards per object.
func (s *Store) K() int { return s.k }

// M returns the number of parity shards per object.
func (s *Store) M() int { return s.m }

// WriteQuorum is the number of drives that must commit a write: k+1, so
// that two acknowledged writes always share a drive and a version that has
// lost one committed copy can still be read, capped at k+m.
func (s *Store) WriteQuorum() int { return min(s.k+1, s.k+s.m) }

// ObjectInfo describes an object version.
type ObjectInfo struct {
	Bucket, Key  string
	Size         int64
	ETag         string
	ContentType  string
	UserMeta     map[string]string
	ModTime      time.Time
	Parts        int
	DeleteMarker bool
}

func infoOf(bucket, key string, m *Meta) ObjectInfo {
	return ObjectInfo{Bucket: bucket, Key: key, Size: m.Size, ETag: m.ETag, ContentType: m.ContentType,
		UserMeta: m.UserMeta, ModTime: time.Unix(0, m.ModTime).UTC(), Parts: len(m.Parts), DeleteMarker: m.Deleted}
}

var bucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// ValidBucketName applies S3's naming rules (lower case, 3 to 63 characters,
// no "..", not an IP address).
func ValidBucketName(b string) bool {
	if !bucketRE.MatchString(b) || strings.Contains(b, "..") {
		return false
	}
	return !regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`).MatchString(b)
}

// escapeKey turns an object key into one directory name: bytes outside
// [a-z0-9-_.~] become %XX, and so does a leading dot. Upper-case letters
// are escaped too, because macOS and Windows file systems are usually case
// insensitive: "Map" and "map" must not share a directory. The name
// contains no '/', no NUL and never starts with '.', so it cannot leave
// the bucket directory.
func escapeKey(key string) (string, error) {
	if key == "" {
		return "", ErrInvalidKey
	}
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '~' || (c == '.' && i > 0)
		if ok {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	if b.Len() > 255 {
		return "", ErrInvalidKey
	}
	return b.String(), nil
}

func unescapeKey(name string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		if name[i] != '%' {
			b.WriteByte(name[i])
			continue
		}
		if i+2 >= len(name) {
			return "", false
		}
		v, err := hex.DecodeString(name[i+1 : i+3])
		if err != nil {
			return "", false
		}
		b.WriteByte(v[0])
		i += 2
	}
	return b.String(), true
}

func (s *Store) lock(bucket, key string) *sync.RWMutex {
	return &s.locks[placement.Hash(bucket+"/"+key)&255]
}

func (s *Store) place(bucket, key string) []int {
	p, _ := s.ring.Place(bucket+"/"+key, s.k+s.m)
	return p
}

// clock returns a timestamp strictly after every earlier one it returned,
// so two writes in the same nanosecond still order, and at least floor.
// Callers pass one more than the newest version already on the drives, so
// a new version sorts after the old one even if the system clock was set
// back (or the process restarted with a clock behind the data).
func (s *Store) clock(floor int64) int64 {
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	t := max(s.now().UnixNano(), s.lastTime+1, floor)
	s.lastTime = t
	return t
}

func randomID() [16]byte {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return b
}

func hexID(b [16]byte) string { return hex.EncodeToString(b[:]) }

// --- buckets ---

// bucketQuorum is how many drives must have a bucket directory for the
// bucket to exist: all but m, so that m drives may be lost or replaced.
func (s *Store) bucketQuorum() int { return len(s.drives) - s.m }

// MakeBucket creates a bucket directory on every drive; all but m drives
// must succeed.
func (s *Store) MakeBucket(bucket string) error {
	if !ValidBucketName(bucket) {
		return ErrInvalidBucketName
	}
	s.buckets.Lock()
	defer s.buckets.Unlock()
	if s.BucketExists(bucket) {
		return ErrBucketExists
	}
	ok := 0
	for _, d := range s.drives {
		if d.MkdirAll(bucket) == nil {
			ok++
		}
	}
	if ok < s.bucketQuorum() {
		return ErrWriteQuorum
	}
	return nil
}

// BucketExists reports whether the bucket exists: at least one drive has
// it and no more of the drives that answered lack it than have it. Offline
// drives are not counted, and up to m replaced (empty) drives are outvoted.
func (s *Store) BucketExists(bucket string) bool {
	if !ValidBucketName(bucket) {
		return false
	}
	have, lack := 0, 0
	for _, d := range s.drives {
		_, err := d.ReadDir(bucket)
		switch {
		case err == nil:
			have++
		case errors.Is(err, fs.ErrNotExist):
			lack++
		}
	}
	return have > 0 && have >= lack
}

// ListBuckets returns the buckets that exist, sorted.
func (s *Store) ListBuckets() []string {
	seen := map[string]bool{}
	for _, d := range s.drives {
		names, _ := d.ReadDir("")
		for _, n := range names {
			seen[n] = true
		}
	}
	var out []string
	for n := range seen {
		if s.BucketExists(n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// DeleteBucket removes an empty bucket. Every drive must answer: a drive
// that is offline during the deletion would keep its directory and could
// vote the bucket back into existence when it returns. A bucket holding an
// object that cannot be read (fewer than k copies left) is not empty.
func (s *Store) DeleteBucket(bucket string) error {
	s.buckets.Lock()
	defer s.buckets.Unlock()
	if !s.BucketExists(bucket) {
		return ErrNoSuchBucket
	}
	for _, d := range s.drives {
		if _, err := d.ReadDir(bucket); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return ErrWriteQuorum
		}
	}
	for _, k := range s.keys(bucket) {
		_, err := s.StatObject(bucket, k)
		switch {
		case err == nil, errors.Is(err, errDangling):
			return ErrBucketNotEmpty
		case !errors.Is(err, ErrNoSuchKey):
			return err
		}
	}
	failed := false
	for _, d := range s.drives {
		if d.RemoveAll(bucket) != nil {
			failed = true
		}
	}
	if failed {
		return ErrWriteQuorum
	}
	return nil
}

// --- metadata quorum ---

// errDangling is a read quorum error where every placement drive answered
// and some copies of the object remain, but too few to decode: the object
// exists in some form but cannot be read. It is not a "no such key".
var errDangling = fmt.Errorf("%w: fewer than k copies of the object remain", ErrReadQuorum)

// prevMetaFile is the copy of the previous version's xl.meta that a write
// keeps on each drive until the new version is on the write quorum, so a
// write that dies half way through its commit leaves the old version
// readable.
const prevMetaFile = metaFile + ".prev"

// metaSet is what the placement drives say about one object.
type metaSet struct {
	dist    []int
	metas   []*Meta // current version by shard position; nil if absent, unreadable or misplaced
	prev    []*Meta // previous version kept during a commit, or nil
	unknown int     // drives that did not answer or whose xl.meta is corrupt
	online  []bool
}

// holds reports whether drive position i has version v as its current or
// its previous version.
func (ms *metaSet) holds(i int, v *Meta) bool {
	return (ms.metas[i] != nil && ms.metas[i].sameVersion(v)) || (ms.prev[i] != nil && ms.prev[i].sameVersion(v))
}

// newest returns the largest ModTime of any copy, or 0.
func (ms *metaSet) newest() int64 {
	var t int64
	for i := range ms.metas {
		for _, m := range []*Meta{ms.metas[i], ms.prev[i]} {
			if m != nil {
				t = max(t, m.ModTime)
			}
		}
	}
	return t
}

// parallel runs f(0) ... f(n-1) concurrently and waits for all of them.
func parallel(n int, f func(i int)) {
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			f(i)
		}()
	}
	wg.Wait()
}

func (s *Store) readMetas(bucket, key string) (*metaSet, error) {
	dir, err := escapeKey(key)
	if err != nil {
		return nil, err
	}
	ms := &metaSet{dist: s.place(bucket, key)}
	n := len(ms.dist)
	ms.metas, ms.prev, ms.online = make([]*Meta, n), make([]*Meta, n), make([]bool, n)
	unknown := make([]bool, n)
	decode := func(b []byte, i int) *Meta {
		m, err := DecodeMeta(b)
		if err != nil || m.Index != i || m.K != s.k || m.M != s.m {
			return nil
		}
		return m
	}
	parallel(n, func(i int) {
		d := s.drives[ms.dist[i]]
		b, err := d.ReadFile(bucket + "/" + dir + "/" + metaFile)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			ms.online[i] = true
		case err != nil:
			unknown[i] = true
			return
		default:
			ms.online[i] = true
			if ms.metas[i] = decode(b, i); ms.metas[i] == nil {
				unknown[i] = true
			}
		}
		if b, err := d.ReadFile(bucket + "/" + dir + "/" + prevMetaFile); err == nil {
			ms.prev[i] = decode(b, i)
		}
	})
	for _, u := range unknown {
		if u {
			ms.unknown++
		}
	}
	return ms, nil
}

// pick chooses the version to serve. Versions (current or kept previous
// ones) are tried newest first. One held by at least k drives wins. One
// that could still reach k if every silent drive held it makes the read
// fail (it may be the latest acknowledged write). One that cannot reach k
// was never acknowledged and is skipped. A delete marker that wins means
// the object does not exist. When nothing wins but copies of an object are
// left, the read fails with errDangling rather than ErrNoSuchKey: the
// object is damaged beyond repair, not absent.
func (s *Store) pick(ms *metaSet) (*Meta, int, error) {
	var vers []*Meta
	seen := map[[16]byte]bool{}
	for i := range ms.metas {
		for _, m := range []*Meta{ms.metas[i], ms.prev[i]} {
			if m != nil && !seen[m.VersionID] {
				seen[m.VersionID] = true
				vers = append(vers, m)
			}
		}
	}
	sort.Slice(vers, func(a, b int) bool { return vers[a].newer(vers[b]) })
	remnants := false
	for _, v := range vers {
		c := 0
		for i := range ms.metas {
			if ms.holds(i, v) {
				c++
			}
		}
		if c >= s.k {
			if v.Deleted {
				return v, c, ErrNoSuchKey
			}
			return v, c, nil
		}
		if c+ms.unknown >= s.k {
			return nil, 0, ErrReadQuorum
		}
		remnants = remnants || !v.Deleted
	}
	// An acknowledged write reached at least WriteQuorum drives, so if
	// fewer drives are silent one of its copies would have been seen.
	if ms.unknown >= s.WriteQuorum() {
		return nil, 0, ErrReadQuorum
	}
	if remnants {
		return nil, 0, errDangling
	}
	return nil, 0, ErrNoSuchKey
}

// StatObject returns the current version's metadata.
func (s *Store) StatObject(bucket, key string) (ObjectInfo, error) {
	if !s.BucketExists(bucket) {
		return ObjectInfo{}, ErrNoSuchBucket
	}
	l := s.lock(bucket, key)
	l.RLock()
	defer l.RUnlock()
	ms, err := s.readMetas(bucket, key)
	if err != nil {
		return ObjectInfo{}, err
	}
	v, _, err := s.pick(ms)
	if err != nil {
		return ObjectInfo{}, err
	}
	return infoOf(bucket, key, v), nil
}

// eagerParts is the most parts whose shard files Open opens at once.
// Objects with more parts open each part's files when the read reaches it,
// so a 10,000-part object does not need (k+m) x 10,000 open files.
const eagerParts = 32

// Object is an open object version. For objects of up to eagerParts parts
// the shard files are opened by Open and stay readable even if the object
// is overwritten afterwards; larger objects open each part when reading
// reaches it, and a read that overlaps an overwrite can then fail.
type Object struct {
	Info    ObjectInfo
	meta    *Meta
	paths   []string // shard file prefix by position, or "" if not held
	drives  []vfs.FS
	readers [][]io.ReaderAt // [part][shard], for eagerly opened objects
	closers []vfs.Reader
	dec     *erasure.Decoder
	// Bad counts shards found missing or failing their checksum while
	// reading; healing repairs them.
	Bad int
}

// Open returns the current version for reading.
func (s *Store) Open(bucket, key string) (*Object, error) {
	if !s.BucketExists(bucket) {
		return nil, ErrNoSuchBucket
	}
	l := s.lock(bucket, key)
	l.RLock()
	defer l.RUnlock()
	ms, err := s.readMetas(bucket, key)
	if err != nil {
		return nil, err
	}
	v, _, err := s.pick(ms)
	if err != nil {
		return nil, err
	}
	dec, err := erasure.NewDecoder(erasure.Layout{K: v.K, M: v.M, BlockSize: v.BlockSize})
	if err != nil {
		return nil, err
	}
	o := &Object{Info: infoOf(bucket, key, v), meta: v, dec: dec, paths: make([]string, len(ms.dist)), drives: make([]vfs.FS, len(ms.dist))}
	dir, _ := escapeKey(key)
	for i, d := range ms.dist {
		if ms.holds(i, v) {
			o.paths[i] = fmt.Sprintf("%s/%s/%s/part.", bucket, dir, hexID(v.DataDir))
			o.drives[i] = s.drives[d]
		}
	}
	if len(v.Parts) <= eagerParts {
		for _, p := range v.Parts {
			o.readers = append(o.readers, o.openPart(p.Number))
		}
	}
	return o, nil
}

// openPart opens the shard files of one part; missing ones stay nil.
func (o *Object) openPart(n int) []io.ReaderAt {
	rs := make([]io.ReaderAt, len(o.paths))
	for i, p := range o.paths {
		if p == "" {
			continue
		}
		if r, err := o.drives[i].Open(p + strconv.Itoa(n)); err == nil {
			rs[i] = r
			o.closers = append(o.closers, r)
		}
	}
	return rs
}

// ReadRange writes bytes [off, off+length) of the object to w.
func (o *Object) ReadRange(off, length int64, w io.Writer) error {
	if off < 0 || length < 0 || off+length > o.Info.Size {
		return fmt.Errorf("store: range %d+%d outside object of %d bytes", off, length, o.Info.Size)
	}
	var start int64
	for i, p := range o.meta.Parts {
		lo, hi := max(off, start), min(off+length, start+p.Size)
		if lo < hi {
			var readers []io.ReaderAt
			if o.readers != nil {
				readers = o.readers[i]
			} else {
				o.Close()
				readers = o.openPart(p.Number)
			}
			bad, err := o.dec.ReadRange(readers, p.Size, lo-start, hi-lo, w)
			for _, b := range bad {
				if b {
					o.Bad++
				}
			}
			if err != nil {
				if errors.Is(err, erasure.ErrReadQuorum) {
					return ErrReadQuorum
				}
				return err
			}
		}
		start += p.Size
	}
	return nil
}

// Close releases the shard files.
func (o *Object) Close() error {
	for _, c := range o.closers {
		c.Close()
	}
	o.closers = nil
	return nil
}

// GetObject reads a whole object into memory; tests and small tools use it.
func (s *Store) GetObject(bucket, key string) ([]byte, ObjectInfo, error) {
	o, err := s.Open(bucket, key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	defer o.Close()
	var b strings.Builder
	b.Grow(int(o.Info.Size))
	if err := o.ReadRange(0, o.Info.Size, &b); err != nil {
		return nil, o.Info, err
	}
	return []byte(b.String()), o.Info, nil
}
