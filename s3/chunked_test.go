package s3

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"hash/crc64"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// The worked example "Transferring Payload in Multiple Chunks" from the
// AWS documentation (Signature Calculations for the Authorization Header,
// chunked upload): a PUT of 66,560 bytes of 'a' in chunks of 65,536 and
// 1,024 bytes, typed in from the documentation.
func awsChunkedExample() (*http.Request, []byte, []string) {
	r := req("PUT", "/examplebucket/chunkObject.txt", "s3.amazonaws.com", map[string]string{
		"X-Amz-Date":                   "20130524T000000Z",
		"X-Amz-Storage-Class":          "REDUCED_REDUNDANCY",
		"Content-Encoding":             "aws-chunked",
		"Content-Length":               "66824",
		"X-Amz-Decoded-Content-Length": "66560",
		"X-Amz-Content-Sha256":         streamingSigned,
		"Authorization": "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request," +
			"SignedHeaders=content-encoding;content-length;host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-storage-class," +
			"Signature=4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9",
	})
	return r, bytes.Repeat([]byte("a"), 66560), []string{
		"ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648",
		"0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497",
		"b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9",
	}
}

func TestChunkedAWSExample(t *testing.T) {
	r, data, sigs := awsChunkedExample()
	auth, err := s3Example.Verify(r)
	if err != nil || auth.Stream == nil || auth.PayloadSHA256 != "" {
		t.Fatalf("seed signature: %v", err)
	}
	c := *auth.Stream
	for i, chunk := range [][]byte{data[:65536], data[65536:], nil} {
		if got := c.ChunkSignature(chunk); got != sigs[i] {
			t.Fatalf("chunk %d signature %s, want %s", i, got, sigs[i])
		}
	}
	c = *auth.Stream
	body := EncodeChunked(data, 65536, &c, "")
	if len(body) != 66824 {
		t.Fatalf("encoded length %d, documented 66824", len(body))
	}
	for _, s := range sigs {
		if !bytes.Contains(body, []byte("chunk-signature="+s+"\r\n")) {
			t.Fatal("encoded body lacks a documented signature")
		}
	}
	got, err := decode(r, auth, body)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("decoding the documented body: %v", err)
	}
	// Any change to one chunk breaks the chain.
	bad := bytes.Clone(body)
	bad[100] = 'b'
	if _, err := decode(r, auth, bad); !errors.Is(err, errChunkSignature) {
		t.Fatalf("altered chunk: %v", err)
	}
}

func decode(r *http.Request, auth Auth, body []byte) ([]byte, error) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	br, _, _, err := bodyReader(r, auth)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(br)
}

// CRC-64/NVME's standard check value.
func TestCRC64NVME(t *testing.T) {
	if got := crc64.Checksum([]byte("123456789"), crc64NVME); got != 0xae8b14860a799888 {
		t.Fatalf("%x", got)
	}
}

// streamPut sends an aws-chunked PUT of data the way an SDK does: hdr may
// change the headers before signing, body the encoded body after.
func (c *client) streamPut(path, mode, trailer string, data []byte, hdr func(*http.Request), body func([]byte) []byte) *http.Response {
	c.t.Helper()
	r, _ := http.NewRequest("PUT", c.base+path, nil)
	r.Header.Set("Content-Encoding", "aws-chunked")
	r.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(len(data)))
	if trailer != "" {
		r.Header.Set("X-Amz-Trailer", trailer)
	}
	if hdr != nil {
		hdr(r)
	}
	SignRequest(r, testAccess, testSecret, "us-east-1", mode, c.now)
	var signer *ChunkSigner
	if mode != streamingUnsignedTrailer {
		a := r.Header.Get("Authorization")
		amzDate := r.Header.Get("X-Amz-Date")
		signer = &ChunkSigner{Key: SigningKey(testSecret, amzDate[:8], "us-east-1", "s3"), AmzDate: amzDate,
			Scope: amzDate[:8] + "/us-east-1/s3/aws4_request", Prev: a[strings.LastIndex(a, "=")+1:]}
	}
	b := EncodeChunked(data, 8192, signer, trailer)
	if body != nil {
		b = body(b)
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	r.ContentLength = int64(len(b))
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp
}

type badStream struct {
	what   string
	status int
	code   string
	hdr    func(*http.Request)
	body   func([]byte) []byte
}

