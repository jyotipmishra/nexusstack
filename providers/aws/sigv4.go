package aws

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
)

const (
	amzDateFormat = "20060102T150405Z"
	maxClockSkew  = 15 * time.Minute // The limit AWS applies.
	unsignedBody  = "UNSIGNED-PAYLOAD"
	// unsignedStreaming is an aws-chunked body whose chunks aren't signed, with a trailer.
	unsignedStreaming = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	sigv4Scheme       = "AWS4-HMAC-SHA256"
)

var validPayloadHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data)) // Writing to a hash can't fail.
	return h.Sum(nil)
}

func hashHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// uriEncode applies the percent-encoding SigV4 specifies: only A-Z, a-z, 0-9, - . _ ~ stay
// as they are, plus / when encoding a path.
func uriEncode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '-', c == '.', c == '_', c == '~', c == '/' && keepSlash:
			b.WriteByte(c)
		default:
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	return b.String()
}

// canonicalPath encodes the path a second time for every service except S3, as SigV4 requires.
func canonicalPath(r *http.Request, service string) string {
	path := r.URL.EscapedPath()
	if path == "" {
		return "/"
	}
	if service == "s3" {
		return path
	}
	return uriEncode(path, true)
}

func canonicalQuery(raw string) (string, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return "", err
	}
	type pair struct{ key, value string }
	var pairs []pair
	for key, list := range values {
		for _, value := range list {
			pairs = append(pairs, pair{uriEncode(key, false), uriEncode(value, false)})
		}
	}
	// Sorted by key, then value. Sorting the joined text would be wrong: "a-=" sorts before "a=".
	slices.SortFunc(pairs, func(a, b pair) int {
		return cmp.Or(strings.Compare(a.key, b.key), strings.Compare(a.value, b.value))
	})
	encoded := make([]string, len(pairs))
	for i, p := range pairs {
		encoded[i] = p.key + "=" + p.value
	}
	return strings.Join(encoded, "&"), nil
}

func canonicalHeaderValue(r *http.Request, name string) string {
	switch name {
	case "host":
		return r.Host
	case "content-length":
		return strconv.FormatInt(r.ContentLength, 10)
	}
	values := r.Header.Values(name)
	cleaned := make([]string, len(values))
	for i, v := range values {
		cleaned[i] = strings.Join(strings.Fields(v), " ")
	}
	return strings.Join(cleaned, ",")
}

func signingKey(secret, date, region, service string) []byte {
	key := hmacSHA256([]byte("AWS4"+secret), date)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, service)
	return hmacSHA256(key, "aws4_request")
}

// checkPayload returns the hash to sign, and rejects a body that doesn't match the hash the
// client declared, because the signature only covers the declared hash.
func checkPayload(r *http.Request, body []byte) (string, error) {
	actual := hashHex(body)
	declared := r.Header.Get("X-Amz-Content-Sha256")
	switch {
	case declared == "":
		return actual, nil
	case declared == unsignedBody:
		return declared, nil
	case strings.HasPrefix(declared, "STREAMING-"):
		return "", awsjson.Unsupported("Streaming request signatures")
	case declared != actual:
		return "", contentMismatch()
	}
	return declared, nil
}

func incomplete(message string) error {
	return &awsjson.Error{Type: "IncompleteSignature", Status: http.StatusBadRequest, Message: message}
}

// checkSignedHeaders makes sure the headers that decide what a request does are covered by
// the signature. Otherwise X-Amz-Target could be changed without invalidating it.
func checkSignedHeaders(r *http.Request, signed []string) error {
	if !slices.Contains(signed, "host") || !slices.Contains(signed, "x-amz-date") {
		return incomplete("The signature must cover the host and x-amz-date headers")
	}
	for name := range r.Header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-") && !slices.Contains(signed, lower) {
			return incomplete("The signature must cover the " + lower + " header")
		}
	}
	return nil
}

