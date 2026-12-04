package store

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/VideoGameOutlaw/gristmill/vfs"
)

func memStore(t testing.TB, n, k, m int, block int64) (*Store, []*vfs.Mem) {
	t.Helper()
	mems := make([]*vfs.Mem, n)
	drives := make([]vfs.FS, n)
	for i := range mems {
		mems[i] = vfs.NewMem()
		drives[i] = mems[i]
	}
	s, err := New(Config{Drives: drives, K: k, M: m, BlockSize: block, MinPartSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MakeBucket("mill"); err != nil {
		t.Fatal(err)
	}
	return s, mems
}

func put(t *testing.T, s *Store, key string, data []byte) ObjectInfo {
	t.Helper()
	info, err := s.PutObject("mill", key, bytes.NewReader(data), PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func get(t *testing.T, s *Store, key string) []byte {
	t.Helper()
	b, _, err := s.GetObject("mill", key)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	return b
}

func TestPutGetOverwriteDelete(t *testing.T) {
	s, _ := memStore(t, 6, 4, 2, 64)
	data := bytes.Repeat([]byte("flour "), 100)
	info := put(t, s, "sacks/one", data)
	sum := md5.Sum(data)
	if info.ETag != fmt.Sprintf("%x", sum) || info.Size != 600 {
		t.Fatal(info)
	}
	if !bytes.Equal(get(t, s, "sacks/one"), data) {
		t.Fatal("content")
	}
	put(t, s, "sacks/one", []byte("bran"))
	if string(get(t, s, "sacks/one")) != "bran" {
		t.Fatal("overwrite")
	}
	o, _ := s.Open("mill", "sacks/one")
	var b bytes.Buffer
	o.ReadRange(1, 2, &b)
	o.Close()
	if b.String() != "ra" {
		t.Fatal(b.String())
	}
	if err := s.DeleteObject("mill", "sacks/one"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetObject("mill", "sacks/one"); !errors.Is(err, ErrNoSuchKey) {
		t.Fatal(err)
	}
	if err := s.DeleteObject("mill", "never"); err != nil {
		t.Fatal(err)
	}
	put(t, s, "empty", nil)
	if b := get(t, s, "empty"); len(b) != 0 {
		t.Fatal("empty object")
	}
	if _, err := s.PutObject("mill", "empty", bytes.NewReader(nil), PutOptions{IfNoneMatchAny: true}); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatal(err)
	}
	if _, err := s.PutObject("nope", "x", bytes.NewReader(nil), PutOptions{}); !errors.Is(err, ErrNoSuchBucket) {
		t.Fatal(err)
	}
	if _, err := s.PutObject("mill", "x", strings.NewReader("abc"), PutOptions{ContentMD5: make([]byte, 16)}); !errors.Is(err, ErrBadDigest) {
		t.Fatal(err)
	}
	if _, err := s.StatObject("mill", "x"); !errors.Is(err, ErrNoSuchKey) {
		t.Fatal("a rejected PUT left an object behind")
	}
}

func TestEscapeKey(t *testing.T) {
	for _, k := range []string{"a", ".hidden", "..", "dir/file.txt", "sp ace%", "ünï/çødé", strings.Repeat("x", 255)} {
		e, err := escapeKey(k)
		if err != nil {
			t.Fatal(k, err)
		}
		if strings.Contains(e, "/") || e == "." || e == ".." || strings.HasPrefix(e, ".") {
			t.Fatalf("%q -> %q", k, e)
		}
		if back, ok := unescapeKey(e); !ok || back != k {
			t.Fatalf("%q -> %q -> %q", k, e, back)
		}
	}
	if _, err := escapeKey(strings.Repeat("/", 100)); err == nil {
		t.Fatal("over-long escaped key accepted")
	}
}

func TestBucketRules(t *testing.T) {
	s, _ := memStore(t, 4, 2, 1, 64)
	for _, b := range []string{"ab", "Upper", "a..b", "192.168.0.1", "-ab", strings.Repeat("a", 64)} {
		if err := s.MakeBucket(b); !errors.Is(err, ErrInvalidBucketName) {
			t.Errorf("%q: %v", b, err)
		}
	}
	if err := s.MakeBucket("mill"); !errors.Is(err, ErrBucketExists) {
		t.Fatal(err)
	}
	s.MakeBucket("granary")
	if got := s.ListBuckets(); !reflect.DeepEqual(got, []string{"granary", "mill"}) {
		t.Fatal(got)
	}
	put(t, s, "x", []byte("1"))
	if err := s.DeleteBucket("mill"); !errors.Is(err, ErrBucketNotEmpty) {
		t.Fatal(err)
	}
	if err := s.DeleteBucket("granary"); err != nil || s.BucketExists("granary") {
		t.Fatal(err)
	}
}

func TestMultipart(t *testing.T) {
	s, _ := memStore(t, 7, 3, 2, 50)
	id, err := s.NewMultipartUpload("mill", "big", PutOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(4))
	parts := [][]byte{make([]byte, 130), make([]byte, 101), make([]byte, 7)}
	var cps []CompletePart
	var sums [][]byte
	for i, p := range parts {
		r.Read(p)
		n := []int{1, 4, 9}[i]
		etag, err := s.PutObjectPart("mill", "big", id, n, bytes.NewReader(p), PutOptions{})
		if err != nil {
			t.Fatal(err)
		}
		sum := md5.Sum(p)
		sums = append(sums, sum[:])
		cps = append(cps, CompletePart{n, `"` + etag + `"`})
	}
	// Uploading part 4 again replaces it.
	if _, err := s.PutObjectPart("mill", "big", id, 4, bytes.NewReader(parts[1]), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteMultipartUpload("mill", "big", id, []CompletePart{cps[1], cps[0]}); !errors.Is(err, ErrInvalidPartOrder) {
		t.Fatal(err)
	}
	if _, err := s.CompleteMultipartUpload("mill", "big", id, []CompletePart{cps[2], {10, cps[0].ETag}}); !errors.Is(err, ErrEntityTooSmall) && !errors.Is(err, ErrInvalidPart) {
		t.Fatal(err)
	}
	if _, err := s.CompleteMultipartUpload("mill", "big", id, []CompletePart{cps[2], cps[0]}); !errors.Is(err, ErrInvalidPartOrder) {
		t.Fatal(err)
	}
	info, err := s.CompleteMultipartUpload("mill", "big", id, cps)
	if err != nil {
		t.Fatal(err)
	}
	whole := bytes.Join(parts, nil)
	// The multipart ETag is not the MD5 of the whole object.
	h := md5.New()
	for _, x := range sums {
		h.Write(x)
	}
	want := fmt.Sprintf("%x-3", h.Sum(nil))
	if info.ETag != want || info.Size != int64(len(whole)) {
		t.Fatalf("etag %s want %s", info.ETag, want)
	}
	if !bytes.Equal(get(t, s, "big"), whole) {
		t.Fatal("content")
	}
	// Range across the part boundary.
	o, _ := s.Open("mill", "big")
	var b bytes.Buffer
	if err := o.ReadRange(125, 110, &b); err != nil || !bytes.Equal(b.Bytes(), whole[125:235]) {
		t.Fatal("cross-part range", err)
	}
	o.Close()
	if _, err := s.PutObjectPart("mill", "big", id, 2, strings.NewReader("x"), PutOptions{}); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatal("completed upload still accepts parts")
	}
	id2, _ := s.NewMultipartUpload("mill", "small", PutOptions{})
	s.PutObjectPart("mill", "small", id2, 1, strings.NewReader("tiny"), PutOptions{})
	s.PutObjectPart("mill", "small", id2, 2, strings.NewReader("tiny"), PutOptions{})
	e := fmt.Sprintf("%x", md5.Sum([]byte("tiny")))
	if _, err := s.CompleteMultipartUpload("mill", "small", id2, []CompletePart{{1, e}, {2, e}}); !errors.Is(err, ErrEntityTooSmall) {
		t.Fatal(err)
	}
	if err := s.AbortMultipartUpload("mill", "small", id2); err != nil {
		t.Fatal(err)
	}
	if err := s.AbortMultipartUpload("mill", "small", id2); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatal(err)
	}
}

// listModel is the straightforward definition of ListObjectsV2 paging.
func listModel(keys []string, prefix, delim, after string, max int) (objs, prefixes []string, trunc bool) {
	var entries []string // "o:" or "p:" entries in order
	seen := map[string]bool{}
	for _, k := range keys {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		e := "o:" + k
		if delim != "" {
			if i := strings.Index(k[len(prefix):], delim); i >= 0 {
				e = "p:" + k[:len(prefix)+i+len(delim)]
			}
		}
		if !seen[e] {
			seen[e] = true
			entries = append(entries, e)
		}
	}
	for _, e := range entries {
		if e[2:] <= after {
			continue
		}
		if len(objs)+len(prefixes) == max {
			return objs, prefixes, true
		}
		if e[0] == 'o' {
			objs = append(objs, e[2:])
		} else {
			prefixes = append(prefixes, e[2:])
		}
	}
	return objs, prefixes, false
}

func TestListAgainstModel(t *testing.T) {
	s, _ := memStore(t, 4, 2, 1, 64)
	r := rand.New(rand.NewSource(5))
	alphabet := []string{"a", "b", "/", "-", "é"}
	set := map[string]bool{}
	for len(set) < 60 {
		var k string
		n := 1 + r.Intn(6)
		for i := 0; i < n; i++ {
			k += alphabet[r.Intn(len(alphabet))]
		}
		set[k] = true
	}
	var keys []string
	for k := range set {
		keys = append(keys, k)
		put(t, s, k, []byte(k))
	}
	sort.Strings(keys)
	for it := 0; it < 300; it++ {
		prefix := ""
		if r.Intn(2) == 0 {
			prefix = keys[r.Intn(len(keys))][:1]
		}
		delim := []string{"", "/", "-"}[r.Intn(3)]
		max := 1 + r.Intn(7)
		// Page through everything, as a client would.
		var gotO, gotP, wantO, wantP []string
		after := ""
		for page := 0; page < 100; page++ {
			res, err := s.ListObjects("mill", prefix, delim, after, max)
			if err != nil {
				t.Fatal(err)
			}
			mo, mp, mt := listModel(keys, prefix, delim, after, max)
			var o []string
			for _, x := range res.Objects {
				o = append(o, x.Key)
			}
			if !reflect.DeepEqual(o, mo) || !reflect.DeepEqual(res.Prefixes, mp) || res.IsTruncated != mt {
				t.Fatalf("prefix %q delim %q after %q max %d:\n got %q %q %v\nwant %q %q %v", prefix, delim, after, max, o, res.Prefixes, res.IsTruncated, mo, mp, mt)
			}
			gotO, gotP = append(gotO, o...), append(gotP, res.Prefixes...)
			if !res.IsTruncated {
				break
			}
			after = res.Next
		}
		wantO, wantP, _ = listModel(keys, prefix, delim, "", 1<<30)
		if !reflect.DeepEqual(gotO, wantO) || !reflect.DeepEqual(gotP, wantP) {
			t.Fatalf("paged listing differs: %q %q vs %q %q", gotO, gotP, wantO, wantP)
		}
	}
}

func TestMetaRoundTrip(t *testing.T) {
	m := &Meta{VersionID: [16]byte{1, 2}, ModTime: 1700000000123456789, Size: 30, ETag: "abc-2", ContentType: "text/plain",
		UserMeta: map[string]string{"colour": "golden", "grain": "wheat"}, K: 4, M: 2, BlockSize: 1 << 20, Index: 3,
		Dist: []int{5, 0, 2, 7, 1, 3}, DataDir: [16]byte{9}, Parts: []Part{{1, 20, "x"}, {3, 10, "y"}}}
	b, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeMeta(b)
	if err != nil || !reflect.DeepEqual(got, m) {
		t.Fatalf("%v %+v", err, got)
	}
	for i := range b {
		c := append([]byte(nil), b...)
		c[i] ^= 4
		if _, err := DecodeMeta(c); err == nil {
			t.Fatalf("flip in byte %d not detected", i)
		}
	}
	if _, err := DecodeMeta(b[:len(b)-1]); err == nil {
		t.Fatal("truncation not detected")
	}
}

func FuzzDecodeMeta(f *testing.F) {
	m := &Meta{K: 2, M: 1, BlockSize: 64, Dist: []int{0, 1, 2}, Size: 3, Parts: []Part{{1, 3, "e"}}, UserMeta: map[string]string{"a": "b"}}
	b, _ := m.Encode()
	f.Add(b)
	f.Add([]byte("GMXL"))
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := DecodeMeta(data)
		if err != nil {
			return
		}
		again, err := m.Encode()
		if err != nil {
			t.Fatalf("decoded meta does not re-encode: %v", err)
		}
		if !bytes.Equal(again, data) {
			t.Fatalf("re-encoding differs")
		}
	})
}
