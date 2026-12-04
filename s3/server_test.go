package s3

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/VideoGameOutlaw/gristmill/store"
	"github.com/VideoGameOutlaw/gristmill/vfs"
)

// Made-up test credentials; they open nothing anywhere else.
const (
	testAccess = "GMTESTACCESSKEY00001"
	testSecret = "gristmill/test/secret/not/a/real/key00"
)

type client struct {
	t    *testing.T
	base string
	now  time.Time
	srv  *Server
}

func newServer(t *testing.T) (*client, []*vfs.Mem) {
	mems := make([]*vfs.Mem, 6)
	drives := make([]vfs.FS, 6)
	for i := range mems {
		mems[i] = vfs.NewMem()
		drives[i] = mems[i]
	}
	st, err := store.New(store.Config{Drives: drives, K: 4, M: 2, BlockSize: 1000, MinPartSize: 1000})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	srv := &Server{Store: st, Auth: &Verifier{Keys: map[string]string{testAccess: testSecret}, Region: "us-east-1", Service: "s3", Now: func() time.Time { return now }}}
	ts := httptest.NewServer(srv) // listens on 127.0.0.1
	t.Cleanup(ts.Close)
	return &client{t: t, base: ts.URL, now: now, srv: srv}, mems
}

// do signs and sends a request; body hash is signed unless unsigned is set.
func (c *client) do(method, path string, body []byte, hdr map[string]string) *http.Response {
	c.t.Helper()
	r, _ := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	sum := sha256.Sum256(body)
	SignRequest(r, testAccess, testSecret, "us-east-1", hex.EncodeToString(sum[:]), c.now)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp
}

func read(t *testing.T, r *http.Response) string {
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	return string(b)
}

func expect(t *testing.T, r *http.Response, status int, code string) string {
	t.Helper()
	body := read(t, r)
	if r.StatusCode != status || (code != "" && !strings.Contains(body, "<Code>"+code+"</Code>")) {
		t.Fatalf("status %d want %d %s: %s", r.StatusCode, status, code, body)
	}
	return body
}

