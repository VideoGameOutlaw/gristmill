package s3

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// aws-chunked bodies ("streaming" uploads). The body is a sequence of
// chunks, each "<hex size>[;chunk-signature=<sig>]\r\n<data>\r\n", ended by
// a chunk of size 0 and, in the trailer variants, trailing headers such as
// x-amz-checksum-crc32 and x-amz-trailer-signature, then an empty line.
//
// Signed chunks form a chain: chunk i's signature is the HMAC, under the
// request's signing key, of
//
//	AWS4-HMAC-SHA256-PAYLOAD\n<amz date>\n<scope>\n<previous signature>\n
//	<hex sha256 of "">\n<hex sha256 of the chunk data>
//
// where the first "previous signature" is the Authorization header's
// (the seed). A signed trailer uses
//
//	AWS4-HMAC-SHA256-TRAILER\n<amz date>\n<scope>\n<last chunk signature>\n
//	<hex sha256 of the trailing headers as "name:value\n" lines>

const (
	streamingSigned          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	streamingSignedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	streamingUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"

	// minChunk is S3's smallest chunk except the last one with data; it
	// bounds the framing overhead a client can make the server read.
	minChunk = 8 << 10
	// maxChunk bounds one chunk's declared size.
	maxChunk = 64 << 20
	// maxLine bounds a chunk header or trailer line.
	maxLine = 4096
)

// Errors of a streaming body; the server maps them to S3 error codes.
var (
	errChunkSignature   = errors.New("a chunk signature does not match")
	errIncompleteBody   = errors.New("the body ended early or does not match x-amz-decoded-content-length")
	errChunkFormat      = errors.New("malformed aws-chunked body")
	errChecksumMismatch = errors.New("the body does not match its x-amz-checksum")
	errChecksumAlgo     = errors.New("unsupported or malformed x-amz-checksum or x-amz-trailer")
)

// ChunkSigner holds what verifying a chunk signature chain needs.
type ChunkSigner struct {
	Key     []byte // the request's SigV4 signing key
	AmzDate string
	Scope   string
	Prev    string // the signature the next chunk's chains from
}

// ChunkSignature returns the signature of a chunk with the given data and
// advances the chain.
func (c *ChunkSigner) ChunkSignature(data []byte) string {
	h := sha256.Sum256(data)
	return c.next("AWS4-HMAC-SHA256-PAYLOAD", emptySHA256+"\n"+hex.EncodeToString(h[:]))
}

func (c *ChunkSigner) chunkSignatureOfHash(sum []byte) string {
	return c.next("AWS4-HMAC-SHA256-PAYLOAD", emptySHA256+"\n"+hex.EncodeToString(sum))
}

// TrailerSignature returns the signature of the trailing headers, given as
// canonical "name:value\n" lines.
func (c *ChunkSigner) TrailerSignature(canonical string) string {
	h := sha256.Sum256([]byte(canonical))
	return c.next("AWS4-HMAC-SHA256-TRAILER", hex.EncodeToString(h[:]))
}

func (c *ChunkSigner) next(alg, tail string) string {
	sig := hex.EncodeToString(hmacSHA256(c.Key, alg+"\n"+c.AmzDate+"\n"+c.Scope+"\n"+c.Prev+"\n"+tail))
	c.Prev = sig
	return sig
}

var crc64NVME = crc64.MakeTable(0x9a6c9329ac4bc9b5)

// checksumHash returns the hash for an x-amz-checksum-<algorithm> name.
func checksumHash(name string) (hash.Hash, bool) {
	switch strings.ToLower(name) {
	case "x-amz-checksum-crc32":
		return crc32.NewIEEE(), true
	case "x-amz-checksum-crc32c":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli)), true
	case "x-amz-checksum-crc64nvme":
		return crc64.New(crc64NVME), true
	case "x-amz-checksum-sha1":
		return sha1.New(), true
	case "x-amz-checksum-sha256":
		return sha256.New(), true
	}
	return nil, false
}

// checksum verifies one x-amz-checksum value against the bytes it sees.
type checksum struct {
	name string
	h    hash.Hash
	want string // base64; empty until known (a trailer)
}

func (c *checksum) ok() bool {
	got := base64.StdEncoding.EncodeToString(c.h.Sum(nil))
	return hmac.Equal([]byte(got), []byte(c.want))
}

