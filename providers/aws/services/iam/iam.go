// Package iam implements the identity and policy resources of AWS IAM: roles, users, access
// keys, and managed and inline policies. Documents are validated as AWS validates them.
//
// IAM is global, so resources belong to an account and not a region. Names are unique
// without regard to case, as on AWS.
package iam

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed" // For conformance.json.
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel"
	"github.com/jyotipmishra/nexusstack/kernel/clock"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsquery"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/iam/policy"
)

const (
	defaultMaxItems   = 100
	maxMaxItems       = 1000
	keysPerUser       = 2
	minSession        = 3600
	maxSession        = 43200
	awsManagedPrefix  = "arn:aws:iam::aws:policy/"
	kindRole          = "role"
	kindUser          = "user"
	kindGroup         = "group"
	maxDescription    = 1000
	maxTags           = 50
	defaultPath       = "/"
	defaultVersionID  = "v1"
	accessKeyPrefix   = "AKIA"
	rolePrefix        = "AROA"
	userPrefix        = "AIDA"
	groupPrefix       = "AGPA"
	profilePrefix     = "AIPA"
	policyPrefix      = "ANPA"
	accessKeyIDLength = 16
)

var (
	entityName = regexp.MustCompile(`^[\w+=,.@-]{1,64}$`)
	policyName = regexp.MustCompile(`^[\w+=,.@-]{1,128}$`)
	validPath  = regexp.MustCompile(`^/([\x21-\x7e]{0,510}/)?$`)
)

var migrations = []string{`
CREATE TABLE roles (account TEXT NOT NULL, name TEXT NOT NULL COLLATE NOCASE, data TEXT NOT NULL, PRIMARY KEY (account, name));
CREATE TABLE users (account TEXT NOT NULL, name TEXT NOT NULL COLLATE NOCASE, data TEXT NOT NULL, PRIMARY KEY (account, name));
CREATE TABLE policies (account TEXT NOT NULL, name TEXT NOT NULL COLLATE NOCASE, arn TEXT NOT NULL UNIQUE, data TEXT NOT NULL, document TEXT NOT NULL, PRIMARY KEY (account, name));
CREATE TABLE attachments (account TEXT NOT NULL, kind TEXT NOT NULL, principal TEXT NOT NULL COLLATE NOCASE, policy_arn TEXT NOT NULL, PRIMARY KEY (account, kind, principal, policy_arn));
CREATE TABLE inline_policies (account TEXT NOT NULL, kind TEXT NOT NULL, principal TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE, document TEXT NOT NULL, PRIMARY KEY (account, kind, principal, name));
CREATE TABLE access_keys (access_key TEXT PRIMARY KEY, secret TEXT NOT NULL, account TEXT NOT NULL, user_name TEXT NOT NULL COLLATE NOCASE, data TEXT NOT NULL);
CREATE INDEX access_keys_user ON access_keys (account, user_name);
`, `
CREATE TABLE policy_versions (arn TEXT NOT NULL, version INTEGER NOT NULL, document TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY (arn, version));
INSERT INTO policy_versions SELECT arn, 1, document, CAST(strftime('%s', json_extract(data, '$.CreateDate')) AS INTEGER) FROM policies;
ALTER TABLE policies ADD COLUMN last_version INTEGER NOT NULL DEFAULT 1;
`, `
CREATE TABLE groups (account TEXT NOT NULL, name TEXT NOT NULL COLLATE NOCASE, data TEXT NOT NULL, PRIMARY KEY (account, name));
CREATE TABLE group_members (account TEXT NOT NULL, group_name TEXT NOT NULL COLLATE NOCASE, user_name TEXT NOT NULL COLLATE NOCASE,
	PRIMARY KEY (account, group_name, user_name));
CREATE INDEX group_members_user ON group_members (account, user_name);
`, `
CREATE TABLE instance_profiles (account TEXT NOT NULL, name TEXT NOT NULL COLLATE NOCASE, data TEXT NOT NULL, PRIMARY KEY (account, name));
CREATE TABLE profile_roles (account TEXT NOT NULL, profile TEXT NOT NULL COLLATE NOCASE, role TEXT NOT NULL COLLATE NOCASE, PRIMARY KEY (account, profile, role));
CREATE INDEX profile_roles_role ON profile_roles (account, role);
CREATE TABLE deletion_tasks (id TEXT PRIMARY KEY, account TEXT NOT NULL, status TEXT NOT NULL);
`, `
CREATE TABLE identity_providers (account TEXT NOT NULL, kind TEXT NOT NULL, arn TEXT NOT NULL, data TEXT NOT NULL, PRIMARY KEY (account, arn));
`, `
CREATE TABLE login_profiles (account TEXT NOT NULL, user_name TEXT NOT NULL COLLATE NOCASE, hash TEXT NOT NULL, created INTEGER NOT NULL,
	changed INTEGER NOT NULL, reset_required INTEGER NOT NULL, PRIMARY KEY (account, user_name));
CREATE TABLE password_history (account TEXT NOT NULL, user_name TEXT NOT NULL COLLATE NOCASE, hash TEXT NOT NULL, changed INTEGER NOT NULL);
CREATE INDEX password_history_user ON password_history (account, user_name);
CREATE TABLE account_settings (account TEXT PRIMARY KEY, alias TEXT UNIQUE, password_policy TEXT NOT NULL DEFAULT '');
`}

