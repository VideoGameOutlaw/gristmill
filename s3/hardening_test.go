package s3

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Signing details that the AWS examples do not exercise.
func TestSigV4Canonicalisation(t *testing.T) {
	// Header values are trimmed and inner runs of spaces collapsed, names
	// lower-cased; the request's own headers are left alone.
	r, _ := http.NewRequest("PUT", "http://h/mill/a%2520b", nil)
	r.Header.Set("X-AMZ-META-NOTE", "  stone   ground  ")
	r.Header.Add("X-Amz-Meta-Twice", "one")
	r.Header.Add("X-Amz-Meta-Twice", " two ")
	cr := CanonicalRequest(r, []string{"host", "x-amz-meta-note", "x-amz-meta-twice"}, unsignedPayload, "")
	want := "PUT\n/mill/a%2520b\n\nhost:h\nx-amz-meta-note:stone ground\nx-amz-meta-twice:one,two\n\nhost;x-amz-meta-note;x-amz-meta-twice\nUNSIGNED-PAYLOAD"
	if cr != want {
		t.Fatalf("canonical request\n%s\nwant\n%s", cr, want)
	}
	if got := r.Header.Get("X-Amz-Meta-Note"); got != "  stone   ground  " {
		t.Fatalf("canonicalisation changed the header to %q", got)
	}
	// S3 encodes the decoded path once: the key "a%20b" is "a%2520b" on
	// the wire and in the canonical request, never "a%252520b".
	if r.URL.Path != "/mill/a%20b" {
		t.Fatal(r.URL.Path)
	}
}