func checkDate(r *http.Request, cred Credential, now time.Time) error {
	value := r.Header.Get("X-Amz-Date")
	when, err := time.Parse(amzDateFormat, value)
	if err != nil {
		return incomplete("The x-amz-date header isn't valid")
	}
	if !strings.HasPrefix(value, cred.Date) {
		return incomplete("The credential date doesn't match the x-amz-date header")
	}
	if skew := now.Sub(when); skew > maxClockSkew || skew < -maxClockSkew {
		return &awsjson.Error{Type: "RequestExpired", Status: http.StatusBadRequest, Message: "The request time is more than 15 minutes from the current time"}
	}
	return nil
}

// s3Payload returns the payload hash an S3 request's signature covers. S3 requires the
// header. When it's a real hash, the body is wrapped so that reading it to the end checks it.
func s3Payload(r *http.Request) (string, error) {
	declared := r.Header.Get("X-Amz-Content-Sha256")
	switch {
	case declared == unsignedBody || declared == unsignedStreaming:
		return declared, nil
	case strings.HasPrefix(declared, "STREAMING-"):
		return "", awsjson.Unsupported("Signed streaming uploads, when signatures are checked,")
	case declared == "":
		return "", &awsjson.Error{Type: "InvalidRequest", Status: http.StatusBadRequest, Message: "Missing required header for this request: x-amz-content-sha256"}
	case !validPayloadHash.MatchString(declared):
		return "", &awsjson.Error{Type: "InvalidArgument", Status: http.StatusBadRequest, Message: "x-amz-content-sha256 must be UNSIGNED-PAYLOAD, STREAMING-UNSIGNED-PAYLOAD-TRAILER, or a valid sha256 value."}
	}
	r.Body = &hashCheck{body: r.Body, hash: sha256.New(), want: declared}
	return declared, nil
}

// hashCheck fails the read that reaches the end of a body whose SHA-256 isn't the one
// declared. A service storing the body then discards what it wrote.
type hashCheck struct {
	body io.ReadCloser
	hash hash.Hash
	want string
}

func (c *hashCheck) Read(p []byte) (int, error) {
	n, err := c.body.Read(p)
	c.hash.Write(p[:n]) // Writing to a hash can't fail.
	if errors.Is(err, io.EOF) && hex.EncodeToString(c.hash.Sum(nil)) != c.want {
		return n, contentMismatch()
	}
	return n, err
}

func (c *hashCheck) Close() error { return c.body.Close() }

func contentMismatch() error {
	return &awsjson.Error{Type: "XAmzContentSHA256Mismatch", Status: http.StatusBadRequest, Message: "The request body doesn't match its declared hash"}
}

// verifySignature checks a request's SigV4 signature using the caller's secret key, given
// the payload hash it covers.
func verifySignature(r *http.Request, cred Credential, secret, payload string, now time.Time) error {
	if cred.Signature == "" || cred.SignedHeaders == "" {
		return incomplete("The Authorization header needs SignedHeaders and Signature")
	}
	signed := strings.Split(cred.SignedHeaders, ";")
	if err := checkSignedHeaders(r, signed); err != nil {
		return err
	}
	if err := checkDate(r, cred, now); err != nil {
		return err
	}
	query, err := canonicalQuery(r.URL.RawQuery)
	if err != nil {
		return incomplete("The query string isn't valid")
	}
	var headers strings.Builder
	for _, name := range signed {
		headers.WriteString(name + ":" + canonicalHeaderValue(r, name) + "\n")
	}
	canonical := strings.Join([]string{r.Method, canonicalPath(r, cred.Service), query, headers.String(), cred.SignedHeaders, payload}, "\n")
	scope := strings.Join([]string{cred.Date, cred.Region, cred.Service, "aws4_request"}, "/")
	toSign := strings.Join([]string{sigv4Scheme, r.Header.Get("X-Amz-Date"), scope, hashHex([]byte(canonical))}, "\n")
	want := hex.EncodeToString(hmacSHA256(signingKey(secret, cred.Date, cred.Region, cred.Service), toSign))
	// A constant-time comparison, so response timing can't reveal the correct signature.
	if !hmac.Equal([]byte(want), []byte(cred.Signature)) {
		return &awsjson.Error{Type: "SignatureDoesNotMatch", Status: http.StatusForbidden, Message: "The request signature doesn't match. Check your secret access key."}
	}
	return nil
}
