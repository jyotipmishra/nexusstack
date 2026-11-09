package s3

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/iam/policy"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// WebsiteHostSuffix is the host suffix of a bucket's website endpoint, which serves the
// bucket as a static website: photos.s3-website.nexus.localhost.
const WebsiteHostSuffix = ".s3-website.nexus.localhost"

// WebsiteBucket returns the bucket a website endpoint host names, if it names one.
func WebsiteBucket(host string) (string, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	bucket, ok := strings.CutSuffix(strings.ToLower(host), WebsiteHostSuffix)
	if !ok || bucket == "" {
		return "", false
	}
	return bucket, true
}

// websiteErr is an error page a website endpoint sends: S3 answers browsers with HTML.
type websiteErr struct {
	status        int
	code, message string
	fields        [][2]string
}

// asWebsiteErr turns a service error into the page that reports it.
func asWebsiteErr(err error, key string) *websiteErr {
	var e *awserr.Error
	switch {
	case errors.As(err, &e) && e.Code() == "NoSuchKey":
		return &websiteErr{http.StatusNotFound, "NoSuchKey", "The specified key does not exist.", [][2]string{{"Key", key}}}
	case errors.As(err, &e):
		return &websiteErr{e.Status, e.Code(), e.Message, nil}
	}
	return &websiteErr{http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again.", nil}
}

// publiclyReadable reports whether anyone may read an object, as a website endpoint requires:
// through its ACL unless public ACLs are ignored, or through the bucket policy unless public
// buckets are restricted.
func (s *Service) publiclyReadable(ctx context.Context, b bucket, o object) (bool, error) {
	readable := func(g gen.Grant) bool {
		return g.Grantee.URI == allUsers && (g.Permission == "READ" || g.Permission == "FULL_CONTROL")
	}
	if !b.blocks(ignorePublicACLs) && slices.ContainsFunc(grantsOf(o.acl, canonicalID(b.account)), readable) {
		return true, nil
	}
	if b.blocks(restrictPublicBuckets) {
		return false, nil
	}
	var doc string
	if err := s.db.QueryRowContext(ctx, `SELECT policy FROM buckets WHERE name = ?`, b.name).Scan(&doc); err != nil || doc == "" {
		return false, err
	}
	d, err := policy.Parse(doc, policy.ResourceBased, maxPolicyChars)
	if err != nil {
		return false, err
	}
	return policyAllowsAnyone(d, "s3:GetObject", "arn:aws:s3:::"+b.name+"/"+o.key), nil
}

// websiteObject reads an object for a website visitor.
func (s *Service) websiteObject(ctx context.Context, b bucket, key string) (object, *websiteErr) {
	o, err := readVersion(ctx, s.db, b, key, "")
	if err == nil {
		err = loadRestore(ctx, s.db, &o)
	}
	if err != nil {
		return o, asWebsiteErr(err, key)
	}
	public, err := s.publiclyReadable(ctx, b, o)
	switch {
	case err != nil:
		return o, asWebsiteErr(err, key)
	case !public:
		return o, &websiteErr{http.StatusForbidden, "AccessDenied", "Access Denied", nil}
	case o.frozen(s.clock.Now()):
		return o, &websiteErr{http.StatusForbidden, "InvalidObjectState", "The operation is not valid for the object's storage class", nil}
	}
	if err := loadParts(ctx, s.db, &o); err != nil {
		return o, asWebsiteErr(err, key)
	}
	return o, nil
}

// matchRoutingRule finds the first rule for a key: before the object is read, status is 0
// and only rules without an error code apply; after an error, only rules for its code do.
func matchRoutingRule(rules []gen.RoutingRule, key string, status int) (gen.RoutingRule, bool) {
	for _, r := range rules {
		c := r.Condition
		switch {
		case c == nil && status == 0:
			return r, true
		case c == nil, !strings.HasPrefix(key, c.KeyPrefixEquals):
		case c.HttpErrorCodeReturnedEquals == "" && status == 0, c.HttpErrorCodeReturnedEquals == strconv.Itoa(status):
			return r, true
		}
	}
	return gen.RoutingRule{}, false
}

// ruleRedirect is where a routing rule sends a request for a key, and with which status.
func ruleRedirect(r *http.Request, rule gen.RoutingRule, key string) (string, int) {
	d := rule.Redirect
	host, protocol, code := r.Host, "http", http.StatusMovedPermanently
	if d.HostName != "" {
		host = d.HostName
	}
	if d.Protocol != "" {
		protocol = d.Protocol
	}
	if d.HttpRedirectCode != "" {
		code, _ = strconv.Atoi(d.HttpRedirectCode) // Validated when the rule was set.
	}
	// The key changes only if the rule says how. A new prefix replaces the one the condition
	// matched, or goes in front of the key if the condition has none.
	switch {
	case d.ReplaceKeyWith != "":
		key = d.ReplaceKeyWith
	case d.ReplaceKeyPrefixWith != "" && rule.Condition != nil:
		key = d.ReplaceKeyPrefixWith + strings.TrimPrefix(key, rule.Condition.KeyPrefixEquals)
	case d.ReplaceKeyPrefixWith != "":
		key = d.ReplaceKeyPrefixWith + key
	}
	return protocol + "://" + host + "/" + key, code
}

// serveWebsite answers a request to a bucket's website endpoint. Visitors are anonymous, so
// only objects anyone may read are served.
func (s *Service) serveWebsite(w http.ResponseWriter, r *http.Request, name string) {
	w.Header().Set("x-amz-request-id", rand.Text()[:16])
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeWebsiteErr(w, r, &websiteErr{http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.", nil})
		return
	}
	ctx := r.Context()
	b, err := s.lookupBucket(ctx, name)
	if err != nil {
		e := asWebsiteErr(err, "")
		if e.code == "NoSuchBucket" {
			e.fields = [][2]string{{"BucketName", name}}
		}
		writeWebsiteErr(w, r, e)
		return
	}
	cfg, err := s.bucketWebsite(ctx, name)
	switch {
	case err != nil:
		writeWebsiteErr(w, r, asWebsiteErr(err, ""))
		return
	case cfg == nil:
		writeWebsiteErr(w, r, &websiteErr{http.StatusNotFound, "NoSuchWebsiteConfiguration", "The specified bucket does not have a website configuration",
			[][2]string{{"BucketName", name}}})
		return
	case cfg.RedirectAllRequestsTo != nil:
		protocol := orDefault(cfg.RedirectAllRequestsTo.Protocol, "http")
		http.Redirect(w, r, protocol+"://"+cfg.RedirectAllRequestsTo.HostName+r.URL.Path, http.StatusMovedPermanently)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	if rule, ok := matchRoutingRule(cfg.RoutingRules, key, 0); ok {
		location, code := ruleRedirect(r, rule, key)
		http.Redirect(w, r, location, code)
		return
	}
	folder := key == "" || strings.HasSuffix(key, "/")
	if folder {
		key += cfg.IndexDocument.Suffix
	}
	o, werr := s.websiteObject(ctx, b, key)
	if werr == nil {
		s.writeWebsiteObject(w, r, o, http.StatusOK)
		return
	}
	// A folder named without its trailing slash is redirected to it, if it has an index.
	if werr.code == "NoSuchKey" && !folder {
		if _, e := s.websiteObject(ctx, b, key+"/"+cfg.IndexDocument.Suffix); e == nil {
			http.Redirect(w, r, "/"+key+"/", http.StatusFound)
			return
		}
	}
	if rule, ok := matchRoutingRule(cfg.RoutingRules, key, werr.status); ok {
		location, code := ruleRedirect(r, rule, key)
		http.Redirect(w, r, location, code)
		return
	}
	if (werr.status == http.StatusNotFound || werr.status == http.StatusForbidden) && cfg.ErrorDocument != nil {
		if doc, e := s.websiteObject(ctx, b, cfg.ErrorDocument.Key); e == nil {
			s.writeWebsiteObject(w, r, doc, werr.status)
			return
		}
	}
	writeWebsiteErr(w, r, werr)
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// writeWebsiteObject sends an object to a website visitor, or redirects them if the object
// names a redirect.
func (s *Service) writeWebsiteObject(w http.ResponseWriter, r *http.Request, o object, status int) {
	if to := o.headers.WebsiteRedirectLocation; to != "" {
		http.Redirect(w, r, to, http.StatusMovedPermanently)
		return
	}
	body, err := s.open(o, byteRange{start: 0, end: o.size - 1})
	if err != nil {
		writeWebsiteErr(w, r, asWebsiteErr(err, o.key))
		return
	}
	defer body.Close()
	h := w.Header()
	h.Set("Content-Type", o.contentType)
	h.Set("Content-Length", strconv.FormatInt(o.size, 10))
	h.Set("ETag", o.quotedETag())
	h.Set("Last-Modified", time.UnixMilli(o.modified).UTC().Format(http.TimeFormat))
	for name, value := range map[string]string{"Cache-Control": o.headers.CacheControl, "Content-Disposition": o.headers.ContentDisposition,
		"Content-Encoding": o.headers.ContentEncoding, "Content-Language": o.headers.ContentLanguage} {
		if value != "" {
			h.Set(name, value)
		}
	}
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		_, _ = io.Copy(w, body) // A failed write means the visitor has gone.
	}
}

// writeWebsiteErr sends an error page like S3's. Every value is escaped, because keys and
// bucket names come from users.
func writeWebsiteErr(w http.ResponseWriter, r *http.Request, e *websiteErr) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(e.status)
	if r.Method == http.MethodHead {
		return
	}
	title := fmt.Sprintf("%d %s", e.status, http.StatusText(e.status))
	var b strings.Builder
	fmt.Fprintf(&b, "<html>\n<head><title>%s</title></head>\n<body>\n<h1>%s</h1>\n<ul>\n", title, title)
	fields := append([][2]string{{"Code", e.code}, {"Message", e.message}}, e.fields...)
	fields = append(fields, [2]string{"RequestId", w.Header().Get("x-amz-request-id")})
	for _, f := range fields {
		fmt.Fprintf(&b, "<li>%s: %s</li>\n", f[0], html.EscapeString(f[1]))
	}
	b.WriteString("</ul>\n<hr/>\n</body>\n</html>\n")
	_, _ = io.WriteString(w, b.String()) // A failed write means the visitor has gone.
}