// bodyReader returns the object bytes of a request body: decoded if it is
// aws-chunked, with chunk signatures, the decoded length and any
// x-amz-checksum (header or trailer) verified, so that a read error, not
// EOF, ends a body that fails any check. decoded is the declared object
// size, or -1 if unknown. A non-nil sum reports the verified checksum.
func bodyReader(r *http.Request, auth Auth) (body io.Reader, decoded int64, sum *checksum, err error) {
	mode := r.Header.Get("X-Amz-Content-Sha256")
	streaming := mode == streamingSigned || mode == streamingSignedTrailer || mode == streamingUnsignedTrailer
	trailerNames := r.Header.Values("X-Amz-Trailer")
	for name, vals := range r.Header {
		l := strings.ToLower(name)
		if !strings.HasPrefix(l, "x-amz-checksum-") || l == "x-amz-checksum-algorithm" || l == "x-amz-checksum-type" || l == "x-amz-checksum-mode" {
			continue
		}
		h, ok := checksumHash(l)
		if !ok || sum != nil || len(vals) != 1 {
			return nil, 0, nil, errChecksumAlgo
		}
		sum = &checksum{name: l, h: h, want: vals[0]}
	}
	if len(trailerNames) > 0 {
		names := strings.Split(strings.Join(trailerNames, ","), ",")
		if len(names) != 1 || sum != nil || mode == streamingSigned || !streaming {
			return nil, 0, nil, errChecksumAlgo
		}
		name := strings.ToLower(strings.TrimSpace(names[0]))
		h, ok := checksumHash(name)
		if !ok {
			return nil, 0, nil, errChecksumAlgo
		}
		sum = &checksum{name: name, h: h}
	}
	if (mode == streamingSignedTrailer || mode == streamingUnsignedTrailer) && (sum == nil || sum.want != "") {
		return nil, 0, nil, errChecksumAlgo
	}
	if !streaming {
		if sum == nil {
			return r.Body, r.ContentLength, nil, nil
		}
		return &verifyReader{r: r.Body, sum: sum}, r.ContentLength, sum, nil
	}
	decoded, err = strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
	if err != nil || decoded < 0 {
		return nil, 0, nil, errResp(411, "MissingContentLength", "aws-chunked bodies need x-amz-decoded-content-length")
	}
	cr := &chunkReader{br: bufio.NewReaderSize(r.Body, maxLine), want: decoded, sum: sum,
		trailer: mode != streamingSigned, unsigned: mode == streamingUnsignedTrailer}
	if !cr.unsigned {
		if auth.Stream != nil {
			c := *auth.Stream
			cr.signer = &c
		}
		cr.chunkHash = sha256.New()
	}
	return cr, decoded, sum, nil
}

// verifyReader checks a header checksum when the body ends.
type verifyReader struct {
	r   io.Reader
	sum *checksum
}

func (v *verifyReader) Read(p []byte) (int, error) {
	n, err := v.r.Read(p)
	v.sum.h.Write(p[:n])
	if err == io.EOF && !v.sum.ok() {
		return n, errChecksumMismatch
	}
	return n, err
}

// chunkReader decodes an aws-chunked body.
type chunkReader struct {
	br        *bufio.Reader
	signer    *ChunkSigner // nil: signatures are not checked (unsigned, or no verifier)
	unsigned  bool
	trailer   bool
	chunkHash hash.Hash
	chunkSig  string
	sum       *checksum
	want, got int64
	left      int64 // bytes of the current chunk still to read
	inChunk   bool
	small     bool // a chunk smaller than minChunk was seen
	err       error
}

func (c *chunkReader) fail(err error) (int, error) {
	if c.err == nil {
		c.err = err
	}
	return 0, c.err
}

// line reads one CRLF-terminated line without the CRLF.
func (c *chunkReader) line() (string, error) {
	b, err := c.br.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return "", errChunkFormat
	}
	if err != nil {
		return "", errIncompleteBody
	}
	if len(b) < 2 || b[len(b)-2] != '\r' {
		return "", errChunkFormat
	}
	return string(b[:len(b)-2]), nil
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	if c.left == 0 {
		if c.inChunk {
			if err := c.endChunk(); err != nil {
				return c.fail(err)
			}
		}
		size, err := c.header()
		if err != nil {
			return c.fail(err)
		}
		if size == 0 {
			if err := c.finish(); err != nil {
				return c.fail(err)
			}
			c.err = io.EOF
			return 0, io.EOF
		}
		c.left, c.inChunk = size, true
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := io.ReadFull(c.br, p)
	c.left -= int64(n)
	c.got += int64(n)
	if c.chunkHash != nil {
		c.chunkHash.Write(p[:n])
	}
	if c.sum != nil {
		c.sum.h.Write(p[:n])
	}
	if err != nil {
		return c.fail(errIncompleteBody)
	}
	if c.got > c.want {
		return c.fail(errIncompleteBody)
	}
	return n, nil
}

