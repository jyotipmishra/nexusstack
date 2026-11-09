package s3

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const (
	defaultRegion     = "us-east-1"
	defaultOwnership  = "BucketOwnerEnforced"
	defaultACL        = "private"
	maxBuckets        = 10000
	maxTags           = 50
	maxTagKeyLength   = 128
	maxTagValueLength = 256
)

var (
	validBucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	validRegion     = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
	// Names with these prefixes and suffixes are reserved for S3's own features.
	reservedPrefixes = []string{"xn--", "sthree-", "amzn-s3-demo-"}
	reservedSuffixes = []string{"-s3alias", "--ol-s3", ".mrap", "--x-s3", "--table-s3"}
	ownerships       = []string{"BucketOwnerEnforced", "BucketOwnerPreferred", "ObjectWriter"}
	bucketACLs       = []string{"private", "public-read", "public-read-write", "authenticated-read", "log-delivery-write"}
)

// checkBucketName applies the general purpose bucket naming rules.
func checkBucketName(name string) error {
	ok := validBucketName.MatchString(name) && !strings.Contains(name, "..") && net.ParseIP(name) == nil
	for _, p := range reservedPrefixes {
		ok = ok && !strings.HasPrefix(name, p)
	}
	for _, suffix := range reservedSuffixes {
		ok = ok && !strings.HasSuffix(name, suffix)
	}
	if !ok {
		e := s3Error("InvalidBucketName", http.StatusBadRequest, "The specified bucket is not valid.")
		e.Fields = map[string]any{"BucketName": name}
		return e
	}
	return nil
}

// bucketRegion decides where a new bucket goes. Requests through us-east-1 can create a
// bucket in any region, as on AWS. Other regions accept only their own.
func bucketRegion(cfg *gen.CreateBucketConfiguration, region string) (location, target string, err error) {
	if cfg != nil {
		location = cfg.LocationConstraint
	}
	incompatible := func(what string) error {
		return s3Error("IllegalLocationConstraintException", http.StatusBadRequest,
			"The "+what+" location constraint is incompatible for the region specific endpoint this request was sent to.")
	}
	switch {
	case location == "" && region != defaultRegion:
		return "", "", incompatible("unspecified")
	case location == "":
		return "", defaultRegion, nil
	case location == defaultRegion || location != "EU" && !validRegion.MatchString(location):
		return "", "", s3Error("InvalidLocationConstraint", http.StatusBadRequest, "The specified location-constraint is not valid")
	}
	target = location
	if location == "EU" {
		target = "eu-west-1"
	}
	if region != defaultRegion && region != target {
		return "", "", incompatible(location)
	}
	return location, target, nil
}

func checkTags(tags []gen.Tag) error {
	invalid := func(message string) error { return s3Error("InvalidTag", http.StatusBadRequest, message) }
	if len(tags) > maxTags {
		return invalid("Object tags cannot be greater than 50")
	}
	seen := map[string]bool{}
	for _, t := range tags {
		switch {
		case t.Key == "" || len(t.Key) > maxTagKeyLength:
			return invalid("The TagKey you have provided is invalid")
		case len(t.Value) > maxTagValueLength:
			return invalid("The TagValue you have provided is invalid")
		case strings.HasPrefix(t.Key, "aws:"):
			return invalid("System tags cannot be added/updated by requester")
		case seen[t.Key]:
			return invalid("Cannot provide multiple Tags with the same key")
		}
		seen[t.Key] = true
	}
	return nil
}