func TestSigV4Bounds(t *testing.T) {
	c, _ := newServer(t)
	c.do("PUT", "/mill", nil, nil).Body.Close()
	c.do("PUT", "/mill/k", []byte("grain"), nil).Body.Close()
	get := func(at time.Time, edit func(*http.Request)) *http.Response {
		r, _ := http.NewRequest("GET", c.base+"/mill/k", nil)
		SignRequest(r, testAccess, testSecret, "us-east-1", unsignedPayload, at)
		if edit != nil {
			edit(r)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// Fifteen minutes of skew either way, no more.
	expect(t, get(c.now.Add(14*time.Minute), nil), 200, "")
	expect(t, get(c.now.Add(-14*time.Minute), nil), 200, "")
	expect(t, get(c.now.Add(16*time.Minute), nil), 403, "RequestTimeTooSkewed")
	expect(t, get(c.now.Add(-16*time.Minute), nil), 403, "RequestTimeTooSkewed")
	// An x-amz-* header added after signing is refused, and so is a
	// changed signed one.
	expect(t, get(c.now, func(r *http.Request) { r.Header.Set("X-Amz-Meta-Added", "1") }), 403, "AccessDenied")
	expect(t, get(c.now, func(r *http.Request) { r.Header.Set("X-Amz-Date", c.now.Add(time.Second).Format(amzDateFormat)) }), 403, "SignatureDoesNotMatch")
	// SignedHeaders without host, with duplicates, or out of order.
	for _, sh := range []string{"x-amz-content-sha256;x-amz-date", "host;host;x-amz-date", "x-amz-date;host"} {
		expect(t, get(c.now, func(r *http.Request) {
			a := r.Header.Get("Authorization")
			i, j := strings.Index(a, "SignedHeaders=")+len("SignedHeaders="), strings.Index(a, ", Signature=")
			r.Header.Set("Authorization", a[:i]+sh+a[j:])
		}), 400, "AuthorizationHeaderMalformed")
	}
	// Presigned URLs: at most seven days, not from the future.
	for _, tc := range []struct {
		signedAt time.Time
		expires  time.Duration
		status   int
		code     string
	}{
		{c.now, 7 * 24 * time.Hour, 200, ""},
		{c.now, 7*24*time.Hour + time.Second, 400, "AuthorizationHeaderMalformed"},
		{c.now.Add(-2 * time.Hour), time.Hour, 403, "AccessDenied"},
		{c.now.Add(20 * time.Minute), time.Hour, 403, "RequestTimeTooSkewed"},
	} {
		u, _ := Presign("GET", c.base+"/mill/k", testAccess, testSecret, "us-east-1", tc.signedAt, tc.expires)
		resp, _ := http.Get(u)
		expect(t, resp, tc.status, tc.code)
	}
	// UNSIGNED-PAYLOAD: the body is not hashed, and that is allowed.
	r, _ := http.NewRequest("PUT", c.base+"/mill/u", strings.NewReader("any body"))
	SignRequest(r, testAccess, testSecret, "us-east-1", unsignedPayload, c.now)
	resp, _ := http.DefaultClient.Do(r)
	expect(t, resp, 200, "")
	if got := expect(t, c.do("GET", "/mill/u", nil, nil), 200, ""); got != "any body" {
		t.Fatal(got)
	}
}

// User metadata sent in signed headers must be stored as sent, not in the
// collapsed form used for signing.
func TestSignedMetadataKeepsSpaces(t *testing.T) {
	c, _ := newServer(t)
	c.do("PUT", "/mill", nil, nil).Body.Close()
	expect(t, c.do("PUT", "/mill/k", []byte("x"), map[string]string{"X-Amz-Meta-Note": "two  spaces"}), 200, "")
	resp := c.do("HEAD", "/mill/k", nil, nil)
	resp.Body.Close()
	if got := resp.Header.Get("X-Amz-Meta-Note"); got != "two  spaces" {
		t.Fatalf("metadata stored as %q", got)
	}
}

// Signed payload hashes are checked on parts and on the completion body.
func TestSignedMultipartPayloads(t *testing.T) {
	c, _ := newServer(t)
	c.do("PUT", "/mill", nil, nil).Body.Close()
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	xml.Unmarshal([]byte(expect(t, c.do("POST", "/mill/big?uploads", nil, nil), 200, "")), &init)
	part := bytes.Repeat([]byte("p"), 1000)
	r, _ := http.NewRequest("PUT", c.base+"/mill/big?partNumber=1&uploadId="+init.UploadID, bytes.NewReader(append(part[:999:999], 'q')))
	sum := sha256.Sum256(part)
	SignRequest(r, testAccess, testSecret, "us-east-1", hex.EncodeToString(sum[:]), c.now)
	resp, _ := http.DefaultClient.Do(r)
	expect(t, resp, 400, "XAmzContentSHA256Mismatch")
	resp = c.do("PUT", "/mill/big?partNumber=1&uploadId="+init.UploadID, part, nil)
	expect(t, resp, 200, "")
	etag := resp.Header.Get("ETag")
	body := `<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>` + etag + `</ETag></Part></CompleteMultipartUpload>`
	r, _ = http.NewRequest("POST", c.base+"/mill/big?uploadId="+init.UploadID, strings.NewReader(body))
	sum = sha256.Sum256([]byte(strings.Replace(body, "<PartNumber>1", "<PartNumber>2", 1)))
	SignRequest(r, testAccess, testSecret, "us-east-1", hex.EncodeToString(sum[:]), c.now)
	resp, _ = http.DefaultClient.Do(r)
	expect(t, resp, 400, "XAmzContentSHA256Mismatch")
	expect(t, c.do("POST", "/mill/big?uploadId="+init.UploadID, []byte(body), nil), 200, "")
	if got := expect(t, c.do("GET", "/mill/big", nil, nil), 200, ""); got != string(part) {
		t.Fatal("content")
	}
}

// chunkedReader hides the length so the client sends Transfer-Encoding:
// chunked.
type chunkedReader struct{ r io.Reader }

func (c chunkedReader) Read(p []byte) (int, error) { return c.r.Read(p) }

func TestRequestLimits(t *testing.T) {
	c, _ := newServer(t)
	c.srv.MaxBodySize = 5000
	c.do("PUT", "/mill", nil, nil).Body.Close()
	// A body without Content-Length is cut off at the limit.
	r, _ := http.NewRequest("PUT", c.base+"/mill/big", chunkedReader{bytes.NewReader(make([]byte, 6000))})
	SignRequest(r, testAccess, testSecret, "us-east-1", unsignedPayload, c.now)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, resp, 400, "EntityTooLarge")
	expect(t, c.do("GET", "/mill/big", nil, nil), 404, "NoSuchKey")
	expect(t, c.do("PUT", "/mill/big", make([]byte, 5001), nil), 400, "EntityTooLarge")
	expect(t, c.do("PUT", "/mill/big", make([]byte, 5000), nil), 200, "")
	// Keys longer than the limit.
	expect(t, c.do("PUT", "/mill/"+strings.Repeat("k", 1100), []byte("x"), nil), 400, "KeyTooLongError")
	// max-keys bounds.
	expect(t, c.do("GET", "/mill?list-type=2&max-keys=-1", nil, nil), 400, "InvalidArgument")
	expect(t, c.do("GET", "/mill?list-type=2&max-keys=lots", nil, nil), 400, "InvalidArgument")
	expect(t, c.do("GET", "/mill?list-type=2&max-keys=99999999999999999999", nil, nil), 400, "InvalidArgument")
	if b := expect(t, c.do("GET", "/mill?list-type=2&max-keys=5000", nil, nil), 200, ""); !strings.Contains(b, "<MaxKeys>1000</MaxKeys>") {
		t.Fatal(b)
	}
	if b := expect(t, c.do("GET", "/mill?list-type=2&max-keys=0", nil, nil), 200, ""); strings.Contains(b, "<Contents>") {
		t.Fatal(b)
	}
	// Hostile CompleteMultipartUpload bodies fail fast as MalformedXML.
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	xml.Unmarshal([]byte(expect(t, c.do("POST", "/mill/m?uploads", nil, nil), 200, "")), &init)
	deep := "<CompleteMultipartUpload>" + strings.Repeat("<a>", 100000) + strings.Repeat("</a>", 100000) + "</CompleteMultipartUpload>"
	entity := `<?xml version="1.0"?><!DOCTYPE b [<!ENTITY x "xxxxxxxx"><!ENTITY y "&x;&x;&x;&x;">]><CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>&y;</ETag></Part></CompleteMultipartUpload>`
	var many strings.Builder
	many.WriteString("<CompleteMultipartUpload>")
	for i := 1; i <= 10001; i++ {
		fmt.Fprintf(&many, "<Part><PartNumber>%d</PartNumber><ETag>e</ETag></Part>", i)
	}
	many.WriteString("</CompleteMultipartUpload>")
	for name, body := range map[string]string{"deep": deep, "entity": entity, "10001 parts": many.String(), "huge": strings.Repeat(" ", 2<<20)} {
		start := time.Now()
		resp := c.do("POST", "/mill/m?uploadId="+init.UploadID, []byte(body), nil)
		if b := read(t, resp); resp.StatusCode != 400 || !strings.Contains(b, "MalformedXML") || time.Since(start) > 5*time.Second {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	// Paths that try to climb out are just keys.
	for _, key := range []string{"../../escape", "a/../../b", "%2e%2e/c"} {
		u := c.base + "/mill/" + key
		r, _ := http.NewRequest("PUT", u, strings.NewReader("v:"+key))
		SignRequest(r, testAccess, testSecret, "us-east-1", unsignedPayload, c.now)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		expect(t, resp, 200, "")
		pu, _ := url.Parse(u)
		if got := expect(t, c.do("GET", pu.EscapedPath(), nil, nil), 200, ""); got != "v:"+key {
			t.Fatalf("%s read %q", key, got)
		}
	}
}

// An object with more than m copies gone is unreadable, not missing.
func TestDamagedObjectOverHTTP(t *testing.T) {
	c, mems := newServer(t)
	c.do("PUT", "/mill", nil, nil).Body.Close()
	c.do("PUT", "/mill/kept", []byte("kept"), nil).Body.Close()
	c.do("PUT", "/mill/gone", bytes.Repeat([]byte("x"), 3000), nil).Body.Close()
	for _, m := range mems[:3] { // 4+2 on 6 drives: every drive holds a shard
		m.RemoveAll("mill/gone")
	}
	expect(t, c.do("GET", "/mill/gone", nil, nil), 503, "SlowDown")
	resp := c.do("HEAD", "/mill/gone", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("HEAD %d", resp.StatusCode)
	}
	resp = c.do("GET", "/mill?list-type=2", nil, nil)
	body := expect(t, resp, 200, "")
	if !strings.Contains(body, "<Key>kept</Key>") || strings.Contains(body, "<Key>gone</Key>") || resp.Header.Get("X-Gristmill-Unreadable-Keys") != "1" {
		t.Fatalf("listing: %s %v", body, resp.Header)
	}
	expect(t, c.do("GET", "/mill/never", nil, nil), 404, "NoSuchKey")
	for _, m := range mems[:3] {
		m.SetOffline(true)
	}
	expect(t, c.do("GET", "/mill?list-type=2", nil, nil), 503, "SlowDown")
}