// header parses a chunk header and returns the chunk size.
func (c *chunkReader) header() (int64, error) {
	l, err := c.line()
	if err != nil {
		return 0, err
	}
	sizeHex, ext, _ := strings.Cut(l, ";")
	if sizeHex == "" || len(sizeHex) > 16 {
		return 0, errChunkFormat
	}
	size, err := strconv.ParseInt(sizeHex, 16, 64)
	if err != nil || size < 0 || size > maxChunk {
		return 0, errChunkFormat
	}
	if size > 0 && c.small {
		return 0, errChunkFormat // only the last data chunk may be small
	}
	c.small = size < minChunk
	if !c.unsigned {
		sig, ok := strings.CutPrefix(ext, "chunk-signature=")
		if !ok || len(sig) != 64 {
			return 0, errChunkFormat
		}
		c.chunkSig = sig
		c.chunkHash.Reset()
	}
	if size == 0 && !c.unsigned {
		// The final chunk is signed too, over no data.
		if err := c.checkChunk(); err != nil {
			return 0, err
		}
	}
	return size, nil
}

func (c *chunkReader) checkChunk() error {
	if c.signer == nil {
		return nil
	}
	if want := c.signer.chunkSignatureOfHash(c.chunkHash.Sum(nil)); !hmac.Equal([]byte(want), []byte(c.chunkSig)) {
		return errChunkSignature
	}
	return nil
}

// endChunk checks the CRLF after a chunk's data and its signature.
func (c *chunkReader) endChunk() error {
	c.inChunk = false
	l, err := c.line()
	if err != nil {
		return err
	}
	if l != "" {
		return errChunkFormat
	}
	if !c.unsigned {
		return c.checkChunk()
	}
	return nil
}

// finish reads what follows the final chunk and runs the end checks.
func (c *chunkReader) finish() error {
	if c.got != c.want {
		return errIncompleteBody
	}
	var canonical, trailerSig string
	value := ""
	for i := 0; ; i++ {
		l, err := c.line()
		if err != nil {
			return err
		}
		if l == "" {
			break
		}
		if !c.trailer || i >= 4 {
			return errChunkFormat
		}
		name, v, ok := strings.Cut(l, ":")
		if !ok {
			return errChunkFormat
		}
		name = strings.ToLower(strings.TrimSpace(name))
		v = strings.TrimSpace(v)
		switch {
		case name == "x-amz-trailer-signature" && !c.unsigned && trailerSig == "":
			trailerSig = v
		case name == c.sum.name && value == "":
			value = v
			canonical += name + ":" + v + "\n"
		default:
			return errChunkFormat
		}
	}
	if c.trailer {
		if value == "" {
			return errChecksumAlgo
		}
		if !c.unsigned {
			if trailerSig == "" {
				return errChunkFormat
			}
			if c.signer != nil && !hmac.Equal([]byte(c.signer.TrailerSignature(canonical)), []byte(trailerSig)) {
				return errChunkSignature
			}
		}
		c.sum.want = value
	}
	if c.sum != nil && !c.sum.ok() {
		return errChecksumMismatch
	}
	return nil
}

// EncodeChunked builds an aws-chunked body: chunks of chunkSize bytes,
// signed with signer unless it is nil, and with a trailing checksum header
// (e.g. "x-amz-checksum-crc32") unless trailer is "". It is what a client
// sends; the tests use it.
func EncodeChunked(data []byte, chunkSize int, signer *ChunkSigner, trailer string) []byte {
	var b bytes.Buffer
	for off := 0; ; {
		end := min(off+chunkSize, len(data))
		chunk := data[off:end]
		off = end
		fmt.Fprintf(&b, "%x", len(chunk))
		if signer != nil {
			b.WriteString(";chunk-signature=" + signer.ChunkSignature(chunk))
		}
		b.WriteString("\r\n")
		if len(chunk) == 0 {
			break
		}
		b.Write(chunk)
		b.WriteString("\r\n")
	}
	if trailer != "" {
		h, _ := checksumHash(trailer)
		h.Write(data)
		line := trailer + ":" + base64.StdEncoding.EncodeToString(h.Sum(nil))
		b.WriteString(line + "\r\n")
		if signer != nil {
			b.WriteString("x-amz-trailer-signature:" + signer.TrailerSignature(line+"\n") + "\r\n")
		}
	}
	b.WriteString("\r\n")
	return b.Bytes()
}
