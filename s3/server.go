package s3

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/VideoGameOutlaw/gristmill/store"
)

// MaxPutSize is S3's limit for a single PUT and for one part of a
// multipart upload; larger objects need multipart.
const MaxPutSize = 5 << 30

var errTooLarge = errors.New("request body too large")

// Server is an http.Handler serving path-style S3 requests
// (/bucket/key) for one store.
type Server struct {
	Store *store.Store
	// Auth verifies signatures. Nil means every request is allowed; only
	// tests and the local demo use that.
	Auth *Verifier
	// Log, if set, receives one line per request.
	Log func(string)
	// MaxBodySize limits a PUT or UploadPart body; 0 means MaxPutSize.
	// Bodies without a Content-Length (chunked) are cut off at the limit.
	MaxBodySize int64
}

type apiError struct {
	status int
	code   string
	msg    string
}

func (e *apiError) Error() string { return e.code + ": " + e.msg }

func errResp(status int, code, msg string) *apiError { return &apiError{status, code, msg} }

// toAPI maps store and auth errors to S3 errors.
func toAPI(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		err = fmt.Errorf("%w: %v", errTooLarge, err)
	}
	table := []struct {
		err    error
		status int
		code   string
	}{
		{store.ErrNoSuchBucket, 404, "NoSuchBucket"},
		{store.ErrNoSuchKey, 404, "NoSuchKey"},
		{store.ErrBucketExists, 409, "BucketAlreadyOwnedByYou"},
		{store.ErrBucketNotEmpty, 409, "BucketNotEmpty"},
		{store.ErrInvalidBucketName, 400, "InvalidBucketName"},
		{store.ErrInvalidKey, 400, "KeyTooLongError"},
		{store.ErrReadQuorum, 503, "SlowDown"},
		{store.ErrWriteQuorum, 503, "SlowDown"},
		{store.ErrBadDigest, 400, "BadDigest"},
		{store.ErrPreconditionFailed, 412, "PreconditionFailed"},
		{store.ErrNoSuchUpload, 404, "NoSuchUpload"},
		{store.ErrInvalidPart, 400, "InvalidPart"},
		{store.ErrInvalidPartOrder, 400, "InvalidPartOrder"},
		{store.ErrEntityTooSmall, 400, "EntityTooSmall"},
		{ErrMissingAuth, 403, "AccessDenied"},
		{ErrMalformedAuth, 400, "AuthorizationHeaderMalformed"},
		{ErrUnknownAccessKey, 403, "InvalidAccessKeyId"},
		{ErrSignatureMismatch, 403, "SignatureDoesNotMatch"},
		{ErrRequestTimeSkewed, 403, "RequestTimeTooSkewed"},
		{ErrExpired, 403, "AccessDenied"},
		{ErrUnsupportedPayload, 501, "NotImplemented"},
		{ErrUnsignedHeaders, 403, "AccessDenied"},
		{errTooLarge, 400, "EntityTooLarge"},
		{errMalformedXML, 400, "MalformedXML"},
		{errPayloadMismatch, 400, "XAmzContentSHA256Mismatch"},
		{errChunkSignature, 403, "SignatureDoesNotMatch"},
		{errIncompleteBody, 400, "IncompleteBody"},
		{errChunkFormat, 400, "InvalidRequest"},
		{errChecksumMismatch, 400, "BadDigest"},
		{errChecksumAlgo, 400, "InvalidRequest"},
	}
	for _, e := range table {
		if errors.Is(err, e.err) {
			return &apiError{e.status, e.code, err.Error()}
		}
	}
	return &apiError{500, "InternalError", err.Error()}
}