func TestStreamingUploads(t *testing.T) {
	c, _ := newServer(t)
	c.do("PUT", "/mill", nil, nil).Body.Close()
	data := bytes.Repeat([]byte("stoneground flour "), 1500) // 27,000 bytes: 4 chunks
	for _, v := range []struct{ mode, trailer string }{
		{streamingSigned, ""},
		{streamingSignedTrailer, "x-amz-checksum-crc32c"},
		{streamingSignedTrailer, "x-amz-checksum-sha256"},
		{streamingUnsignedTrailer, "x-amz-checksum-crc32"},
		{streamingUnsignedTrailer, "x-amz-checksum-crc64nvme"},
		{streamingUnsignedTrailer, "x-amz-checksum-sha1"},
	} {
		name := strings.TrimSpace(v.mode + " " + v.trailer)
		key := "/mill/" + strings.ToLower(strings.ReplaceAll(name, " ", "_"))
		resp := c.streamPut(key, v.mode, v.trailer, data, nil, nil)
		expect(t, resp, 200, "")
		if v.trailer != "" && resp.Header.Get(v.trailer) == "" {
			t.Fatalf("%s: checksum not echoed", name)
		}
		if got := expect(t, c.do("GET", key, nil, nil), 200, ""); got != string(data) {
			t.Fatalf("%s: stored %d bytes", name, len(got))
		}
		setLen := func(n string) func(*http.Request) {
			return func(r *http.Request) { r.Header.Set("X-Amz-Decoded-Content-Length", n) }
		}
		bad := []badStream{
			{"truncated", 400, "IncompleteBody", nil, func(b []byte) []byte { return b[:len(b)/2] }},
			{"decoded length too small", 400, "IncompleteBody", setLen("26999"), nil},
			{"decoded length too large", 400, "IncompleteBody", setLen("27001"), nil},
			{"garbage framing", 400, "InvalidRequest", nil, func(b []byte) []byte { return append([]byte("zz\r\n"), b...) }},
		}
		signed := v.mode != streamingUnsignedTrailer
		if signed {
			bad = append(bad, badStream{"altered chunk data", 403, "SignatureDoesNotMatch", nil, func(b []byte) []byte {
				b = bytes.Clone(b)
				b[200] ^= 1
				return b
			}})
		}
		if v.trailer != "" {
			wrongSum := badStream{"wrong trailing checksum", 400, "BadDigest", nil, func(b []byte) []byte {
				return replaceTrailer(b, v.trailer, data)
			}}
			if signed {
				// A changed checksum also breaks the trailer signature.
				wrongSum.status, wrongSum.code = 403, "SignatureDoesNotMatch"
				bad = append(bad, badStream{"wrong trailer signature", 403, "SignatureDoesNotMatch", nil, func(b []byte) []byte {
					i := bytes.Index(b, []byte("x-amz-trailer-signature:")) + len("x-amz-trailer-signature:")
					b = bytes.Clone(b)
					b[i] ^= 1
					return b
				}})
			}
			bad = append(bad, wrongSum)
		}
		for _, x := range bad {
			resp := c.streamPut("/mill/bad", v.mode, v.trailer, data, x.hdr, x.body)
			if resp.StatusCode != x.status {
				t.Errorf("%s, %s: status %d want %d", name, x.what, resp.StatusCode, x.status)
			}
			expect(t, resp, x.status, x.code)
			expect(t, c.do("GET", "/mill/bad", nil, nil), 404, "NoSuchKey")
		}
	}
}

// replaceTrailer swaps the trailing checksum for the checksum of other
// data, keeping the framing intact (unsigned trailers only check the value;
// signed ones then fail on the signature or the value, both refusals).
func replaceTrailer(b []byte, name string, data []byte) []byte {
	h, _ := checksumHash(name)
	h.Write(append(bytes.Clone(data), 'x'))
	i := bytes.Index(b, []byte(name+":")) + len(name) + 1
	j := i + bytes.Index(b[i:], []byte("\r\n"))
	out := append(bytes.Clone(b[:i]), base64.StdEncoding.EncodeToString(h.Sum(nil))...)
	return append(out, b[j:]...)
}