//go:embed conformance.json
var conformanceJSON []byte

var implemented = kernel.MustLevels(conformanceJSON)

// Service is the IAM service.
type Service struct {
	gen.Unimplemented
	db    *sql.DB
	clock clock.Clock
	ops   map[string]awsquery.Operation
}

// New returns an IAM service, ready to be started.
func New() *Service { return &Service{} }

// Descriptor reports the conformance level of every operation in the API.
func (s *Service) Descriptor() kernel.ServiceDescriptor {
	levels := map[string]kernel.Level{}
	for name := range gen.Operations(s) {
		levels[name] = kernel.LevelNone
		if level, ok := implemented[name]; ok {
			levels[name] = level
		}
	}
	return kernel.ServiceDescriptor{Name: gen.SigningName, Operations: levels}
}

// Start opens this service's database and brings its schema up to date.
func (s *Service) Start(ctx context.Context, k kernel.Kernel) error {
	db, err := k.Store.Open(gen.SigningName)
	if err != nil {
		return err
	}
	if err := store.Migrate(ctx, db, migrations); err != nil {
		return err
	}
	s.db, s.clock, s.ops = db, k.Clock, gen.Operations(s)
	return nil
}

// Stop has nothing to release, because the kernel owns the database.
func (s *Service) Stop(context.Context) error { return nil }

// Health reports whether the database is reachable.
func (s *Service) Health(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	awsquery.Serve(w, r, gen.Version, gen.XMLNamespace, s.ops)
}

func account(ctx context.Context) string {
	return kernel.PrincipalFrom(ctx).Scope.Get("account")
}

func (s *Service) now() *time.Time {
	t := s.clock.Now().UTC().Truncate(time.Second)
	return &t
}

func invalidInput(message string) error {
	return gen.NewInvalidInputExceptionError(message)
}

func noSuch(what, name string) error {
	return gen.NewNoSuchEntityExceptionError("The " + what + " with name " + name + " cannot be found.")
}

// newID returns an ID in the form AWS uses: a type prefix and 17 more characters.
func newID(prefix string) string { return prefix + rand.Text()[:17] }