func requestID() string {
	var b [8]byte
	rand.Read(b[:])
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

func writeXML(w http.ResponseWriter, status int, v any) {
	b, _ := xml.Marshal(v)
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", strconv.Itoa(len(xml.Header)+len(b)))
	w.WriteHeader(status)
	io.WriteString(w, xml.Header)
	w.Write(b)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	e := toAPI(err)
	if r.Method == http.MethodHead {
		w.WriteHeader(e.status)
		return
	}
	writeXML(w, e.status, errorResponse{Code: e.code, Message: e.msg, Resource: r.URL.Path, RequestID: w.Header().Get("X-Amz-Request-Id")})
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Amz-Request-Id", requestID())
	w.Header().Set("Server", "Gristmill")
	sw := &statusWriter{ResponseWriter: w, status: 200}
	err := s.serve(sw, r)
	if err != nil {
		writeError(sw, r, err)
	}
	if s.Log != nil {
		s.Log(fmt.Sprintf("%s %s %d", r.Method, r.URL.RequestURI(), sw.status))
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) { w.status = code; w.ResponseWriter.WriteHeader(code) }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) error {
	var auth Auth
	if s.Auth != nil {
		var err error
		if auth, err = s.Auth.Verify(r); err != nil {
			return err
		}
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	q := r.URL.Query()
	switch {
	case bucket == "":
		if r.Method != http.MethodGet {
			return errResp(405, "MethodNotAllowed", "only GET on /")
		}
		return s.listBuckets(w)
	case key == "":
		return s.bucketOp(w, r, bucket, q)
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return s.getObject(w, r, bucket, key)
	case http.MethodPut:
		if r.Header.Get("X-Amz-Copy-Source") != "" {
			return errResp(501, "NotImplemented", "CopyObject is not implemented")
		}
		if q.Has("uploadId") {
			return s.uploadPart(w, r, bucket, key, q, auth)
		}
		return s.putObject(w, r, bucket, key, auth)
	case http.MethodDelete:
		if q.Has("uploadId") {
			if err := s.Store.AbortMultipartUpload(bucket, key, q.Get("uploadId")); err != nil {
				return err
			}
			w.WriteHeader(204)
			return nil
		}
		if err := s.Store.DeleteObject(bucket, key); err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	case http.MethodPost:
		if q.Has("uploads") {
			id, err := s.Store.NewMultipartUpload(bucket, key, putOptions(r))
			if err != nil {
				return err
			}
			writeXML(w, 200, initiateResult{Xmlns: s3NS, Bucket: bucket, Key: key, UploadID: id})
			return nil
		}
		if q.Has("uploadId") {
			parts, err := parseComplete(r.Body, auth.PayloadSHA256)
			if err != nil {
				return err
			}
			info, err := s.Store.CompleteMultipartUpload(bucket, key, q.Get("uploadId"), parts)
			if err != nil {
				return err
			}
			writeXML(w, 200, completeResult{Xmlns: s3NS, Location: "/" + bucket + "/" + key, Bucket: bucket, Key: key, ETag: `"` + info.ETag + `"`})
			return nil
		}
	}
	return errResp(501, "NotImplemented", r.Method+" with these parameters is not implemented")
}

func (s *Server) listBuckets(w http.ResponseWriter) error {
	res := listBucketsResult{Xmlns: s3NS}
	res.Owner.ID, res.Owner.DisplayName = "gristmill", "gristmill"
	for _, b := range s.Store.ListBuckets() {
		// Creation times are not recorded.
		res.Buckets.Bucket = append(res.Buckets.Bucket, bucketEntry{Name: b, CreationDate: "1970-01-01T00:00:00.000Z"})
	}
	writeXML(w, 200, res)
	return nil
}

func (s *Server) bucketOp(w http.ResponseWriter, r *http.Request, bucket string, q url.Values) error {
	switch r.Method {
	case http.MethodPut:
		if err := s.Store.MakeBucket(bucket); err != nil {
			return err
		}
		w.Header().Set("Location", "/"+bucket)
		w.WriteHeader(200)
		return nil
	case http.MethodHead:
		if !s.Store.BucketExists(bucket) {
			return store.ErrNoSuchBucket
		}
		w.WriteHeader(200)
		return nil
	case http.MethodDelete:
		if err := s.Store.DeleteBucket(bucket); err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	case http.MethodGet:
		if q.Has("location") {
			writeXML(w, 200, struct {
				XMLName xml.Name `xml:"LocationConstraint"`
				Xmlns   string   `xml:"xmlns,attr"`
			}{Xmlns: s3NS})
			return nil
		}
		return s.listObjectsV2(w, bucket, q)
	}
	return errResp(501, "NotImplemented", r.Method+" on a bucket is not implemented")
}

func (s *Server) listObjectsV2(w http.ResponseWriter, bucket string, q url.Values) error {
	if q.Get("list-type") != "2" {
		return errResp(501, "NotImplemented", "only ListObjectsV2 (list-type=2) is implemented")
	}
	max := 1000
	if v := q.Get("max-keys"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return errResp(400, "InvalidArgument", "max-keys must be a non-negative integer")
		}
		max = min(n, 1000)
	}
	enc := q.Get("encoding-type")
	if enc != "" && enc != "url" {
		return errResp(400, "InvalidArgument", "encoding-type must be url")
	}
	after := q.Get("start-after")
	token := q.Get("continuation-token")
	if q.Has("continuation-token") {
		b, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || len(b) == 0 {
			return errResp(400, "InvalidArgument", "invalid continuation token")
		}
		after = string(b)
	}
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	res, err := s.Store.ListObjects(bucket, prefix, delim, after, max)
	if err != nil {
		return err
	}
	if res.Unreadable > 0 {
		// S3 has no place for this in the XML; damaged objects are left
		// out of the listing and counted here.
		w.Header().Set("X-Gristmill-Unreadable-Keys", strconv.Itoa(res.Unreadable))
	}
	e := func(s string) string {
		if enc == "url" {
			return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
		}
		return s
	}
	out := listV2Result{Xmlns: s3NS, Name: bucket, Prefix: e(prefix), Delimiter: e(delim), MaxKeys: max, EncodingType: enc,
		IsTruncated: res.IsTruncated, ContinuationToken: token, StartAfter: e(q.Get("start-after"))}
	for _, o := range res.Objects {
		out.Contents = append(out.Contents, object{Key: e(o.Key), LastModified: o.ModTime.Format("2006-01-02T15:04:05.000Z"),
			ETag: `"` + o.ETag + `"`, Size: o.Size, StorageClass: "STANDARD"})
	}
	for _, p := range res.Prefixes {
		out.CommonPrefixes = append(out.CommonPrefixes, commonPrefix{e(p)})
	}
	out.KeyCount = len(out.Contents) + len(out.CommonPrefixes)
	if res.IsTruncated {
		out.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(res.Next))
	}
	writeXML(w, 200, out)
	return nil
}