// checkCreateBucket validates the settings of a new bucket, returning its ownership and ACL.
func checkCreateBucket(in *gen.CreateBucketRequest) (ownership, acl string, err error) {
	ownership, acl = in.ObjectOwnership, in.ACL
	if ownership == "" {
		ownership = defaultOwnership
	}
	if acl == "" {
		acl = defaultACL
	}
	grants := in.GrantFullControl + in.GrantRead + in.GrantReadACP + in.GrantWrite + in.GrantWriteACP
	cfg := in.CreateBucketConfiguration
	switch {
	case !slices.Contains(ownerships, ownership):
		return "", "", invalidArgument("Invalid x-amz-object-ownership header: " + ownership)
	case !slices.Contains(bucketACLs, acl):
		return "", "", invalidArgument("The x-amz-acl header value " + acl + " isn't valid")
	case ownership == defaultOwnership && (acl != defaultACL || grants != ""):
		return "", "", s3Error("InvalidBucketAclWithObjectOwnership", http.StatusBadRequest, "Bucket cannot have ACLs set with ObjectOwnership's BucketOwnerEnforced setting")
	case grants != "":
		return "", "", awserr.Unsupported("Grant headers")
	case in.BucketNamespace != "" && in.BucketNamespace != "global":
		return "", "", awserr.Unsupported("Account regional bucket namespaces")
	case cfg != nil && (cfg.Bucket != nil || cfg.Location != nil):
		return "", "", awserr.Unsupported("Directory buckets")
	}
	if cfg != nil {
		if err := checkTags(cfg.Tags); err != nil {
			return "", "", err
		}
	}
	return ownership, acl, nil
}

// CreateBucket creates a general purpose bucket.
func (s *Service) CreateBucket(ctx context.Context, in *gen.CreateBucketRequest) (*gen.CreateBucketOutput, error) {
	account, region := scope(ctx)
	if err := checkBucketName(in.Bucket); err != nil {
		return nil, err
	}
	location, target, err := bucketRegion(in.CreateBucketConfiguration, region)
	if err != nil {
		return nil, err
	}
	ownership, acl, err := checkCreateBucket(in)
	if err != nil {
		return nil, err
	}
	var tags []gen.Tag
	if in.CreateBucketConfiguration != nil {
		tags = in.CreateBucketConfiguration.Tags
	}
	// A new bucket blocks public ACLs, so it can't be created with one. An existing bucket
	// can be given one again only if its public access block allows it.
	publicACL := slices.Contains(publicACLs, acl)
	aclBlocked := s3Error("InvalidBucketAclWithBlockPublicAccessError", http.StatusBadRequest, "Bucket cannot have public ACLs set with BlockPublicAccess enabled")
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		existing := bucket{name: in.Bucket}
		err := tx.QueryRowContext(ctx, `SELECT account, region, public_access FROM buckets WHERE name = ?`, in.Bucket).
			Scan(&existing.account, &existing.region, &existing.publicAccess)
		owner, existingRegion := existing.account, existing.region
		switch {
		case errors.Is(err, sql.ErrNoRows) && publicACL:
			return aclBlocked
		case errors.Is(err, sql.ErrNoRows):
			// A bucket created with Object Lock is versioned, and stays so.
			versioning, lock := "", ""
			if in.ObjectLockEnabledForBucket != nil && *in.ObjectLockEnabledForBucket {
				versioning, lock = versioningEnabled, `{"ObjectLockEnabled":"Enabled"}`
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO buckets (name, account, region, location, created, ownership, acl, tags, versioning, object_lock)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, in.Bucket, account, target, location, s.nowMillis(), ownership, acl, tagsJSON(tags), versioning, lock)
			return err
		case err != nil:
			return err
		case owner != account:
			return gen.NewBucketAlreadyExistsError("The requested bucket name is not available. The bucket namespace is shared by all users of the system. Please select a different name and try again.")
		case existingRegion != defaultRegion || target != defaultRegion:
			return gen.NewBucketAlreadyOwnedByYouError("Your previous request to create the named bucket succeeded and you already own it.")
		case publicACL && existing.blocks(blockPublicACLs):
			return aclBlocked
		}
		// In us-east-1, creating a bucket you already own succeeds and resets its ACL.
		_, err = tx.ExecContext(ctx, `UPDATE buckets SET acl = ? WHERE name = ?`, acl, in.Bucket)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.CreateBucketOutput{Location: "/" + in.Bucket}, nil
}