// encodeDocument URL-encodes a policy document, as IAM returns them. Spaces become %20, so
// clients that decode with either form or path rules get the original back.
func encodeDocument(doc string) string {
	return strings.ReplaceAll(url.QueryEscape(doc), "+", "%20")
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func checkName(kind, name string, pattern *regexp.Regexp) error {
	if !pattern.MatchString(name) {
		return invalidInput("The " + kind + " name " + strconv.Quote(name) + " isn't valid. Use letters, numbers and the characters +=,.@-_")
	}
	return nil
}

// checkCommon validates the inputs most create operations share.
func checkCommon(path, description string, tags []gen.Tag) (string, error) {
	if path == "" {
		path = defaultPath
	}
	if !validPath.MatchString(path) {
		return "", invalidInput("Path must begin and end with /, such as /division/")
	}
	if len(description) > maxDescription {
		return "", invalidInput("Description must be at most 1000 characters")
	}
	if len(tags) > maxTags {
		return "", invalidInput("At most 50 tags are allowed")
	}
	return path, checkTags(tags)
}

func parsePolicy(doc string, kind policy.Kind, limit int) error {
	if _, err := policy.Parse(doc, kind, limit); err != nil {
		return gen.NewMalformedPolicyDocumentExceptionError(err.Error())
	}
	return nil
}

// getJSON reads one stored record into into, reporting whether it exists.
func (s *Service) getJSON(ctx context.Context, into any, query string, args ...any) (bool, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_ = json.Unmarshal([]byte(raw), into) // Written by this service from the same type.
	return true, nil
}

// listJSON reads every record a query returns, in one round trip.
func listJSON[T any](ctx context.Context, db *sql.DB, query string, args ...any) ([]T, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(json_group_array(json(data)), '[]') FROM (`+query+`)`, args...).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var out []T
	_ = json.Unmarshal([]byte(raw), &out) // Written by this service from the same type.
	return out, nil
}

// page applies IAM's Marker and MaxItems paging to a full list.
func page[T any](items []T, marker string, maxItems *int32) ([]T, string, *bool, error) {
	start := 0
	if marker != "" {
		n, err := strconv.Atoi(marker)
		if err != nil || n < 0 || n > len(items) {
			return nil, "", nil, invalidInput("Marker isn't valid. Use the value from the previous response")
		}
		start = n
	}
	limit := defaultMaxItems
	if maxItems != nil {
		limit = int(*maxItems)
		if limit < 1 || limit > maxMaxItems {
			return nil, "", nil, invalidInput("MaxItems must be between 1 and 1000")
		}
	}
	end := min(start+limit, len(items))
	truncated := end < len(items)
	next := ""
	if truncated {
		next = strconv.Itoa(end)
	}
	return items[start:end], next, &truncated, nil
}

func underPath[T any](items []T, prefix string, path func(T) string) []T {
	if prefix == "" {
		return items
	}
	return slices.DeleteFunc(items, func(item T) bool { return !strings.HasPrefix(path(item), prefix) })
}

// ---- Roles

func (s *Service) role(ctx context.Context, name string) (gen.Role, error) {
	var r gen.Role
	found, err := s.getJSON(ctx, &r, `SELECT data FROM roles WHERE account = ? AND name = ?`, account(ctx), name)
	if err == nil && !found {
		err = noSuch("role", name)
	}
	return r, err
}

func (s *Service) saveRole(ctx context.Context, r gen.Role) error {
	data, _ := json.Marshal(r) // A generated type always marshals.
	_, err := s.db.ExecContext(ctx, `UPDATE roles SET data = ? WHERE account = ? AND name = ?`, string(data), account(ctx), r.RoleName)
	return err
}

// presentRole URL-encodes the trust policy, as IAM returns it.
func presentRole(r gen.Role) *gen.Role {
	r.AssumeRolePolicyDocument = encodeDocument(r.AssumeRolePolicyDocument)
	return &r
}

// CreateRole creates a role with a trust policy.
func (s *Service) CreateRole(ctx context.Context, in *gen.CreateRoleRequest) (*gen.CreateRoleResponse, error) {
	if err := checkName("role", in.RoleName, entityName); err != nil {
		return nil, err
	}
	path, err := checkCommon(in.Path, in.Description, in.Tags)
	if err != nil {
		return nil, err
	}
	maxSessionDuration := int32(minSession)
	if in.MaxSessionDuration != nil {
		maxSessionDuration = *in.MaxSessionDuration
		if maxSessionDuration < minSession || maxSessionDuration > maxSession {
			return nil, invalidInput("MaxSessionDuration must be between 3600 and 43200")
		}
	}
	if err := parsePolicy(in.AssumeRolePolicyDocument, policy.Trust, policy.MaxTrust); err != nil {
		return nil, err
	}
	acct := account(ctx)
	r := gen.Role{
		RoleName: in.RoleName, RoleId: newID(rolePrefix), Path: path, Arn: "arn:aws:iam::" + acct + ":role" + path + in.RoleName,
		AssumeRolePolicyDocument: in.AssumeRolePolicyDocument, Description: in.Description,
		MaxSessionDuration: &maxSessionDuration, CreateDate: s.now(), Tags: in.Tags,
	}
	if r.PermissionsBoundary, err = s.boundary(ctx, in.PermissionsBoundary); err != nil {
		return nil, err
	}
	data, _ := json.Marshal(r) // A generated type always marshals.
	_, err = s.db.ExecContext(ctx, `INSERT INTO roles (account, name, data) VALUES (?, ?, ?)`, acct, in.RoleName, string(data))
	if isUniqueViolation(err) {
		return nil, gen.NewEntityAlreadyExistsExceptionError("Role with name " + in.RoleName + " already exists.")
	}
	if err != nil {
		return nil, err
	}
	return &gen.CreateRoleResponse{Role: presentRole(r)}, nil
}

// GetRole returns a role.
func (s *Service) GetRole(ctx context.Context, in *gen.GetRoleRequest) (*gen.GetRoleResponse, error) {
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	return &gen.GetRoleResponse{Role: presentRole(r)}, nil
}

// ListRoles lists roles in name order, optionally under a path.
func (s *Service) ListRoles(ctx context.Context, in *gen.ListRolesRequest) (*gen.ListRolesResponse, error) {
	roles, err := listJSON[gen.Role](ctx, s.db, `SELECT data FROM roles WHERE account = ? ORDER BY name`, account(ctx))
	if err != nil {
		return nil, err
	}
	roles = underPath(roles, in.PathPrefix, func(r gen.Role) string { return r.Path })
	items, marker, truncated, err := page(roles, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	for i := range items {
		items[i] = *presentRole(items[i])
	}
	return &gen.ListRolesResponse{Roles: items, Marker: marker, IsTruncated: truncated}, nil
}

// UpdateAssumeRolePolicy replaces a role's trust policy.
func (s *Service) UpdateAssumeRolePolicy(ctx context.Context, in *gen.UpdateAssumeRolePolicyRequest) (*gen.Unit, error) {
	if err := parsePolicy(in.PolicyDocument, policy.Trust, policy.MaxTrust); err != nil {
		return nil, err
	}
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	r.AssumeRolePolicyDocument = in.PolicyDocument
	if err := s.saveRole(ctx, r); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// inUse counts what's still attached to a role, user or group: policies, a user's access keys,
// group memberships and login profile, a group's members, and the instance profiles a role is in. As on AWS, they must be removed first.
func (s *Service) inUse(ctx context.Context, kind, name string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM attachments WHERE account = ?1 AND kind = ?2 AND principal = ?3) +
		(SELECT COUNT(*) FROM inline_policies WHERE account = ?1 AND kind = ?2 AND principal = ?3) +
		(SELECT COUNT(*) FROM access_keys WHERE account = ?1 AND user_name = ?3 AND ?2 = 'user') +
		(SELECT COUNT(*) FROM group_members WHERE account = ?1 AND user_name = ?3 AND ?2 = 'user') +
		(SELECT COUNT(*) FROM group_members WHERE account = ?1 AND group_name = ?3 AND ?2 = 'group') +
		(SELECT COUNT(*) FROM profile_roles WHERE account = ?1 AND role = ?3 AND ?2 = 'role') +
		(SELECT COUNT(*) FROM login_profiles WHERE account = ?1 AND user_name = ?3 AND ?2 = 'user')`,
		account(ctx), kind, name).Scan(&n)
	return n, err
}