func TestObjectLifecycle(t *testing.T) {
	c, _ := newServer(t)
	expect(t, c.do("PUT", "/mill", nil, nil), 200, "")
	expect(t, c.do("PUT", "/mill", nil, nil), 409, "BucketAlreadyOwnedByYou")
	data := make([]byte, 5000)
	rand.New(rand.NewSource(1)).Read(data)
	sum := md5.Sum(data)
	r := c.do("PUT", "/mill/grain/wheat.bin", data, map[string]string{"Content-Type": "application/x-grain", "X-Amz-Meta-Harvest": "1887",
		"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])})
	expect(t, r, 200, "")
	etag := fmt.Sprintf(`"%x"`, sum)
	if r.Header.Get("ETag") != etag {
		t.Fatal(r.Header.Get("ETag"))
	}
	r = c.do("GET", "/mill/grain/wheat.bin", nil, nil)
	if body := expect(t, r, 200, ""); body != string(data) || r.Header.Get("Content-Type") != "application/x-grain" || r.Header.Get("X-Amz-Meta-Harvest") != "1887" {
		t.Fatal("GET content or headers wrong", r.Header)
	}
	r = c.do("HEAD", "/mill/grain/wheat.bin", nil, nil)
	if expect(t, r, 200, ""); r.Header.Get("Content-Length") != "5000" || r.Header.Get("ETag") != etag {
		t.Fatal(r.Header)
	}
	// Ranges.
	for _, rc := range []struct {
		h       string
		lo, hi  int
		content string
	}{{"bytes=0-9", 0, 10, "bytes 0-9/5000"}, {"bytes=4990-", 4990, 5000, "bytes 4990-4999/5000"}, {"bytes=-3", 4997, 5000, "bytes 4997-4999/5000"}, {"bytes=999-1001", 999, 1002, "bytes 999-1001/5000"}, {"bytes=4000-9999", 4000, 5000, "bytes 4000-4999/5000"}} {
		r = c.do("GET", "/mill/grain/wheat.bin", nil, map[string]string{"Range": rc.h})
		if body := expect(t, r, 206, ""); body != string(data[rc.lo:rc.hi]) || r.Header.Get("Content-Range") != rc.content {
			t.Fatalf("%s: %q", rc.h, r.Header.Get("Content-Range"))
		}
	}
	r = c.do("GET", "/mill/grain/wheat.bin", nil, map[string]string{"Range": "bytes=5000-"})
	if expect(t, r, 416, "InvalidRange"); r.Header.Get("Content-Range") != "bytes */5000" {
		t.Fatal(r.Header)
	}
	// Conditional requests.
	r = c.do("HEAD", "/mill/grain/wheat.bin", nil, nil)
	lm := r.Header.Get("Last-Modified")
	read(t, r)
	lmt, _ := http.ParseTime(lm)
	cases := []struct {
		h      map[string]string
		status int
	}{
		{map[string]string{"If-Match": etag}, 200},
		{map[string]string{"If-Match": `"nope", ` + etag}, 200},
		{map[string]string{"If-Match": `"nope"`}, 412},
		{map[string]string{"If-None-Match": etag}, 304},
		{map[string]string{"If-None-Match": `"nope"`}, 200},
		{map[string]string{"If-Modified-Since": lm}, 304},
		{map[string]string{"If-Modified-Since": lmt.Add(-time.Second).Format(http.TimeFormat)}, 200},
		{map[string]string{"If-Unmodified-Since": lmt.Add(-time.Second).Format(http.TimeFormat)}, 412},
		{map[string]string{"If-Unmodified-Since": lm}, 200},
		// If-None-Match takes precedence over If-Modified-Since.
		{map[string]string{"If-None-Match": `"nope"`, "If-Modified-Since": lm}, 200},
		// If-Match takes precedence over If-Unmodified-Since.
		{map[string]string{"If-Match": etag, "If-Unmodified-Since": lmt.Add(-time.Second).Format(http.TimeFormat)}, 200},
	}
	for _, cs := range cases {
		r = c.do("GET", "/mill/grain/wheat.bin", nil, cs.h)
		read(t, r)
		if r.StatusCode != cs.status {
			t.Fatalf("%v: %d want %d", cs.h, r.StatusCode, cs.status)
		}
	}
	expect(t, c.do("PUT", "/mill/grain/wheat.bin", []byte("x"), map[string]string{"If-None-Match": "*"}), 412, "PreconditionFailed")
	// Content-MD5 checks.
	expect(t, c.do("PUT", "/mill/x", []byte("abc"), map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(make([]byte, 16))}), 400, "BadDigest")
	expect(t, c.do("PUT", "/mill/x", []byte("abc"), map[string]string{"Content-MD5": "not base64!"}), 400, "InvalidDigest")
	expect(t, c.do("GET", "/mill/x", nil, nil), 404, "NoSuchKey")
	expect(t, c.do("GET", "/other/x", nil, nil), 404, "NoSuchBucket")
	expect(t, c.do("DELETE", "/mill/grain/wheat.bin", nil, nil), 204, "")
	expect(t, c.do("GET", "/mill/grain/wheat.bin", nil, nil), 404, "NoSuchKey")
	expect(t, c.do("DELETE", "/mill", nil, nil), 204, "")
	body := expect(t, c.do("GET", "/", nil, nil), 200, "")
	if strings.Contains(body, "<Name>mill</Name>") {
		t.Fatal(body)
	}
}

func TestAuthFailures(t *testing.T) {
	c, _ := newServer(t)
	resp, _ := http.Get(c.base + "/")
	expect(t, resp, 403, "AccessDenied")
	// A body that does not match the signed hash is rejected and not stored.
	c.do("PUT", "/mill", nil, nil).Body.Close()
	r, _ := http.NewRequest("PUT", c.base+"/mill/k", strings.NewReader("tampered"))
	sum := sha256.Sum256([]byte("original"))
	SignRequest(r, testAccess, testSecret, "us-east-1", hex.EncodeToString(sum[:]), c.now)
	resp, _ = http.DefaultClient.Do(r)
	expect(t, resp, 400, "XAmzContentSHA256Mismatch")
	expect(t, c.do("GET", "/mill/k", nil, nil), 404, "NoSuchKey")
	r, _ = http.NewRequest("GET", c.base+"/mill/k", nil)
	SignRequest(r, testAccess, "wrong secret", "us-east-1", unsignedPayload, c.now)
	resp, _ = http.DefaultClient.Do(r)
	expect(t, resp, 403, "SignatureDoesNotMatch")
	r, _ = http.NewRequest("GET", c.base+"/", nil)
	SignRequest(r, testAccess, testSecret, "us-east-1", unsignedPayload, c.now.Add(-20*time.Minute))
	resp, _ = http.DefaultClient.Do(r)
	expect(t, resp, 403, "RequestTimeTooSkewed")
	// Presigned GET works with a plain client.
	c.do("PUT", "/mill/p", []byte("presigned grain"), nil).Body.Close()
	u, _ := Presign("GET", c.base+"/mill/p", testAccess, testSecret, "us-east-1", c.now, time.Hour)
	resp, _ = http.Get(u)
	if body := expect(t, resp, 200, ""); body != "presigned grain" {
		t.Fatal(body)
	}
	resp, _ = http.Get(strings.Replace(u, "/mill/p", "/mill/q", 1))
	expect(t, resp, 403, "SignatureDoesNotMatch")
}

func TestListObjectsV2Paging(t *testing.T) {
	c, _ := newServer(t)
	c.do("PUT", "/mill", nil, nil).Body.Close()
	keys := []string{"a.txt", "flour/fine", "flour/coarse", "flour/x/y", "grain", "sacks/1", "sacks/2", "space key", "ü"}
	for _, k := range keys {
		c.do("PUT", "/mill/"+strings.ReplaceAll(k, " ", "%20"), []byte(k), nil).Body.Close()
	}
	type result struct {
		Contents       []struct{ Key string }
		CommonPrefixes []struct{ Prefix string }
		IsTruncated    bool
		KeyCount       int
		Next           string `xml:"NextContinuationToken"`
	}
	var all []string
	token := ""
	for page := 0; page < 20; page++ {
		path := "/mill?list-type=2&max-keys=2&delimiter=/"
		if token != "" {
			path += "&continuation-token=" + token
		}
		var res result
		if err := xml.Unmarshal([]byte(expect(t, c.do("GET", path, nil, nil), 200, "")), &res); err != nil {
			t.Fatal(err)
		}
		for _, x := range res.Contents {
			all = append(all, x.Key)
		}
		for _, x := range res.CommonPrefixes {
			all = append(all, x.Prefix)
		}
		if res.KeyCount != len(res.Contents)+len(res.CommonPrefixes) {
			t.Fatal("KeyCount")
		}
		if !res.IsTruncated {
			break
		}
		token = res.Next
	}
	want := []string{"a.txt", "flour/", "grain", "sacks/", "space key", "ü"}
	sort.Strings(all)
	if fmt.Sprint(all) != fmt.Sprint(want) {
		t.Fatalf("%q", all)
	}
	var res result
	xml.Unmarshal([]byte(expect(t, c.do("GET", "/mill?list-type=2&prefix=flour/&start-after=flour/coarse", nil, nil), 200, "")), &res)
	if len(res.Contents) != 2 || res.Contents[0].Key != "flour/fine" || res.Contents[1].Key != "flour/x/y" {
		t.Fatalf("%+v", res)
	}
	body := expect(t, c.do("GET", "/mill?list-type=2&prefix=sp&encoding-type=url", nil, nil), 200, "")
	if !strings.Contains(body, "<Key>space%20key</Key>") {
		t.Fatal(body)
	}
	expect(t, c.do("GET", "/mill?list-type=2&continuation-token=%21%21", nil, nil), 400, "InvalidArgument")
}

func TestMultipartOverHTTP(t *testing.T) {
	c, _ := newServer(t)
	c.do("PUT", "/mill", nil, nil).Body.Close()
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	xml.Unmarshal([]byte(expect(t, c.do("POST", "/mill/big?uploads", nil, map[string]string{"Content-Type": "text/plain"}), 200, "")), &init)
	r := rand.New(rand.NewSource(2))
	parts := [][]byte{make([]byte, 1500), make([]byte, 1200), make([]byte, 10)}
	var xmlParts strings.Builder
	h := md5.New()
	for i, p := range parts {
		r.Read(p)
		path := fmt.Sprintf("/mill/big?partNumber=%d&uploadId=%s", i+1, init.UploadID)
		req, _ := http.NewRequest("PUT", c.base+path, bytes.NewReader(p))
		SignRequest(req, testAccess, testSecret, "us-east-1", unsignedPayload, c.now)
		resp, _ := http.DefaultClient.Do(req)
		expect(t, resp, 200, "")
		fmt.Fprintf(&xmlParts, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", i+1, resp.Header.Get("ETag"))
		s := md5.Sum(p)
		h.Write(s[:])
	}
	body := expect(t, c.do("POST", "/mill/big?uploadId="+init.UploadID, []byte("<CompleteMultipartUpload>"+xmlParts.String()+"</CompleteMultipartUpload>"), nil), 200, "")
	want := fmt.Sprintf(`"%x-3"`, h.Sum(nil))
	if !strings.Contains(body, "<ETag>&#34;"+want[1:len(want)-1]+"&#34;</ETag>") {
		t.Fatalf("%s want %s", body, want)
	}
	resp := c.do("GET", "/mill/big", nil, nil)
	if got := expect(t, resp, 200, ""); got != string(bytes.Join(parts, nil)) || resp.Header.Get("ETag") != want {
		t.Fatal("multipart content or ETag", resp.Header.Get("ETag"))
	}
	expect(t, c.do("POST", "/mill/big?uploadId="+init.UploadID, []byte("<Complete"), nil), 400, "MalformedXML")
	expect(t, c.do("DELETE", "/mill/big?uploadId="+init.UploadID, nil, nil), 404, "NoSuchUpload")
}

// Reads keep working with m drives gone, and fail with 503, not wrong
// data, beyond that.
func TestDrivesLostOverHTTP(t *testing.T) {
	c, mems := newServer(t)
	c.do("PUT", "/mill", nil, nil).Body.Close()
	data := bytes.Repeat([]byte("stoneground "), 1000)
	c.do("PUT", "/mill/k", data, nil).Body.Close()
	mems[0].SetOffline(true)
	mems[3].SetOffline(true)
	if expect(t, c.do("GET", "/mill/k", nil, nil), 200, "") != string(data) {
		t.Fatal("degraded read")
	}
	mems[4].SetOffline(true)
	expect(t, c.do("GET", "/mill/k", nil, nil), 503, "SlowDown")
}

func FuzzParseComplete(f *testing.F) {
	f.Add([]byte(`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"a"</ETag></Part></CompleteMultipartUpload>`))
	f.Fuzz(func(t *testing.T, b []byte) {
		parts, err := parseComplete(bytes.NewReader(b), "")
		if err != nil {
			return
		}
		for _, p := range parts {
			if p.Number < 1 || p.Number > 10000 {
				t.Fatal(p)
			}
		}
	})
}

func FuzzParseRange(f *testing.F) {
	f.Add("bytes=0-9", int64(100))
	f.Add("bytes=-5", int64(3))
	f.Fuzz(func(t *testing.T, h string, size int64) {
		if size < 0 {
			return
		}
		off, n, ok, sat := parseRange(h, size)
		if ok && sat && (off < 0 || n <= 0 || off+n > size) {
			t.Fatalf("%q size %d -> %d+%d", h, size, off, n)
		}
	})
}
