// Package s3 serves a subset of the Amazon S3 REST API over a store, with
// AWS Signature Version 4 authentication.
package s3

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	algorithm       = "AWS4-HMAC-SHA256"
	unsignedPayload = "UNSIGNED-PAYLOAD"
	emptySHA256     = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	amzDateFormat   = "20060102T150405Z"
	maxSkew         = 15 * time.Minute
)

// Authentication errors; the server maps them to S3 error codes.
var (
	ErrMissingAuth        = errors.New("missing authentication")
	ErrMalformedAuth      = errors.New("malformed authorization")
	ErrUnknownAccessKey   = errors.New("unknown access key")
	ErrSignatureMismatch  = errors.New("signature does not match")
	ErrRequestTimeSkewed  = errors.New("request time too skewed")
	ErrExpired            = errors.New("presigned request expired")
	ErrUnsupportedPayload = errors.New("streaming payload signing is not supported")
	ErrUnsignedHeaders    = errors.New("x-amz-* headers present in the request were not signed")
)

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// SigningKey derives the key for one day, region and service:
// HMAC chains "AWS4"+secret -> date -> region -> service -> "aws4_request".
func SigningKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

// uriEncode percent-encodes everything except unreserved characters, as
// SigV4 requires (upper-case hex, space as %20). With keepSlash, '/' is kept.
func uriEncode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' || (keepSlash && c == '/') {
			b.WriteByte(c)
		} else {
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	return b.String()
}

// CanonicalURI is the encoded path. S3 encodes the decoded path once.
func CanonicalURI(path string) string {
	if path == "" {
		return "/"
	}
	return uriEncode(path, true)
}