// deleteEntity removes a role or user, refusing while anything is attached to it.
func (s *Service) deleteEntity(ctx context.Context, kind, table, name string) error {
	n, err := s.inUse(ctx, kind, name)
	if err != nil {
		return err
	}
	if n > 0 {
		return gen.NewDeleteConflictExceptionError("Cannot delete entity, must remove policies, access keys, login profiles, group memberships, members and instance profiles first.")
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM `+table+` WHERE account = ? AND name = ?`, account(ctx), name)
	return err
}

// DeleteRole deletes a role with nothing attached. A service-linked role is deleted with
// DeleteServiceLinkedRole instead, as on AWS.
func (s *Service) DeleteRole(ctx context.Context, in *gen.DeleteRoleRequest) (*gen.Unit, error) {
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	if isServiceLinked(r) {
		return nil, gen.NewUnmodifiableEntityExceptionError("Cannot perform the operation on the protected role '" + r.RoleName + "' - this role is only modifiable by AWS")
	}
	if err := s.deleteEntity(ctx, kindRole, "roles", in.RoleName); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ---- Managed policies

type storedPolicy struct {
	policy   gen.Policy
	document string
}

func (s *Service) policyByARN(ctx context.Context, arn string) (storedPolicy, error) {
	var p storedPolicy
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT data, document FROM policies WHERE arn = ? AND account = ?`, arn, account(ctx)).Scan(&raw, &p.document)
	if errors.Is(err, sql.ErrNoRows) {
		return p, gen.NewNoSuchEntityExceptionError("Policy " + arn + " does not exist or is not attachable.")
	}
	if err != nil {
		return p, err
	}
	_ = json.Unmarshal([]byte(raw), &p.policy) // Written by this service from the same type.
	var attached, boundaries int32
	err = s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM attachments WHERE policy_arn = ?1),
		(SELECT COUNT(*) FROM roles WHERE account = ?2 AND json_extract(data, '$.PermissionsBoundary.PermissionsBoundaryArn') = ?1) +
		(SELECT COUNT(*) FROM users WHERE account = ?2 AND json_extract(data, '$.PermissionsBoundary.PermissionsBoundaryArn') = ?1)`, arn, account(ctx)).
		Scan(&attached, &boundaries)
	p.policy.AttachmentCount, p.policy.PermissionsBoundaryUsageCount = &attached, &boundaries
	return p, err
}

// CreatePolicy creates a customer managed policy, as version v1.
func (s *Service) CreatePolicy(ctx context.Context, in *gen.CreatePolicyRequest) (*gen.CreatePolicyResponse, error) {
	if err := checkName("policy", in.PolicyName, policyName); err != nil {
		return nil, err
	}
	path, err := checkCommon(in.Path, in.Description, in.Tags)
	if err != nil {
		return nil, err
	}
	if err := parsePolicy(in.PolicyDocument, policy.Identity, policy.MaxManaged); err != nil {
		return nil, err
	}
	acct, attachable, zero := account(ctx), true, int32(0)
	p := gen.Policy{
		PolicyName: in.PolicyName, PolicyId: newID(policyPrefix), Path: path, Arn: "arn:aws:iam::" + acct + ":policy" + path + in.PolicyName,
		Description: in.Description, DefaultVersionId: defaultVersionID, IsAttachable: &attachable,
		AttachmentCount: &zero, PermissionsBoundaryUsageCount: &zero, CreateDate: s.now(), UpdateDate: s.now(), Tags: in.Tags,
	}
	data, _ := json.Marshal(p) // A generated type always marshals.
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO policies (account, name, arn, data, document) VALUES (?, ?, ?, ?, ?)`,
			acct, in.PolicyName, p.Arn, string(data), in.PolicyDocument); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO policy_versions (arn, version, document, created) VALUES (?, 1, ?, ?)`, p.Arn, in.PolicyDocument, p.CreateDate.Unix())
		return err
	})
	if isUniqueViolation(err) {
		return nil, gen.NewEntityAlreadyExistsExceptionError("A policy called " + in.PolicyName + " already exists. Duplicate names are not allowed.")
	}
	if err != nil {
		return nil, err
	}
	return &gen.CreatePolicyResponse{Policy: &p}, nil
}

// GetPolicy returns a customer managed policy.
func (s *Service) GetPolicy(ctx context.Context, in *gen.GetPolicyRequest) (*gen.GetPolicyResponse, error) {
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	return &gen.GetPolicyResponse{Policy: &p.policy}, nil
}

// ListPolicies lists the account's customer managed policies.
func (s *Service) ListPolicies(ctx context.Context, in *gen.ListPoliciesRequest) (*gen.ListPoliciesResponse, error) {
	if in.Scope == "AWS" {
		return nil, awserr.Unsupported("Listing AWS managed policies")
	}
	policies, err := listJSON[gen.Policy](ctx, s.db, `SELECT data FROM policies WHERE account = ? ORDER BY name`, account(ctx))
	if err != nil {
		return nil, err
	}
	policies = underPath(policies, in.PathPrefix, func(p gen.Policy) string { return p.Path })
	items, marker, truncated, err := page(policies, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListPoliciesResponse{Policies: items, Marker: marker, IsTruncated: truncated}, nil
}

// DeletePolicy deletes a customer managed policy that isn't attached anywhere.
func (s *Service) DeletePolicy(ctx context.Context, in *gen.DeletePolicyRequest) (*gen.Unit, error) {
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	switch {
	case *p.policy.AttachmentCount > 0:
		return nil, gen.NewDeleteConflictExceptionError("Cannot delete a policy attached to entities.")
	case *p.policy.PermissionsBoundaryUsageCount > 0:
		return nil, gen.NewDeleteConflictExceptionError("Cannot delete a policy used as a permissions boundary.")
	}
	// As on AWS, a policy's other versions must be deleted first. The default goes with it.
	var versions int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM policy_versions WHERE arn = ?`, in.PolicyArn).Scan(&versions); err != nil {
		return nil, err
	}
	if versions > 1 {
		return nil, gen.NewDeleteConflictExceptionError("This policy has more than one version. Before you delete a policy, you must delete the policy's versions. The default version is deleted with the policy.")
	}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM policy_versions WHERE arn = ?`, in.PolicyArn); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM policies WHERE arn = ?`, in.PolicyArn)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ---- Attachments, shared by roles and users