// Streaming parts, header checksums on plain bodies, and refusals that
// need no body.
func TestStreamingPartsAndChecksumHeaders(t *testing.T) {
	c, _ := newServer(t)
	c.do("PUT", "/mill", nil, nil).Body.Close()
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	xmlBody := expect(t, c.do("POST", "/mill/big?uploads", nil, nil), 200, "")
	init.UploadID = xmlBody[strings.Index(xmlBody, "<UploadId>")+10 : strings.Index(xmlBody, "</UploadId>")]
	part := bytes.Repeat([]byte("p"), 20000)
	resp := c.streamPut("/mill/big?partNumber=1&uploadId="+init.UploadID, streamingUnsignedTrailer, "x-amz-checksum-crc32", part, nil, nil)
	expect(t, resp, 200, "")
	etag := resp.Header.Get("ETag")
	resp = c.streamPut("/mill/big?partNumber=2&uploadId="+init.UploadID, streamingSigned, "", []byte("end"), nil, nil)
	expect(t, resp, 200, "")
	body := `<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>` + etag + `</ETag><ChecksumCRC32>x</ChecksumCRC32></Part>` +
		`<Part><PartNumber>2</PartNumber><ETag>` + resp.Header.Get("ETag") + `</ETag></Part></CompleteMultipartUpload>`
	expect(t, c.do("POST", "/mill/big?uploadId="+init.UploadID, []byte(body), nil), 200, "")
	if got := expect(t, c.do("GET", "/mill/big", nil, nil), 200, ""); got != string(part)+"end" {
		t.Fatal("multipart content")
	}
	// A plain body with an x-amz-checksum header is checked too.
	sum := sha256.Sum256([]byte("grain"))
	b64 := base64.StdEncoding.EncodeToString(sum[:])
	resp = c.do("PUT", "/mill/h", []byte("grain"), map[string]string{"X-Amz-Checksum-Sha256": b64})
	expect(t, resp, 200, "")
	if resp.Header.Get("X-Amz-Checksum-Sha256") != b64 {
		t.Fatal("checksum not echoed")
	}
	expect(t, c.do("PUT", "/mill/h2", []byte("grain"), map[string]string{"X-Amz-Checksum-Sha256": base64.StdEncoding.EncodeToString(make([]byte, 32))}), 400, "BadDigest")
	expect(t, c.do("GET", "/mill/h2", nil, nil), 404, "NoSuchKey")
	expect(t, c.do("PUT", "/mill/h2", []byte("grain"), map[string]string{"X-Amz-Checksum-Md5": "x"}), 400, "InvalidRequest")
	// Unknown trailer algorithm, missing decoded length, unsupported
	// streaming signature algorithm.
	resp = c.streamPut("/mill/x", streamingUnsignedTrailer, "x-amz-checksum-crc32", []byte("x"), func(r *http.Request) {
		r.Header.Set("X-Amz-Trailer", "x-amz-checksum-md5")
	}, nil)
	expect(t, resp, 400, "InvalidRequest")
	resp = c.streamPut("/mill/x", streamingSigned, "", []byte("x"), func(r *http.Request) {
		r.Header.Del("X-Amz-Decoded-Content-Length")
	}, nil)
	expect(t, resp, 411, "MissingContentLength")
	r, _ := http.NewRequest("PUT", c.base+"/mill/x", strings.NewReader("1\r\nx\r\n0\r\n\r\n"))
	SignRequest(r, testAccess, testSecret, "us-east-1", "STREAMING-AWS4-ECDSA-P256-SHA256-PAYLOAD", c.now)
	resp, _ = http.DefaultClient.Do(r)
	expect(t, resp, 501, "NotImplemented")
	// Size limits apply to the decoded stream.
	c.srv.MaxBodySize = 10000
	expect(t, c.streamPut("/mill/big2", streamingUnsignedTrailer, "x-amz-checksum-crc32", make([]byte, 10001), nil, nil), 400, "EntityTooLarge")
	expect(t, c.streamPut("/mill/big2", streamingUnsignedTrailer, "x-amz-checksum-crc32", make([]byte, 10000), nil, nil), 200, "")
	// Small chunks followed by more data are refused (S3's 8 KiB minimum).
	small := EncodeChunked(make([]byte, 100), 10, nil, "x-amz-checksum-crc32")
	expect(t, c.streamPut("/mill/small", streamingUnsignedTrailer, "x-amz-checksum-crc32", make([]byte, 100), nil, func([]byte) []byte { return small }), 400, "InvalidRequest")
	// If-None-Match: * still applies.
	inm := func(r *http.Request) { r.Header.Set("If-None-Match", "*") }
	expect(t, c.streamPut("/mill/once", streamingUnsignedTrailer, "x-amz-checksum-crc32", []byte("x"), inm, nil), 200, "")
	resp = c.streamPut("/mill/once", streamingUnsignedTrailer, "x-amz-checksum-crc32", []byte("y"), inm, nil)
	expect(t, resp, 412, "PreconditionFailed")
}

// Arbitrary bytes as an aws-chunked body: the decoder must not panic, and
// whatever it accepts must have the declared length and checksum.
func FuzzChunked(f *testing.F) {
	f.Add(EncodeChunked([]byte("hello"), 8192, nil, "x-amz-checksum-crc32"), int64(5))
	f.Add([]byte("0\r\nx-amz-checksum-crc32:AAAAAA==\r\n\r\n"), int64(0))
	f.Fuzz(func(t *testing.T, body []byte, n int64) {
		r := req("PUT", "/b/k", "h", map[string]string{"X-Amz-Content-Sha256": streamingUnsignedTrailer,
			"X-Amz-Trailer": "x-amz-checksum-crc32", "X-Amz-Decoded-Content-Length": strconv.FormatInt(n, 10)})
		got, err := decode(r, Auth{}, body)
		if err == nil && int64(len(got)) != n {
			t.Fatalf("accepted %d bytes, declared %d", len(got), n)
		}
	})
}