// DeleteBucket deletes a bucket.
func (s *Service) DeleteBucket(ctx context.Context, in *gen.DeleteBucketRequest) (*gen.Unit, error) {
	if _, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false); err != nil {
		return nil, err
	}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var empty bool
		if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM objects WHERE bucket = ?)`, in.Bucket).Scan(&empty); err != nil {
			return err
		}
		if !empty {
			e := s3Error("BucketNotEmpty", http.StatusConflict, "The bucket you tried to delete is not empty")
			e.Fields = map[string]any{"BucketName": in.Bucket}
			return e
		}
		// Uploads in progress go with the bucket.
		_, err := tx.ExecContext(ctx, `DELETE FROM upload_parts WHERE upload IN (SELECT id FROM uploads WHERE bucket = ?)`, in.Bucket)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM bucket_configs WHERE bucket = ?`, in.Bucket); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE bucket = ?`, in.Bucket); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM buckets WHERE name = ?`, in.Bucket)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// HeadBucket reports whether a bucket exists and the caller can use it, and its region.
func (s *Service) HeadBucket(ctx context.Context, in *gen.HeadBucketRequest) (*gen.HeadBucketOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	alias := false
	return &gen.HeadBucketOutput{BucketRegion: b.region, AccessPointAlias: &alias}, nil
}

// GetBucketLocation returns the location constraint a bucket was created with. It works
// through any region, because clients use it to find a bucket's region.
func (s *Service) GetBucketLocation(ctx context.Context, in *gen.GetBucketLocationRequest) (*gen.GetBucketLocationOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, true)
	if err != nil {
		return nil, err
	}
	return &gen.GetBucketLocationOutput{LocationConstraint: b.location}, nil
}

func encodeToken(name string) string { return base64.RawURLEncoding.EncodeToString([]byte(name)) }

func decodeToken(token string) (string, error) {
	name, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(name) == 0 {
		return "", invalidArgument("The continuation token provided is incorrect")
	}
	return string(name), nil
}

// ListBuckets lists the caller's buckets in every region, in name order.
func (s *Service) ListBuckets(ctx context.Context, in *gen.ListBucketsRequest) (*gen.ListBucketsOutput, error) {
	account, _ := scope(ctx)
	limit := maxBuckets
	if in.MaxBuckets != nil {
		if *in.MaxBuckets < 1 || *in.MaxBuckets > maxBuckets {
			return nil, invalidArgument("max-buckets must be between 1 and 10000")
		}
		limit = int(*in.MaxBuckets)
	}
	after := ""
	if in.ContinuationToken != "" {
		var err error
		if after, err = decodeToken(in.ContinuationToken); err != nil {
			return nil, err
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name, region, created FROM buckets
		WHERE account = ? AND name > ? AND substr(name, 1, length(?)) = ? AND (? = '' OR region = ?)
		ORDER BY name LIMIT ?`, account, after, in.Prefix, in.Prefix, in.BucketRegion, in.BucketRegion, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// AWS reports each bucket's region only when the request has a parameter.
	withRegion := in.MaxBuckets != nil || in.ContinuationToken != "" || in.Prefix != "" || in.BucketRegion != ""
	out := &gen.ListBucketsOutput{Owner: &gen.Owner{ID: canonicalID(account)}, Prefix: in.Prefix, Buckets: []gen.Bucket{}}
	for rows.Next() {
		var b gen.Bucket
		var created int64
		if err := rows.Scan(&b.Name, &b.BucketRegion, &created); err != nil {
			return nil, err
		}
		if len(out.Buckets) == limit {
			out.ContinuationToken = encodeToken(out.Buckets[limit-1].Name)
			break
		}
		if !withRegion {
			b.BucketRegion = ""
		}
		when := time.UnixMilli(created).UTC()
		b.CreationDate = &when
		out.Buckets = append(out.Buckets, b)
	}
	return out, rows.Err()
}