// attachable checks that a policy can be attached. AWS managed policies are accepted by ARN,
// because their documents aren't bundled yet.
func (s *Service) attachable(ctx context.Context, arn string) error {
	if strings.HasPrefix(arn, awsManagedPrefix) {
		return nil
	}
	_, err := s.policyByARN(ctx, arn)
	return err
}

func (s *Service) attach(ctx context.Context, kind, principal, arn string) error {
	if err := s.attachable(ctx, arn); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO attachments (account, kind, principal, policy_arn) VALUES (?, ?, ?, ?)`, account(ctx), kind, principal, arn)
	return err
}

func (s *Service) detach(ctx context.Context, kind, principal, arn string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM attachments WHERE account = ? AND kind = ? AND principal = ? AND policy_arn = ?`, account(ctx), kind, principal, arn)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return gen.NewNoSuchEntityExceptionError("Policy " + arn + " was not found.")
	}
	return nil
}

func (s *Service) attached(ctx context.Context, kind, principal string, marker string, maxItems *int32) ([]gen.AttachedPolicy, string, *bool, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(json_group_array(policy_arn), '[]') FROM (SELECT policy_arn FROM attachments WHERE account = ? AND kind = ? AND principal = ? ORDER BY policy_arn)`,
		account(ctx), kind, principal).Scan(&raw)
	if err != nil {
		return nil, "", nil, err
	}
	var arns []string
	_ = json.Unmarshal([]byte(raw), &arns) // Produced by SQLite from text values.
	out := make([]gen.AttachedPolicy, len(arns))
	for i, arn := range arns {
		out[i] = gen.AttachedPolicy{PolicyArn: arn, PolicyName: arn[strings.LastIndex(arn, "/")+1:]}
	}
	return page(out, marker, maxItems)
}

// AttachRolePolicy attaches a managed policy to a role.
func (s *Service) AttachRolePolicy(ctx context.Context, in *gen.AttachRolePolicyRequest) (*gen.Unit, error) {
	if _, err := s.role(ctx, in.RoleName); err != nil {
		return nil, err
	}
	if err := s.attach(ctx, kindRole, in.RoleName, in.PolicyArn); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DetachRolePolicy detaches a managed policy from a role.
func (s *Service) DetachRolePolicy(ctx context.Context, in *gen.DetachRolePolicyRequest) (*gen.Unit, error) {
	if _, err := s.role(ctx, in.RoleName); err != nil {
		return nil, err
	}
	if err := s.detach(ctx, kindRole, in.RoleName, in.PolicyArn); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListAttachedRolePolicies lists the managed policies attached to a role.
func (s *Service) ListAttachedRolePolicies(ctx context.Context, in *gen.ListAttachedRolePoliciesRequest) (*gen.ListAttachedRolePoliciesResponse, error) {
	if _, err := s.role(ctx, in.RoleName); err != nil {
		return nil, err
	}
	items, marker, truncated, err := s.attached(ctx, kindRole, in.RoleName, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListAttachedRolePoliciesResponse{AttachedPolicies: items, Marker: marker, IsTruncated: truncated}, nil
}

// ---- Users

func (s *Service) user(ctx context.Context, name string) (gen.User, error) {
	var u gen.User
	found, err := s.getJSON(ctx, &u, `SELECT data FROM users WHERE account = ? AND name = ?`, account(ctx), name)
	if err == nil && !found {
		err = noSuch("user", name)
	}
	return u, err
}

// CreateUser creates a user.
func (s *Service) CreateUser(ctx context.Context, in *gen.CreateUserRequest) (*gen.CreateUserResponse, error) {
	if err := checkName("user", in.UserName, entityName); err != nil {
		return nil, err
	}
	path, err := checkCommon(in.Path, "", in.Tags)
	if err != nil {
		return nil, err
	}
	acct := account(ctx)
	u := gen.User{UserName: in.UserName, UserId: newID(userPrefix), Path: path, Arn: "arn:aws:iam::" + acct + ":user" + path + in.UserName, CreateDate: s.now(), Tags: in.Tags}
	if u.PermissionsBoundary, err = s.boundary(ctx, in.PermissionsBoundary); err != nil {
		return nil, err
	}
	data, _ := json.Marshal(u) // A generated type always marshals.
	_, err = s.db.ExecContext(ctx, `INSERT INTO users (account, name, data) VALUES (?, ?, ?)`, acct, in.UserName, string(data))
	if isUniqueViolation(err) {
		return nil, gen.NewEntityAlreadyExistsExceptionError("User with name " + in.UserName + " already exists.")
	}
	if err != nil {
		return nil, err
	}
	return &gen.CreateUserResponse{User: &u}, nil
}

// GetUser returns a user. With no name, it describes the caller: the IAM user whose access key
// signed the request, or otherwise the account root.
func (s *Service) GetUser(ctx context.Context, in *gen.GetUserRequest) (*gen.GetUserResponse, error) {
	if in.UserName == "" {
		u, err := s.callerUser(ctx)
		if isCode(err, "InvalidUserType") {
			acct := account(ctx)
			return &gen.GetUserResponse{User: &gen.User{UserId: acct, Arn: "arn:aws:iam::" + acct + ":root", Path: defaultPath}}, nil
		}
		if err != nil {
			return nil, err
		}
		return &gen.GetUserResponse{User: &u}, nil
	}
	u, err := s.user(ctx, in.UserName)
	if err != nil {
		return nil, err
	}
	return &gen.GetUserResponse{User: &u}, nil
}

// ListUsers lists users in name order, optionally under a path.
func (s *Service) ListUsers(ctx context.Context, in *gen.ListUsersRequest) (*gen.ListUsersResponse, error) {
	users, err := listJSON[gen.User](ctx, s.db, `SELECT data FROM users WHERE account = ? ORDER BY name`, account(ctx))
	if err != nil {
		return nil, err
	}
	users = underPath(users, in.PathPrefix, func(u gen.User) string { return u.Path })
	items, marker, truncated, err := page(users, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListUsersResponse{Users: items, Marker: marker, IsTruncated: truncated}, nil
}

// DeleteUser deletes a user with no policies or access keys.
func (s *Service) DeleteUser(ctx context.Context, in *gen.DeleteUserRequest) (*gen.Unit, error) {
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	if err := s.deleteEntity(ctx, kindUser, "users", in.UserName); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// AttachUserPolicy attaches a managed policy to a user.
func (s *Service) AttachUserPolicy(ctx context.Context, in *gen.AttachUserPolicyRequest) (*gen.Unit, error) {
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	if err := s.attach(ctx, kindUser, in.UserName, in.PolicyArn); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DetachUserPolicy detaches a managed policy from a user.
func (s *Service) DetachUserPolicy(ctx context.Context, in *gen.DetachUserPolicyRequest) (*gen.Unit, error) {
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	if err := s.detach(ctx, kindUser, in.UserName, in.PolicyArn); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListAttachedUserPolicies lists the managed policies attached to a user.
func (s *Service) ListAttachedUserPolicies(ctx context.Context, in *gen.ListAttachedUserPoliciesRequest) (*gen.ListAttachedUserPoliciesResponse, error) {
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	items, marker, truncated, err := s.attached(ctx, kindUser, in.UserName, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListAttachedUserPoliciesResponse{AttachedPolicies: items, Marker: marker, IsTruncated: truncated}, nil
}

// ---- Access keys

// CreateAccessKey creates a key for a user. As on AWS, a user may have at most two.
func (s *Service) CreateAccessKey(ctx context.Context, in *gen.CreateAccessKeyRequest) (*gen.CreateAccessKeyResponse, error) {
	if in.UserName == "" {
		return nil, invalidInput("Specify UserName. Access keys for the account root aren't supported")
	}
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	keys, err := listJSON[gen.AccessKeyMetadata](ctx, s.db, `SELECT data FROM access_keys WHERE account = ? AND user_name = ?`, account(ctx), in.UserName)
	if err != nil {
		return nil, err
	}
	if len(keys) >= keysPerUser {
		return nil, gen.NewLimitExceededExceptionError("Cannot exceed quota for AccessKeysPerUser: 2")
	}
	key := gen.AccessKey{
		AccessKeyId: accessKeyPrefix + rand.Text()[:accessKeyIDLength], SecretAccessKey: (rand.Text() + rand.Text())[:40],
		UserName: in.UserName, Status: "Active", CreateDate: s.now(),
	}
	meta, _ := json.Marshal(gen.AccessKeyMetadata{AccessKeyId: key.AccessKeyId, UserName: key.UserName, Status: key.Status, CreateDate: key.CreateDate}) // A generated type always marshals.
	_, err = s.db.ExecContext(ctx, `INSERT INTO access_keys (access_key, secret, account, user_name, data) VALUES (?, ?, ?, ?, ?)`,
		key.AccessKeyId, key.SecretAccessKey, account(ctx), in.UserName, string(meta))
	if err != nil {
		return nil, err
	}
	return &gen.CreateAccessKeyResponse{AccessKey: &key}, nil
}

// ListAccessKeys lists a user's keys, without their secrets.
func (s *Service) ListAccessKeys(ctx context.Context, in *gen.ListAccessKeysRequest) (*gen.ListAccessKeysResponse, error) {
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	keys, err := listJSON[gen.AccessKeyMetadata](ctx, s.db, `SELECT data FROM access_keys WHERE account = ? AND user_name = ? ORDER BY access_key`, account(ctx), in.UserName)
	if err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(keys, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListAccessKeysResponse{AccessKeyMetadata: items, Marker: marker, IsTruncated: truncated}, nil
}

// DeleteAccessKey deletes one of a user's keys.
func (s *Service) DeleteAccessKey(ctx context.Context, in *gen.DeleteAccessKeyRequest) (*gen.Unit, error) {
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM access_keys WHERE access_key = ? AND account = ? AND user_name = ?`, in.AccessKeyId, account(ctx), in.UserName)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return nil, gen.NewNoSuchEntityExceptionError("The Access Key with id " + in.AccessKeyId + " cannot be found.")
	}
	return &gen.Unit{}, nil
}