func putOptions(r *http.Request) store.PutOptions {
	opt := store.PutOptions{ContentType: r.Header.Get("Content-Type")}
	for name, vals := range r.Header {
		if l := strings.ToLower(name); strings.HasPrefix(l, "x-amz-meta-") {
			if opt.UserMeta == nil {
				opt.UserMeta = map[string]string{}
			}
			opt.UserMeta[strings.TrimPrefix(l, "x-amz-meta-")] = strings.Join(vals, ",")
		}
	}
	return opt
}

// bodyChecks limits the body, decodes an aws-chunked one, and reads
// Content-MD5, the signed payload hash and any x-amz-checksum. It returns
// the object bytes to store; every check that needs the whole body makes
// that reader fail instead of ending.
func (s *Server) bodyChecks(w http.ResponseWriter, r *http.Request, auth Auth, opt *store.PutOptions) (io.Reader, *checksum, error) {
	limit := s.MaxBodySize
	if limit <= 0 {
		limit = MaxPutSize
	}
	raw := limit
	switch r.Header.Get("X-Amz-Content-Sha256") {
	case streamingSigned, streamingSignedTrailer, streamingUnsignedTrailer:
		// Framing adds about 1% at most: chunks are at least 8 KiB.
		raw = limit + limit/32 + 1<<20
	}
	if r.ContentLength > raw {
		return nil, nil, errResp(400, "EntityTooLarge", "the body is larger than the limit; use multipart upload")
	}
	r.Body = http.MaxBytesReader(w, r.Body, raw)
	body, size, sum, err := bodyReader(r, auth)
	if err != nil {
		return nil, nil, err
	}
	if size > limit {
		return nil, nil, errResp(400, "EntityTooLarge", "the body is larger than the limit; use multipart upload")
	}
	if v := r.Header.Get("Content-MD5"); v != "" {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(b) != md5.Size {
			return nil, nil, errResp(400, "InvalidDigest", "Content-MD5 is not a base64 MD5")
		}
		opt.ContentMD5 = b
	}
	if auth.PayloadSHA256 != "" {
		b, _ := hex.DecodeString(auth.PayloadSHA256)
		opt.ContentSHA256 = b
	}
	return body, sum, nil
}

// echoChecksum returns the verified checksum to the client, as S3 does.
func echoChecksum(w http.ResponseWriter, sum *checksum) {
	if sum != nil {
		w.Header().Set(sum.name, base64.StdEncoding.EncodeToString(sum.h.Sum(nil)))
	}
}

func (s *Server) putObject(w http.ResponseWriter, r *http.Request, bucket, key string, auth Auth) error {
	opt := putOptions(r)
	body, sum, err := s.bodyChecks(w, r, auth, &opt)
	if err != nil {
		return err
	}
	switch v := r.Header.Get("If-None-Match"); v {
	case "":
	case "*":
		opt.IfNoneMatchAny = true
	default:
		return errResp(501, "NotImplemented", "If-None-Match on PUT supports only *")
	}
	info, err := s.Store.PutObject(bucket, key, body, opt)
	if errors.Is(err, store.ErrBadDigest) && opt.ContentSHA256 != nil && opt.ContentMD5 == nil {
		return errResp(400, "XAmzContentSHA256Mismatch", "the body does not match x-amz-content-sha256")
	}
	if err != nil {
		return err
	}
	w.Header().Set("ETag", `"`+info.ETag+`"`)
	echoChecksum(w, sum)
	w.WriteHeader(200)
	return nil
}

