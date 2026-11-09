package s3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/restxml"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const maxCORSRules = 100

// corsMethods are the methods a CORS rule can allow.
var corsMethods = []string{http.MethodGet, http.MethodPut, http.MethodHead, http.MethodPost, http.MethodDelete}

// checkCORS validates a CORS configuration as S3 does.
func checkCORS(cfg *gen.CORSConfiguration) error {
	if len(cfg.CORSRules) == 0 || len(cfg.CORSRules) > maxCORSRules {
		return malformedXML()
	}
	for _, rule := range cfg.CORSRules {
		if len(rule.AllowedMethods) == 0 || len(rule.AllowedOrigins) == 0 {
			return malformedXML()
		}
		for _, m := range rule.AllowedMethods {
			if !slices.Contains(corsMethods, m) {
				return invalidRequest("Found unsupported HTTP method in CORS config. Unsupported method is " + m)
			}
		}
		for _, o := range rule.AllowedOrigins {
			if strings.Count(o, "*") > 1 {
				return invalidRequest(`AllowedOrigin "` + o + `" can not have more than one wildcard.`)
			}
		}
		for _, h := range rule.AllowedHeaders {
			if strings.Count(h, "*") > 1 {
				return invalidRequest(`AllowedHeader "` + h + `" can not have more than one wildcard.`)
			}
		}
	}
	return nil
}

// bucketCORS returns a bucket's CORS rules, which are none if it has no configuration. It
// doesn't check who's asking, because a browser's preflight request has no credentials.
func (s *Service) bucketCORS(ctx context.Context, bucket string) ([]gen.CORSRule, error) {
	var text string
	err := s.db.QueryRowContext(ctx, `SELECT cors FROM buckets WHERE name = ?`, bucket).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noSuchBucket(bucket)
	}
	if err != nil || text == "" {
		return nil, err
	}
	var rules []gen.CORSRule
	return rules, json.Unmarshal([]byte(text), &rules)
}

// starMatch matches s against a pattern with at most one *, which matches any run of
// characters. CORS patterns allow nothing else.
func starMatch(pattern, s string) bool {
	prefix, suffix, wild := strings.Cut(pattern, "*")
	if !wild {
		return pattern == s
	}
	return len(s) >= len(prefix)+len(suffix) && strings.HasPrefix(s, prefix) && strings.HasSuffix(s, suffix)
}

// corsMatch is a rule that allows a request, and the origin pattern that matched.
type corsMatch struct {
	rule   gen.CORSRule
	origin string
}

// matchCORS finds the first rule that allows a request from origin, with method and the
// request headers named. Header names match without regard to case.
func matchCORS(rules []gen.CORSRule, origin, method string, headers []string) (corsMatch, bool) {
	for _, rule := range rules {
		if !slices.Contains(rule.AllowedMethods, method) {
			continue
		}
		i := slices.IndexFunc(rule.AllowedOrigins, func(p string) bool { return starMatch(p, origin) })
		allowed := func(h string) bool {
			return slices.ContainsFunc(rule.AllowedHeaders, func(p string) bool { return starMatch(strings.ToLower(p), h) })
		}
		if i >= 0 && !slices.ContainsFunc(headers, func(h string) bool { return !allowed(h) }) {
			return corsMatch{rule: rule, origin: rule.AllowedOrigins[i]}, true
		}
	}
	return corsMatch{}, false
}

// setCORSHeaders adds the headers that let a browser use a response. Requests from any
// origin get "*" and no credentials, as S3 answers them.
func setCORSHeaders(h http.Header, m corsMatch, origin string) {
	if m.origin == "*" {
		h.Set("Access-Control-Allow-Origin", "*")
	} else {
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Credentials", "true")
	}
	h.Set("Access-Control-Allow-Methods", strings.Join(m.rule.AllowedMethods, ", "))
	if len(m.rule.ExposeHeaders) > 0 {
		h.Set("Access-Control-Expose-Headers", strings.Join(m.rule.ExposeHeaders, ", "))
	}
	if m.rule.MaxAgeSeconds != nil {
		h.Set("Access-Control-Max-Age", strconv.Itoa(int(*m.rule.MaxAgeSeconds)))
	}
}

