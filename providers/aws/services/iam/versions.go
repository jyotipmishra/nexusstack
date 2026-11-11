package iam

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/iam/policy"
)

// maxPolicyVersions is how many versions a managed policy can keep.
const maxPolicyVersions = 5

// ---- Permissions boundaries

// boundary checks a permissions boundary's policy and returns it as attached. An empty ARN
// is no boundary. AWS managed policies are accepted by ARN, as attachments are.
func (s *Service) boundary(ctx context.Context, arn string) (*gen.AttachedPermissionsBoundary, error) {
	if arn == "" {
		return nil, nil
	}
	if err := s.attachable(ctx, arn); err != nil {
		return nil, err
	}
	return &gen.AttachedPermissionsBoundary{PermissionsBoundaryArn: arn, PermissionsBoundaryType: "PermissionsBoundaryPolicy"}, nil
}

// PutRolePermissionsBoundary sets or replaces a role's permissions boundary.
func (s *Service) PutRolePermissionsBoundary(ctx context.Context, in *gen.PutRolePermissionsBoundaryRequest) (*gen.Unit, error) {
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	if r.PermissionsBoundary, err = s.boundary(ctx, in.PermissionsBoundary); err != nil {
		return nil, err
	}
	if err := s.saveRole(ctx, r); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DeleteRolePermissionsBoundary removes a role's permissions boundary.
func (s *Service) DeleteRolePermissionsBoundary(ctx context.Context, in *gen.DeleteRolePermissionsBoundaryRequest) (*gen.Unit, error) {
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	r.PermissionsBoundary = nil
	if err := s.saveRole(ctx, r); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// PutUserPermissionsBoundary sets or replaces a user's permissions boundary.
func (s *Service) PutUserPermissionsBoundary(ctx context.Context, in *gen.PutUserPermissionsBoundaryRequest) (*gen.Unit, error) {
	u, err := s.user(ctx, in.UserName)
	if err != nil {
		return nil, err
	}
	if u.PermissionsBoundary, err = s.boundary(ctx, in.PermissionsBoundary); err != nil {
		return nil, err
	}
	if err := s.updateUser(ctx, u); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DeleteUserPermissionsBoundary removes a user's permissions boundary.
func (s *Service) DeleteUserPermissionsBoundary(ctx context.Context, in *gen.DeleteUserPermissionsBoundaryRequest) (*gen.Unit, error) {
	u, err := s.user(ctx, in.UserName)
	if err != nil {
		return nil, err
	}
	u.PermissionsBoundary = nil
	if err := s.updateUser(ctx, u); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ---- Policy versions

func versionID(n int) string { return "v" + strconv.Itoa(n) }

// versionNumber reads a version ID such as v3. Anything else names no version.
func versionNumber(id string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "v"))
	if err != nil || !strings.HasPrefix(id, "v") || n < 1 {
		return 0
	}
	return n
}

func noSuchVersion(arn, id string) error {
	return gen.NewNoSuchEntityExceptionError("Policy " + arn + " version " + id + " does not exist or is not attachable.")
}

// GetPolicyVersion returns one version of a policy, with its document.
func (s *Service) GetPolicyVersion(ctx context.Context, in *gen.GetPolicyVersionRequest) (*gen.GetPolicyVersionResponse, error) {
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	var doc string
	var created int64
	err = s.db.QueryRowContext(ctx, `SELECT document, created FROM policy_versions WHERE arn = ? AND version = ?`, in.PolicyArn, versionNumber(in.VersionId)).
		Scan(&doc, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noSuchVersion(in.PolicyArn, in.VersionId)
	}
	if err != nil {
		return nil, err
	}
	isDefault := in.VersionId == p.policy.DefaultVersionId
	at := time.Unix(created, 0).UTC()
	return &gen.GetPolicyVersionResponse{PolicyVersion: &gen.PolicyVersion{
		VersionId: in.VersionId, IsDefaultVersion: &isDefault, CreateDate: &at, Document: encodeDocument(doc),
	}}, nil
}

// CreatePolicyVersion adds a version to a policy, which becomes its default if asked. A
// policy keeps up to five versions, and version numbers are never reused.
func (s *Service) CreatePolicyVersion(ctx context.Context, in *gen.CreatePolicyVersionRequest) (*gen.CreatePolicyVersionResponse, error) {
	if err := parsePolicy(in.PolicyDocument, policy.Identity, policy.MaxManaged); err != nil {
		return nil, err
	}
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	isDefault := in.SetAsDefault != nil && *in.SetAsDefault
	now := s.now()
	var id string
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var count, last int
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM policy_versions WHERE arn = ?1), (SELECT last_version FROM policies WHERE arn = ?1)`,
			in.PolicyArn).Scan(&count, &last); err != nil {
			return err
		}
		if count >= maxPolicyVersions {
			return gen.NewLimitExceededExceptionError("A managed policy can have up to 5 versions. Before you create a new version, you must delete an existing version.")
		}
		id = versionID(last + 1)
		if _, err := tx.ExecContext(ctx, `INSERT INTO policy_versions (arn, version, document, created) VALUES (?, ?, ?, ?)`,
			in.PolicyArn, last+1, in.PolicyDocument, now.Unix()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE policies SET last_version = ? WHERE arn = ?`, last+1, in.PolicyArn); err != nil {
			return err
		}
		if !isDefault {
			return nil
		}
		return s.makeDefault(ctx, tx, p.policy, id, in.PolicyDocument)
	})
	if err != nil {
		return nil, err
	}
	return &gen.CreatePolicyVersionResponse{PolicyVersion: &gen.PolicyVersion{VersionId: id, IsDefaultVersion: &isDefault, CreateDate: now}}, nil
}