func (s *Server) uploadPart(w http.ResponseWriter, r *http.Request, bucket, key string, q url.Values, auth Auth) error {
	n, err := strconv.Atoi(q.Get("partNumber"))
	if err != nil || n < 1 || n > 10000 {
		return errResp(400, "InvalidArgument", "partNumber must be 1 to 10000")
	}
	var opt store.PutOptions
	body, sum, err := s.bodyChecks(w, r, auth, &opt)
	if err != nil {
		return err
	}
	etag, err := s.Store.PutObjectPart(bucket, key, q.Get("uploadId"), n, body, opt)
	if errors.Is(err, store.ErrBadDigest) && opt.ContentSHA256 != nil && opt.ContentMD5 == nil {
		return errResp(400, "XAmzContentSHA256Mismatch", "the body does not match x-amz-content-sha256")
	}
	if err != nil {
		return err
	}
	w.Header().Set("ETag", `"`+etag+`"`)
	echoChecksum(w, sum)
	w.WriteHeader(200)
	return nil
}

// etagMatches implements the If-Match / If-None-Match list syntax.
func etagMatches(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimSpace(t)
		t = strings.TrimPrefix(t, "W/")
		if t == "*" || strings.Trim(t, `"`) == etag {
			return true
		}
	}
	return false
}

// conditions applies RFC 9110 preconditions in their defined order.
// It returns a status to send instead of the object, or 0.
func conditions(r *http.Request, info store.ObjectInfo) int {
	mod := info.ModTime.Truncate(time.Second)
	if v := r.Header.Get("If-Match"); v != "" {
		if !etagMatches(v, info.ETag) {
			return 412
		}
	} else if v := r.Header.Get("If-Unmodified-Since"); v != "" {
		if t, err := http.ParseTime(v); err == nil && mod.After(t) {
			return 412
		}
	}
	if v := r.Header.Get("If-None-Match"); v != "" {
		if etagMatches(v, info.ETag) {
			return 304
		}
	} else if v := r.Header.Get("If-Modified-Since"); v != "" {
		if t, err := http.ParseTime(v); err == nil && !mod.After(t) {
			return 304
		}
	}
	return 0
}

func (s *Server) getObject(w http.ResponseWriter, r *http.Request, bucket, key string) error {
	o, err := s.Store.Open(bucket, key)
	if err != nil {
		return err
	}
	defer o.Close()
	info := o.Info
	h := w.Header()
	h.Set("ETag", `"`+info.ETag+`"`)
	h.Set("Last-Modified", info.ModTime.Format(http.TimeFormat))
	switch conditions(r, info) {
	case 412:
		return errResp(412, "PreconditionFailed", "a precondition did not hold")
	case 304:
		w.WriteHeader(304)
		return nil
	}
	ct := info.ContentType
	if ct == "" {
		ct = "binary/octet-stream"
	}
	h.Set("Content-Type", ct)
	h.Set("Accept-Ranges", "bytes")
	for k, v := range info.UserMeta {
		h.Set("X-Amz-Meta-"+k, v)
	}
	off, length, status := int64(0), info.Size, 200
	if rh := r.Header.Get("Range"); rh != "" {
		a, n, ok, sat := parseRange(rh, info.Size)
		if ok && !sat {
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
			h.Del("Accept-Ranges")
			return errResp(416, "InvalidRange", "the range is outside the object")
		}
		if ok {
			off, length, status = a, n, 206
			h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, a+n-1, info.Size))
		}
	}
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return nil
	}
	// Decode the first block before committing to a status, so a read
	// that fails at once still gets a proper error response.
	bw := &lazyWriter{w: w, status: status}
	if err := o.ReadRange(off, length, bw); err != nil {
		if !bw.started {
			h.Del("Content-Range")
			return err
		}
		// Too late for an error response; cut the connection short.
		panic(http.ErrAbortHandler)
	}
	if !bw.started {
		w.WriteHeader(status)
	}
	return nil
}

type lazyWriter struct {
	w       http.ResponseWriter
	status  int
	started bool
}

func (l *lazyWriter) Write(p []byte) (int, error) {
	if !l.started {
		l.started = true
		l.w.WriteHeader(l.status)
	}
	return l.w.Write(p)
}