// CanonicalQuery takes a raw query string, decodes and re-encodes every
// name and value, sorts the pairs by name and then by value, and joins them
// with '&'. A parameter without '=' gets an empty value. skip names a
// parameter to leave out (the signature itself in a presigned URL).
func CanonicalQuery(rawQuery, skip string) string {
	type kv struct{ k, v string }
	var pairs []kv
	for _, p := range strings.Split(rawQuery, "&") {
		if p == "" {
			continue
		}
		k, v, _ := strings.Cut(p, "=")
		if dk, err := url.QueryUnescape(k); err == nil {
			k = dk
		}
		if dv, err := url.QueryUnescape(v); err == nil {
			v = dv
		}
		if k == skip {
			continue
		}
		pairs = append(pairs, kv{uriEncode(k, false), uriEncode(v, false)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

// canonicalHeaders lowercases names, trims values and collapses runs of
// spaces, and joins repeated headers with commas.
func canonicalHeaders(r *http.Request, signed []string) string {
	var b strings.Builder
	for _, name := range signed {
		var vals []string
		if name == "host" {
			vals = []string{r.Host}
		} else {
			// A copy: Values returns the request's own slice, and the
			// canonical form must not change the headers the handler sees.
			vals = append([]string(nil), r.Header.Values(name)...)
		}
		for i, v := range vals {
			vals[i] = strings.Join(strings.Fields(v), " ")
		}
		b.WriteString(name + ":" + strings.Join(vals, ",") + "\n")
	}
	return b.String()
}

// CanonicalRequest builds the SigV4 canonical request.
func CanonicalRequest(r *http.Request, signed []string, payloadHash, skipQuery string) string {
	return strings.Join([]string{
		r.Method,
		CanonicalURI(r.URL.Path),
		CanonicalQuery(r.URL.RawQuery, skipQuery),
		canonicalHeaders(r, signed),
		strings.Join(signed, ";"),
		payloadHash,
	}, "\n")
}

// StringToSign hashes the canonical request under the credential scope.
func StringToSign(amzDate, scope, canonicalRequest string) string {
	h := sha256.Sum256([]byte(canonicalRequest))
	return algorithm + "\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(h[:])
}

// authHeader is a parsed Authorization header.
type authHeader struct {
	AccessKey, Date, Region, Service string
	SignedHeaders                    []string
	Signature                        string
}

// parseCredential splits AKID/date/region/service/aws4_request.
func parseCredential(c string) (a authHeader, err error) {
	p := strings.Split(c, "/")
	if len(p) != 5 || p[4] != "aws4_request" || len(p[1]) != 8 || p[0] == "" {
		return a, ErrMalformedAuth
	}
	return authHeader{AccessKey: p[0], Date: p[1], Region: p[2], Service: p[3]}, nil
}

func parseSignedHeaders(s string) ([]string, error) {
	h := strings.Split(s, ";")
	for i, x := range h {
		if x == "" || x != strings.ToLower(x) || (i > 0 && h[i-1] >= x) {
			return nil, ErrMalformedAuth
		}
	}
	return h, nil
}

// parseAuthorization parses
// "AWS4-HMAC-SHA256 Credential=..., SignedHeaders=..., Signature=...".
func parseAuthorization(v string) (authHeader, error) {
	rest, ok := strings.CutPrefix(v, algorithm+" ")
	if !ok {
		return authHeader{}, ErrMalformedAuth
	}
	fields := map[string]string{}
	for _, f := range strings.Split(rest, ",") {
		k, val, ok := strings.Cut(strings.TrimSpace(f), "=")
		if !ok || fields[k] != "" {
			return authHeader{}, ErrMalformedAuth
		}
		fields[k] = val
	}
	a, err := parseCredential(fields["Credential"])
	if err != nil {
		return a, err
	}
	if a.SignedHeaders, err = parseSignedHeaders(fields["SignedHeaders"]); err != nil {
		return a, err
	}
	a.Signature = fields["Signature"]
	if len(a.Signature) != 64 || len(fields) != 3 {
		return a, ErrMalformedAuth
	}
	if _, err := hex.DecodeString(a.Signature); err != nil {
		return a, ErrMalformedAuth
	}
	return a, nil
}

// Verifier checks SigV4 signatures against a fixed set of keys.
type Verifier struct {
	Keys   map[string]string // access key -> secret key
	Region string
	// Service is "s3" for the server; tests use other values to check the
	// generic AWS examples.
	Service string
	Now     func() time.Time
}

// Auth is the result of a successful verification.
type Auth struct {
	AccessKey string
	// PayloadSHA256 is the hex body hash the client signed, or "" when the
	// payload is unsigned. The server checks the body against it.
	PayloadSHA256 string
	// Stream is set for an aws-chunked body whose chunks are signed: the
	// key and the seed signature that start the chunk signature chain.
	Stream *ChunkSigner
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *Verifier) check(a authHeader, amzDate string) (time.Time, error) {
	t, err := time.Parse(amzDateFormat, amzDate)
	if err != nil || a.Date != amzDate[:8] {
		return t, ErrMalformedAuth
	}
	if a.Region != v.Region || a.Service != v.Service {
		return t, ErrMalformedAuth
	}
	if _, ok := v.Keys[a.AccessKey]; !ok {
		return t, ErrUnknownAccessKey
	}
	hasHost := false
	for _, h := range a.SignedHeaders {
		hasHost = hasHost || h == "host"
	}
	if !hasHost {
		return t, ErrMalformedAuth
	}
	return t, nil
}

func (v *Verifier) signature(r *http.Request, a authHeader, amzDate, payload, skip string) string {
	cr := CanonicalRequest(r, a.SignedHeaders, payload, skip)
	sts := StringToSign(amzDate, a.Date+"/"+a.Region+"/"+a.Service+"/aws4_request", cr)
	return hex.EncodeToString(hmacSHA256(SigningKey(v.Keys[a.AccessKey], a.Date, a.Region, a.Service), sts))
}

// Verify authenticates a request signed in the Authorization header or by
// presigned query parameters.
func (v *Verifier) Verify(r *http.Request) (Auth, error) {
	if h := r.Header.Get("Authorization"); h != "" {
		return v.verifyHeader(r, h)
	}
	if r.URL.Query().Get("X-Amz-Algorithm") != "" {
		return v.verifyQuery(r)
	}
	return Auth{}, ErrMissingAuth
}

func (v *Verifier) verifyHeader(r *http.Request, h string) (Auth, error) {
	a, err := parseAuthorization(h)
	if err != nil {
		return Auth{}, err
	}
	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		amzDate = r.Header.Get("Date") // only the ISO form is accepted below
	}
	t, err := v.check(a, amzDate)
	if err != nil {
		return Auth{}, err
	}
	if d := v.now().Sub(t); d > maxSkew || d < -maxSkew {
		return Auth{}, ErrRequestTimeSkewed
	}
	payload := r.Header.Get("X-Amz-Content-Sha256")
	switch {
	case payload == "" && v.Service != "s3":
		payload = emptySHA256 // the generic examples sign the (empty) body
	case payload == unsignedPayload, payload == streamingSigned, payload == streamingSignedTrailer, payload == streamingUnsignedTrailer:
	case strings.HasPrefix(payload, "STREAMING-"):
		return Auth{}, ErrUnsupportedPayload
	default:
		if b, err := hex.DecodeString(payload); err != nil || len(b) != 32 {
			return Auth{}, ErrMalformedAuth
		}
	}
	if !hmac.Equal([]byte(v.signature(r, a, amzDate, payload, "")), []byte(a.Signature)) {
		return Auth{}, ErrSignatureMismatch
	}
	// Like S3, every x-amz-* header must be signed; otherwise anyone on
	// the path could add user metadata or other x-amz-* headers to a
	// signed request. The date and the payload hash are signed anyway, as
	// part of the string to sign and the canonical request.
	signed := map[string]bool{"x-amz-date": true, "x-amz-content-sha256": true}
	for _, h := range a.SignedHeaders {
		signed[h] = true
	}
	for name := range r.Header {
		if l := strings.ToLower(name); strings.HasPrefix(l, "x-amz-") && !signed[l] {
			return Auth{}, ErrUnsignedHeaders
		}
	}
	out := Auth{AccessKey: a.AccessKey}
	switch payload {
	case unsignedPayload, streamingUnsignedTrailer:
	case streamingSigned, streamingSignedTrailer:
		out.Stream = &ChunkSigner{Key: SigningKey(v.Keys[a.AccessKey], a.Date, a.Region, a.Service), AmzDate: amzDate,
			Scope: a.Date + "/" + a.Region + "/" + a.Service + "/aws4_request", Prev: a.Signature}
	default:
		out.PayloadSHA256 = payload
	}
	return out, nil
}

func (v *Verifier) verifyQuery(r *http.Request) (Auth, error) {
	q := r.URL.Query()
	if q.Get("X-Amz-Algorithm") != algorithm {
		return Auth{}, ErrMalformedAuth
	}
	a, err := parseCredential(q.Get("X-Amz-Credential"))
	if err != nil {
		return Auth{}, err
	}
	if a.SignedHeaders, err = parseSignedHeaders(q.Get("X-Amz-SignedHeaders")); err != nil {
		return Auth{}, err
	}
	a.Signature = q.Get("X-Amz-Signature")
	amzDate := q.Get("X-Amz-Date")
	t, err := v.check(a, amzDate)
	if err != nil {
		return Auth{}, err
	}
	exp, err := strconv.Atoi(q.Get("X-Amz-Expires"))
	if err != nil || exp < 1 || exp > 604800 {
		return Auth{}, ErrMalformedAuth
	}
	now := v.now()
	if now.Before(t.Add(-maxSkew)) {
		return Auth{}, ErrRequestTimeSkewed
	}
	if now.After(t.Add(time.Duration(exp) * time.Second)) {
		return Auth{}, ErrExpired
	}
	if !hmac.Equal([]byte(v.signature(r, a, amzDate, unsignedPayload, "X-Amz-Signature")), []byte(a.Signature)) {
		return Auth{}, ErrSignatureMismatch
	}
	return Auth{AccessKey: a.AccessKey}, nil
}

// Presign returns a URL for method on rawURL valid for expires, signed with
// the given key. Only the host header is signed.
func Presign(method, rawURL, accessKey, secret, region string, now time.Time, expires time.Duration) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	amzDate := now.UTC().Format(amzDateFormat)
	date := amzDate[:8]
	scope := date + "/" + region + "/s3/aws4_request"
	q := u.Query()
	q.Set("X-Amz-Algorithm", algorithm)
	q.Set("X-Amz-Credential", accessKey+"/"+scope)
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires/time.Second)))
	q.Set("X-Amz-SignedHeaders", "host")
	r := &http.Request{Method: method, URL: &url.URL{Path: u.Path, RawQuery: q.Encode()}, Host: u.Host, Header: http.Header{}}
	cr := CanonicalRequest(r, []string{"host"}, unsignedPayload, "")
	sig := hex.EncodeToString(hmacSHA256(SigningKey(secret, date, region, "s3"), StringToSign(amzDate, scope, cr)))
	u.RawQuery = CanonicalQuery(q.Encode(), "") + "&X-Amz-Signature=" + sig
	return u.String(), nil
}

// SignRequest adds SigV4 headers to r for the s3 service. The body hash
// must be given (or unsignedPayload). Tests and the bench client use it.
func SignRequest(r *http.Request, accessKey, secret, region, payloadHash string, now time.Time) {
	amzDate := now.UTC().Format(amzDateFormat)
	r.Header.Set("X-Amz-Date", amzDate)
	r.Header.Set("X-Amz-Content-Sha256", payloadHash)
	signed := []string{"host"}
	for name := range r.Header {
		l := strings.ToLower(name)
		if l == "content-md5" || l == "content-type" || strings.HasPrefix(l, "x-amz-") || l == "range" || strings.HasPrefix(l, "if-") {
			signed = append(signed, l)
		}
	}
	sort.Strings(signed)
	scope := amzDate[:8] + "/" + region + "/s3/aws4_request"
	cr := CanonicalRequest(r, signed, payloadHash, "")
	sig := hex.EncodeToString(hmacSHA256(SigningKey(secret, amzDate[:8], region, "s3"), StringToSign(amzDate, scope, cr)))
	r.Header.Set("Authorization", algorithm+" Credential="+accessKey+"/"+scope+", SignedHeaders="+strings.Join(signed, ";")+", Signature="+sig)
}