// makeDefault makes a version the one the policy applies.
func (s *Service) makeDefault(ctx context.Context, tx *sql.Tx, p gen.Policy, id, document string) error {
	p.DefaultVersionId, p.UpdateDate = id, s.now()
	data, _ := json.Marshal(p) // A generated type always marshals.
	_, err := tx.ExecContext(ctx, `UPDATE policies SET data = ?, document = ? WHERE arn = ?`, string(data), document, p.Arn)
	return err
}

// SetDefaultPolicyVersion makes one of a policy's versions its default.
func (s *Service) SetDefaultPolicyVersion(ctx context.Context, in *gen.SetDefaultPolicyVersionRequest) (*gen.Unit, error) {
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var doc string
		err := tx.QueryRowContext(ctx, `SELECT document FROM policy_versions WHERE arn = ? AND version = ?`, in.PolicyArn, versionNumber(in.VersionId)).Scan(&doc)
		if errors.Is(err, sql.ErrNoRows) {
			return noSuchVersion(in.PolicyArn, in.VersionId)
		}
		if err != nil {
			return err
		}
		return s.makeDefault(ctx, tx, p.policy, in.VersionId, doc)
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DeletePolicyVersion deletes a version other than the default.
func (s *Service) DeletePolicyVersion(ctx context.Context, in *gen.DeletePolicyVersionRequest) (*gen.Unit, error) {
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	if in.VersionId == p.policy.DefaultVersionId {
		return nil, gen.NewDeleteConflictExceptionError("Cannot delete the default version of a policy.")
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM policy_versions WHERE arn = ? AND version = ?`, in.PolicyArn, versionNumber(in.VersionId))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return nil, noSuchVersion(in.PolicyArn, in.VersionId)
	}
	return &gen.Unit{}, nil
}

// ListPolicyVersions lists a policy's versions, newest first, without their documents.
func (s *Service) ListPolicyVersions(ctx context.Context, in *gen.ListPolicyVersionsRequest) (*gen.ListPolicyVersionsResponse, error) {
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(json_group_array(json_array(version, created)), '[]') FROM
		(SELECT version, created FROM policy_versions WHERE arn = ? ORDER BY version DESC)`, in.PolicyArn).Scan(&raw); err != nil {
		return nil, err
	}
	var rows [][2]int64
	_ = json.Unmarshal([]byte(raw), &rows) // Produced by SQLite from integers.
	versions := make([]gen.PolicyVersion, len(rows))
	for i, row := range rows {
		id, at := versionID(int(row[0])), time.Unix(row[1], 0).UTC()
		isDefault := id == p.policy.DefaultVersionId
		versions[i] = gen.PolicyVersion{VersionId: id, IsDefaultVersion: &isDefault, CreateDate: &at}
	}
	items, marker, truncated, err := page(versions, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListPolicyVersionsResponse{Versions: items, Marker: marker, IsTruncated: truncated}, nil
}

// ---- Entities for a policy

// policyEntity is a role or user that uses a policy, as the listing reads it.
type policyEntity struct {
	Kind string
	Data struct {
		RoleId, RoleName, UserId, UserName, GroupId, GroupName, Path string
	}
}

var (
	entityFilters = []string{"", "User", "Role", "Group", "LocalManagedPolicy", "AWSManagedPolicy"}
	usageFilters  = []string{"", "PermissionsPolicy", "PermissionsBoundary"}
)

// ListEntitiesForPolicy lists the groups, roles and users a policy is attached to or bounds,
// filtered by kind, path and use, a page at a time.
func (s *Service) ListEntitiesForPolicy(ctx context.Context, in *gen.ListEntitiesForPolicyRequest) (*gen.ListEntitiesForPolicyResponse, error) {
	if !slices.Contains(entityFilters, in.EntityFilter) || !slices.Contains(usageFilters, in.PolicyUsageFilter) {
		return nil, invalidInput("EntityFilter or PolicyUsageFilter isn't valid")
	}
	if err := s.attachable(ctx, in.PolicyArn); err != nil {
		return nil, err
	}
	// The entity filters keep one kind. The policy filters keep every entity when the policy
	// is of the kind named, and none when it isn't.
	managedByAWS := strings.HasPrefix(in.PolicyArn, awsManagedPrefix)
	kind := ""
	switch in.EntityFilter {
	case "User", "Role", "Group":
		kind = strings.ToLower(in.EntityFilter)
	case "LocalManagedPolicy":
		if managedByAWS {
			kind = "none"
		}
	case "AWSManagedPolicy":
		if !managedByAWS {
			kind = "none"
		}
	}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(json_group_array(json_object('Kind', kind, 'Data', json(data))), '[]') FROM (
		SELECT 'role' AS kind, data, name FROM roles e WHERE account = ?1 AND (?3 = '' OR ?3 = 'role') AND (
			(?4 IN ('', 'PermissionsPolicy') AND EXISTS (SELECT 1 FROM attachments a WHERE a.account = ?1 AND a.kind = 'role' AND a.principal = e.name AND a.policy_arn = ?2))
			OR (?4 IN ('', 'PermissionsBoundary') AND json_extract(data, '$.PermissionsBoundary.PermissionsBoundaryArn') = ?2))
		UNION ALL
		SELECT 'user' AS kind, data, name FROM users e WHERE account = ?1 AND (?3 = '' OR ?3 = 'user') AND (
			(?4 IN ('', 'PermissionsPolicy') AND EXISTS (SELECT 1 FROM attachments a WHERE a.account = ?1 AND a.kind = 'user' AND a.principal = e.name AND a.policy_arn = ?2))
			OR (?4 IN ('', 'PermissionsBoundary') AND json_extract(data, '$.PermissionsBoundary.PermissionsBoundaryArn') = ?2))
		UNION ALL
		SELECT 'group' AS kind, data, name FROM groups e WHERE account = ?1 AND (?3 = '' OR ?3 = 'group') AND ?4 IN ('', 'PermissionsPolicy')
			AND EXISTS (SELECT 1 FROM attachments a WHERE a.account = ?1 AND a.kind = 'group' AND a.principal = e.name AND a.policy_arn = ?2)
		ORDER BY kind, name)`, account(ctx), in.PolicyArn, kind, in.PolicyUsageFilter).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var entities []policyEntity
	_ = json.Unmarshal([]byte(raw), &entities) // Produced by SQLite from this service's records.
	entities = underPath(entities, in.PathPrefix, func(e policyEntity) string { return e.Data.Path })
	items, marker, truncated, err := page(entities, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	out := &gen.ListEntitiesForPolicyResponse{Marker: marker, IsTruncated: truncated}
	for _, e := range items {
		switch e.Kind {
		case kindRole:
			out.PolicyRoles = append(out.PolicyRoles, gen.PolicyRole{RoleId: e.Data.RoleId, RoleName: e.Data.RoleName})
		case kindGroup:
			out.PolicyGroups = append(out.PolicyGroups, gen.PolicyGroup{GroupId: e.Data.GroupId, GroupName: e.Data.GroupName})
		default:
			out.PolicyUsers = append(out.PolicyUsers, gen.PolicyUser{UserId: e.Data.UserId, UserName: e.Data.UserName})
		}
	}
	return out, nil
}
