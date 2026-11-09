package s3

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

// The groups an ACL can grant to, and the account that aws-exec-read grants to, as S3 names them.
const (
	allUsers           = "http://acs.amazonaws.com/groups/global/AllUsers"
	authenticatedUsers = "http://acs.amazonaws.com/groups/global/AuthenticatedUsers"
	logDelivery        = "http://acs.amazonaws.com/groups/s3/LogDelivery"
	execReadID         = "6aa5a366c34c1cbe25dc49211496e913e0351eb0e8c37aa3477e40942ec6b97c"

	maxGrants = 100
)

var (
	permissions   = []string{"FULL_CONTROL", "READ", "WRITE", "READ_ACP", "WRITE_ACP"}
	groupURIs     = []string{allUsers, authenticatedUsers, logDelivery}
	canonicalID64 = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func canonicalGrant(id, permission string) gen.Grant {
	return gen.Grant{Grantee: &gen.Grantee{Type: "CanonicalUser", ID: id}, Permission: permission}
}

func groupGrant(uri, permission string) gen.Grant {
	return gen.Grant{Grantee: &gen.Grantee{Type: "Group", URI: uri}, Permission: permission}
}

// grantsOf expands a stored ACL, a canned ACL's name or a JSON list of grants, into grants.
func grantsOf(stored, owner string) []gen.Grant {
	if strings.HasPrefix(stored, "[") {
		var grants []gen.Grant
		_ = json.Unmarshal([]byte(stored), &grants) // Only this package writes it, from valid grants.
		return grants
	}
	grants := []gen.Grant{canonicalGrant(owner, "FULL_CONTROL")}
	switch stored {
	case "public-read":
		grants = append(grants, groupGrant(allUsers, "READ"))
	case "public-read-write":
		grants = append(grants, groupGrant(allUsers, "READ"), groupGrant(allUsers, "WRITE"))
	case "authenticated-read":
		grants = append(grants, groupGrant(authenticatedUsers, "READ"))
	case "aws-exec-read":
		grants = append(grants, canonicalGrant(execReadID, "READ"))
	case "log-delivery-write":
		grants = append(grants, groupGrant(logDelivery, "WRITE"), groupGrant(logDelivery, "READ_ACP"))
	}
	return grants
}

// grantsPublic reports whether grants give access to everyone, or to every AWS account.
func grantsPublic(grants []gen.Grant) bool {
	return slices.ContainsFunc(grants, func(g gen.Grant) bool { return g.Grantee.URI == allUsers || g.Grantee.URI == authenticatedUsers })
}

// ownerOnly reports whether grants give access to the owner alone.
func ownerOnly(grants []gen.Grant, owner string) bool {
	return !slices.ContainsFunc(grants, func(g gen.Grant) bool { return g.Grantee.Type != "CanonicalUser" || g.Grantee.ID != owner })
}

// checkGrantee validates who a grant is for. S3 can't look up accounts by e-mail here.
func checkGrantee(g *gen.Grantee) error {
	switch {
	case g.Type == "AmazonCustomerByEmail":
		return s3Error("UnresolvableGrantByEmailAddress", http.StatusBadRequest, "The e-mail address you provided does not match any account on record.")
	case g.Type == "CanonicalUser" && !canonicalID64.MatchString(g.ID):
		return invalidArgument("Invalid id")
	case g.Type == "Group" && !slices.Contains(groupURIs, g.URI):
		return invalidArgument("Invalid group uri")
	case g.Type != "CanonicalUser" && g.Type != "Group":
		return malformedACL()
	}
	return nil
}

func malformedACL() error {
	return s3Error("MalformedACLError", http.StatusBadRequest, "The XML you provided was not well-formed or did not validate against our published schema")
}

// grantHeaders are the x-amz-grant-* headers of a request, by the permission each grants.
type grantHeaders map[string]string

// parse reads grant headers such as id="...", uri="...", in the order S3 lists permissions.
func (h grantHeaders) parse() ([]gen.Grant, error) {
	var grants []gen.Grant
	for _, permission := range permissions {
		if h[permission] == "" {
			continue
		}
		for _, item := range strings.Split(h[permission], ",") {
			kind, value, ok := strings.Cut(strings.TrimSpace(item), "=")
			value = strings.Trim(value, `"`)
			g := &gen.Grantee{}
			switch {
			case !ok:
				return nil, invalidArgument("Invalid argument")
			case kind == "id":
				g.Type, g.ID = "CanonicalUser", value
			case kind == "uri":
				g.Type, g.URI = "Group", value
			case kind == "emailAddress":
				g.Type, g.EmailAddress = "AmazonCustomerByEmail", value
			default:
				return nil, invalidArgument("Invalid argument")
			}
			if err := checkGrantee(g); err != nil {
				return nil, err
			}
			grants = append(grants, gen.Grant{Grantee: g, Permission: permission})
		}
	}
	return grants, nil
}

// aclChange is what a request to set an ACL sends: a canned ACL, grant headers or a body.
type aclChange struct {
	canned  string
	headers grantHeaders
	policy  *gen.AccessControlPolicy
}

// resolve validates an ACL change and returns the ACL to store and the grants it means.
func (c aclChange) resolve(owner string, canned []string) (string, []gen.Grant, error) {
	hasHeaders := slices.ContainsFunc(permissions, func(p string) bool { return c.headers[p] != "" })
	switch {
	case c.policy != nil && (c.canned != "" || hasHeaders):
		return "", nil, s3Error("UnexpectedContent", http.StatusBadRequest, "This request does not support content")
	case c.canned != "" && hasHeaders:
		return "", nil, invalidRequest("Specifying both Canned ACLs and Header Grants is not allowed")
	case c.canned != "" && !slices.Contains(canned, c.canned):
		return "", nil, invalidArgument("The x-amz-acl header value " + c.canned + " isn't valid")
	case c.canned != "":
		return c.canned, grantsOf(c.canned, owner), nil
	case !hasHeaders && c.policy == nil:
		e := s3Error("MissingSecurityHeader", http.StatusBadRequest, "Your request was missing a required header")
		e.Fields = map[string]any{"MissingHeaderName": "x-amz-acl"}
		return "", nil, e
	}
	grants, err := c.headers.parse()
	if c.policy != nil {
		grants, err = policyGrants(c.policy)
	}
	if err != nil {
		return "", nil, err
	}
	text, _ := json.Marshal(grants) // Grants hold only strings.
	return string(text), grants, nil
}

// policyGrants validates the grants of an AccessControlPolicy body, keeping only what S3 keeps.
func policyGrants(p *gen.AccessControlPolicy) ([]gen.Grant, error) {
	if len(p.Grants) > maxGrants {
		return nil, malformedACL()
	}
	grants := make([]gen.Grant, 0, len(p.Grants))
	for _, g := range p.Grants {
		if g.Grantee == nil || !slices.Contains(permissions, g.Permission) {
			return nil, malformedACL()
		}
		if err := checkGrantee(g.Grantee); err != nil {
			return nil, err
		}
		grantee := gen.Grantee{Type: g.Grantee.Type, ID: g.Grantee.ID, URI: g.Grantee.URI}
		grants = append(grants, gen.Grant{Grantee: &grantee, Permission: g.Permission})
	}
	return grants, nil
}

// checkACL applies the bucket's settings to a new ACL: without ACLs only the owner can be
// granted access, and the public access block refuses public grants.
func checkACL(b bucket, grants []gen.Grant, owner string) error {
	switch {
	case b.ownership == defaultOwnership && !ownerOnly(grants, owner):
		return s3Error("AccessControlListNotSupported", http.StatusBadRequest, "The bucket does not allow ACLs")
	case grantsPublic(grants) && b.blocks(blockPublicACLs):
		return publicACLsBlocked()
	}
	return nil
}

// PutBucketAcl replaces a bucket's ACL.
func (s *Service) PutBucketAcl(ctx context.Context, in *gen.PutBucketAclRequest) (*gen.Unit, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	owner := canonicalID(b.account)
	change := aclChange{canned: in.ACL, policy: in.AccessControlPolicy, headers: grantHeaders{"FULL_CONTROL": in.GrantFullControl, "READ": in.GrantRead,
		"WRITE": in.GrantWrite, "READ_ACP": in.GrantReadACP, "WRITE_ACP": in.GrantWriteACP}}
	stored, grants, err := change.resolve(owner, bucketACLs)
	if err != nil {
		return nil, err
	}
	if err := checkACL(b, grants, owner); err != nil {
		return nil, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE buckets SET acl = ? WHERE name = ?`, stored, in.Bucket)
	return &gen.Unit{}, err
}

// GetBucketAcl returns a bucket's ACL.
func (s *Service) GetBucketAcl(ctx context.Context, in *gen.GetBucketAclRequest) (*gen.GetBucketAclOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	owner := canonicalID(b.account)
	return &gen.GetBucketAclOutput{Owner: &gen.Owner{ID: owner}, Grants: grantsOf(b.acl, owner)}, nil
}

// PutObjectAcl replaces the ACL of an object's latest version, or of the one named.
func (s *Service) PutObjectAcl(ctx context.Context, in *gen.PutObjectAclRequest) (*gen.PutObjectAclOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	if err := requireChecksum(ctx, in.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	owner := canonicalID(b.account)
	change := aclChange{canned: in.ACL, policy: in.AccessControlPolicy, headers: grantHeaders{"FULL_CONTROL": in.GrantFullControl, "READ": in.GrantRead,
		"WRITE": in.GrantWrite, "READ_ACP": in.GrantReadACP, "WRITE_ACP": in.GrantWriteACP}}
	stored, grants, err := change.resolve(owner, objectACLs)
	if err != nil {
		return nil, err
	}
	if err := checkACL(b, grants, owner); err != nil {
		return nil, err
	}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		o, err := readVersion(ctx, tx, b, in.Key, in.VersionId)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET acl = ? WHERE bucket = ? AND key = ? AND version = ?`, stored, in.Bucket, in.Key, o.version); err != nil {
			return err
		}
		return s.notify(ctx, tx, "ObjectAcl:Put", o)
	})
	if err != nil {
		return nil, err
	}
	return &gen.PutObjectAclOutput{}, nil
}

// GetObjectAcl returns the ACL of an object's latest version, or of the one named.
func (s *Service) GetObjectAcl(ctx context.Context, in *gen.GetObjectAclRequest) (*gen.GetObjectAclOutput, error) {
	b, err := s.findBucket(ctx, in.Bucket, in.ExpectedBucketOwner, false)
	if err != nil {
		return nil, err
	}
	o, err := readVersion(ctx, s.db, b, in.Key, in.VersionId)
	if err != nil {
		return nil, err
	}
	owner := canonicalID(b.account)
	return &gen.GetObjectAclOutput{Owner: &gen.Owner{ID: owner}, Grants: grantsOf(o.acl, owner)}, nil
}
