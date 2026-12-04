package s3

import (
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The values in this file are the published examples from the AWS
// Signature Version 4 documentation and test suite, typed in by hand.

func TestSigningKeyExample(t *testing.T) {
	// "Examples of how to derive a signing key for Signature Version 4".
	k := SigningKey("wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "20120215", "us-east-1", "iam")
	if got := hex.EncodeToString(k); got != "f4780e2d9f65fa895f9c67b32ce1baf0b0d8a43505a000a1a9e090d414db404d" {
		t.Fatal(got)
	}
}

func req(method, target, host string, headers map[string]string) *http.Request {
	u, _ := url.Parse(target)
	r := &http.Request{Method: method, URL: u, Host: host, Header: http.Header{}}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

func at(s string) func() time.Time {
	t, _ := time.Parse(amzDateFormat, s)
	return func() time.Time { return t }
}

// get-vanilla from the SigV4 test suite: service "service", no body hash
// header.
func TestSuiteGetVanilla(t *testing.T) {
	r := req("GET", "/", "example.amazonaws.com", map[string]string{"X-Amz-Date": "20150830T123600Z"})
	cr := CanonicalRequest(r, []string{"host", "x-amz-date"}, emptySHA256, "")
	wantCR := "GET\n/\n\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\n" + emptySHA256
	if cr != wantCR {
		t.Fatalf("canonical request:\n%s", cr)
	}
	sts := StringToSign("20150830T123600Z", "20150830/us-east-1/service/aws4_request", cr)
	if !strings.HasSuffix(sts, "bb579772317eb040ac9ed261061d46c1f17a8133879d6129b6e1c25292927e63") {
		t.Fatalf("string to sign:\n%s", sts)
	}
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31")
	v := &Verifier{Keys: map[string]string{"AKIDEXAMPLE": "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}, Region: "us-east-1", Service: "service", Now: at("20150830T123600Z")}
	if _, err := v.Verify(r); err != nil {
		t.Fatal(err)
	}
}

var s3Example = &Verifier{Keys: map[string]string{"AKIAIOSFODNN7EXAMPLE": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}, Region: "us-east-1", Service: "s3", Now: at("20130524T000000Z")}

// The four header-signed examples from the S3 documentation page
// "Signature Calculations for the Authorization Header".
func TestS3DocumentationExamples(t *testing.T) {
	cases := []struct {
		name, method, target string
		headers              map[string]string
		signed, sig          string
	}{
		{"GET object", "GET", "/test.txt", map[string]string{"Range": "bytes=0-9", "X-Amz-Content-Sha256": emptySHA256},
			"host;range;x-amz-content-sha256;x-amz-date", "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"PUT object", "PUT", "/test$file.text", map[string]string{"Date": "Fri, 24 May 2013 00:00:00 GMT", "X-Amz-Storage-Class": "REDUCED_REDUNDANCY",
			"X-Amz-Content-Sha256": "44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072"},
			"date;host;x-amz-content-sha256;x-amz-date;x-amz-storage-class", "98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"},
		{"GET lifecycle", "GET", "/?lifecycle", map[string]string{"X-Amz-Content-Sha256": emptySHA256},
			"host;x-amz-content-sha256;x-amz-date", "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{"GET bucket", "GET", "/?max-keys=2&prefix=J", map[string]string{"X-Amz-Content-Sha256": emptySHA256},
			"host;x-amz-content-sha256;x-amz-date", "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.headers["X-Amz-Date"] = "20130524T000000Z"
			r := req(c.method, c.target, "examplebucket.s3.amazonaws.com", c.headers)
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders="+c.signed+",Signature="+c.sig)
			if _, err := s3Example.Verify(r); err != nil {
				t.Fatal(err)
			}
			// Any change to a signed part must break the signature.
			r.Header.Set("X-Amz-Content-Sha256", strings.Repeat("0", 64))
			if _, err := s3Example.Verify(r); !errors.Is(err, ErrSignatureMismatch) {
				t.Fatal(err)
			}
		})
	}
}

// The presigned URL example from "Authenticating Requests: Using Query
// Parameters".
func TestS3PresignedExample(t *testing.T) {
	const want = "aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
	u, err := Presign("GET", "https://examplebucket.s3.amazonaws.com/test.txt", "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", at("20130524T000000Z")(), 86400*time.Second)
	if err != nil || !strings.HasSuffix(u, "X-Amz-Signature="+want) {
		t.Fatal(u)
	}
	pu, _ := url.Parse(u)
	r := req("GET", pu.RequestURI(), pu.Host, nil)
	if _, err := s3Example.Verify(r); err != nil {
		t.Fatal(err)
	}
	late := *s3Example
	late.Now = func() time.Time { return at("20130524T000000Z")().Add(86401 * time.Second) }
	if _, err := late.Verify(r); !errors.Is(err, ErrExpired) {
		t.Fatal(err)
	}
}

// The canonical query must be sorted by name, then by value, regardless of
// the order parameters arrive in.
func TestCanonicalQuerySorted(t *testing.T) {
	if got := CanonicalQuery("prefix=J&max-keys=2&a=2&a=1&b=x+y&c=%2F", ""); got != "a=1&a=2&b=x%20y&c=%2F&max-keys=2&prefix=J" {
		t.Fatal(got)
	}
	if got := CanonicalURI("/a b/ü+$"); got != "/a%20b/%C3%BC%2B%24" {
		t.Fatal(got)
	}
}

func TestRejections(t *testing.T) {
	good := func() *http.Request {
		return req("GET", "/test.txt", "examplebucket.s3.amazonaws.com", map[string]string{"Range": "bytes=0-9", "X-Amz-Content-Sha256": emptySHA256, "X-Amz-Date": "20130524T000000Z",
			"Authorization": "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"})
	}
	skew := *s3Example
	skew.Now = func() time.Time { return at("20130524T000000Z")().Add(16 * time.Minute) }
	if _, err := skew.Verify(good()); !errors.Is(err, ErrRequestTimeSkewed) {
		t.Fatal(err)
	}
	r := good()
	r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "AKIAIOSFODNN7EXAMPLE", "AKIAOTHER", 1))
	if _, err := s3Example.Verify(r); !errors.Is(err, ErrUnknownAccessKey) {
		t.Fatal(err)
	}
	r = good()
	r.Header.Set("Range", "bytes=0-10")
	if _, err := s3Example.Verify(r); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatal(err)
	}
	r = good()
	r.Header.Set("X-Amz-Content-Sha256", "STREAMING-AWS4-ECDSA-P256-SHA256-PAYLOAD")
	if _, err := s3Example.Verify(r); !errors.Is(err, ErrUnsupportedPayload) {
		t.Fatal(err)
	}
	if _, err := s3Example.Verify(req("GET", "/", "h", nil)); !errors.Is(err, ErrMissingAuth) {
		t.Fatal(err)
	}
	for _, bad := range []string{"AWS4-HMAC-SHA256", "AWS4-HMAC-SHA256 Credential=a/b/c/d/e, SignedHeaders=host, Signature=00",
		"AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=x-amz-date;host,Signature=" + strings.Repeat("0", 64)} {
		if _, err := parseAuthorization(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func FuzzParseAuthorization(f *testing.F) {
	f.Add("AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
	f.Fuzz(func(t *testing.T, s string) {
		a, err := parseAuthorization(s)
		if err != nil {
			return
		}
		if len(a.Signature) != 64 || len(a.SignedHeaders) == 0 || a.AccessKey == "" {
			t.Fatalf("accepted incomplete header %+v", a)
		}
	})
}