const varyCORS = "Origin, Access-Control-Request-Headers, Access-Control-Request-Method"

// preflight answers a browser's CORS preflight request from the bucket's rules.
func (s *Service) preflight(w http.ResponseWriter, r *http.Request, bucket string) {
	origin, method := r.Header.Get("Origin"), r.Header.Get("Access-Control-Request-Method")
	var headers []string
	for _, h := range strings.Split(r.Header.Get("Access-Control-Request-Headers"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			headers = append(headers, h)
		}
	}
	rules, err := s.bucketCORS(r.Context(), bucket)
	forbidden := func(message string) error {
		return s3Error("AccessForbidden", http.StatusForbidden, "CORSResponse: "+message)
	}
	switch {
	case origin == "":
		err = s3Error("BadRequest", http.StatusBadRequest, "Insufficient information. Origin request header needed.")
	case !slices.Contains(corsMethods, method):
		err = s3Error("BadRequest", http.StatusBadRequest, "Invalid Access-Control-Request-Method: "+method)
	case bucket == "":
		err = forbidden("Bucket not found")
	case err != nil:
	case rules == nil:
		err = forbidden("CORS is not enabled for this bucket.")
	}
	if err != nil {
		restxml.WriteError(w, err)
		return
	}
	m, ok := matchCORS(rules, origin, method, headers)
	if !ok {
		restxml.WriteError(w, forbidden("This CORS request is not allowed. This is usually because the evalution of Origin, request method / "+
			"Access-Control-Request-Method or Access-Control-Request-Headers are not whitelisted by the resource's CORS spec."))
		return
	}
	setCORSHeaders(w.Header(), m, origin)
	if len(headers) > 0 {
		w.Header().Set("Access-Control-Allow-Headers", strings.Join(headers, ", "))
	}
	w.Header().Set("Vary", varyCORS)
	w.WriteHeader(http.StatusOK)
}

// addCORSHeaders lets a browser read the response to a cross-origin request that one of the
// bucket's rules allows. A request the rules don't allow still runs, as on S3: only the
// browser refuses to hand over the response.
func (s *Service) addCORSHeaders(w http.ResponseWriter, r *http.Request, bucket string) {
	origin := r.Header.Get("Origin")
	if origin == "" || bucket == "" {
		return
	}
	rules, _ := s.bucketCORS(r.Context(), bucket) // The request itself reports a missing bucket or a database error.
	if rules == nil {
		return
	}
	w.Header().Set("Vary", varyCORS)
	if m, ok := matchCORS(rules, origin, r.Method, nil); ok {
		setCORSHeaders(w.Header(), m, origin)
	}
}

// PutBucketCors replaces a bucket's CORS rules.
func (s *Service) PutBucketCors(ctx context.Context, in *gen.PutBucketCorsRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	if err := checkCORS(in.CORSConfiguration); err != nil {
		return nil, err
	}
	text, _ := json.Marshal(in.CORSConfiguration.CORSRules) // Rules hold only strings and numbers.
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET cors = ? WHERE name = ?`, string(text), in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketCors returns a bucket's CORS rules.
func (s *Service) GetBucketCors(ctx context.Context, in *gen.GetBucketCorsRequest) (*gen.GetBucketCorsOutput, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	rules, err := s.bucketCORS(ctx, in.Bucket)
	if err != nil {
		return nil, err
	}
	if rules == nil {
		e := s3Error("NoSuchCORSConfiguration", http.StatusNotFound, "The CORS configuration does not exist")
		e.Fields = map[string]any{"BucketName": in.Bucket}
		return nil, e
	}
	return &gen.GetBucketCorsOutput{CORSRules: rules}, nil
}

// DeleteBucketCors removes a bucket's CORS rules, if it has any.
func (s *Service) DeleteBucketCors(ctx context.Context, in *gen.DeleteBucketCorsRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE buckets SET cors = '' WHERE name = ?`, in.Bucket)
	return &gen.Unit{}, err
}
