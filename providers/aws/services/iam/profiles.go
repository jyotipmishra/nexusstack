package iam

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

// ---- Instance profiles

// rolesPerProfile is how many roles an instance profile can hold, as on AWS.
const rolesPerProfile = 1

// profile reads an instance profile with the roles it holds.
func (s *Service) profile(ctx context.Context, name string) (gen.InstanceProfile, error) {
	var p gen.InstanceProfile
	found, err := s.getJSON(ctx, &p, `SELECT data FROM instance_profiles WHERE account = ? AND name = ?`, account(ctx), name)
	if err == nil && !found {
		return p, noSuch("instance profile", name)
	}
	if err != nil {
		return p, err
	}
	p.Roles, err = s.profileRoles(ctx, p.InstanceProfileName)
	return p, err
}

// profileRoles returns the roles in an instance profile, as IAM presents them.
func (s *Service) profileRoles(ctx context.Context, profile string) ([]gen.Role, error) {
	roles, err := listJSON[gen.Role](ctx, s.db, `SELECT r.data AS data FROM roles r JOIN profile_roles p ON p.account = r.account AND p.role = r.name
		WHERE p.account = ? AND p.profile = ? ORDER BY r.name`, account(ctx), profile)
	for i := range roles {
		roles[i] = *presentRole(roles[i])
	}
	return roles, err
}

// withRoles fills in each profile's roles.
func (s *Service) withRoles(ctx context.Context, profiles []gen.InstanceProfile) ([]gen.InstanceProfile, error) {
	for i := range profiles {
		roles, err := s.profileRoles(ctx, profiles[i].InstanceProfileName)
		if err != nil {
			return nil, err
		}
		profiles[i].Roles = roles
	}
	return profiles, nil
}

func (s *Service) saveProfile(ctx context.Context, p gen.InstanceProfile) error {
	p.Roles = nil              // Kept apart, in profile_roles.
	data, _ := json.Marshal(p) // A generated type always marshals.
	_, err := s.db.ExecContext(ctx, `UPDATE instance_profiles SET data = ? WHERE account = ? AND name = ?`, string(data), account(ctx), p.InstanceProfileName)
	return err
}

// CreateInstanceProfile creates an empty instance profile.
func (s *Service) CreateInstanceProfile(ctx context.Context, in *gen.CreateInstanceProfileRequest) (*gen.CreateInstanceProfileResponse, error) {
	if err := checkName("instance profile", in.InstanceProfileName, policyName); err != nil {
		return nil, err
	}
	path, err := checkCommon(in.Path, "", in.Tags)
	if err != nil {
		return nil, err
	}
	acct := account(ctx)
	p := gen.InstanceProfile{InstanceProfileName: in.InstanceProfileName, InstanceProfileId: newID(profilePrefix), Path: path,
		Arn: "arn:aws:iam::" + acct + ":instance-profile" + path + in.InstanceProfileName, CreateDate: s.now(), Tags: in.Tags}
	data, _ := json.Marshal(p) // A generated type always marshals.
	_, err = s.db.ExecContext(ctx, `INSERT INTO instance_profiles (account, name, data) VALUES (?, ?, ?)`, acct, in.InstanceProfileName, string(data))
	if isUniqueViolation(err) {
		return nil, gen.NewEntityAlreadyExistsExceptionError("Instance Profile " + in.InstanceProfileName + " already exists.")
	}
	if err != nil {
		return nil, err
	}
	p.Roles = []gen.Role{}
	return &gen.CreateInstanceProfileResponse{InstanceProfile: &p}, nil
}

// GetInstanceProfile returns an instance profile with its role.
func (s *Service) GetInstanceProfile(ctx context.Context, in *gen.GetInstanceProfileRequest) (*gen.GetInstanceProfileResponse, error) {
	p, err := s.profile(ctx, in.InstanceProfileName)
	if err != nil {
		return nil, err
	}
	return &gen.GetInstanceProfileResponse{InstanceProfile: &p}, nil
}

// ListInstanceProfiles lists instance profiles in name order, optionally under a path.
func (s *Service) ListInstanceProfiles(ctx context.Context, in *gen.ListInstanceProfilesRequest) (*gen.ListInstanceProfilesResponse, error) {
	profiles, err := listJSON[gen.InstanceProfile](ctx, s.db, `SELECT data FROM instance_profiles WHERE account = ? ORDER BY name`, account(ctx))
	if err != nil {
		return nil, err
	}
	profiles = underPath(profiles, in.PathPrefix, func(p gen.InstanceProfile) string { return p.Path })
	items, marker, truncated, err := page(profiles, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	if items, err = s.withRoles(ctx, items); err != nil {
		return nil, err
	}
	return &gen.ListInstanceProfilesResponse{InstanceProfiles: items, Marker: marker, IsTruncated: truncated}, nil
}

// ListInstanceProfilesForRole lists the instance profiles a role is in.
func (s *Service) ListInstanceProfilesForRole(ctx context.Context, in *gen.ListInstanceProfilesForRoleRequest) (*gen.ListInstanceProfilesForRoleResponse, error) {
	if _, err := s.role(ctx, in.RoleName); err != nil {
		return nil, err
	}
	profiles, err := listJSON[gen.InstanceProfile](ctx, s.db, `SELECT i.data AS data FROM instance_profiles i JOIN profile_roles p ON p.account = i.account AND p.profile = i.name
		WHERE p.account = ? AND p.role = ? ORDER BY i.name`, account(ctx), in.RoleName)
	if err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(profiles, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	if items, err = s.withRoles(ctx, items); err != nil {
		return nil, err
	}
	return &gen.ListInstanceProfilesForRoleResponse{InstanceProfiles: items, Marker: marker, IsTruncated: truncated}, nil
}

// DeleteInstanceProfile deletes an instance profile with no role in it.
func (s *Service) DeleteInstanceProfile(ctx context.Context, in *gen.DeleteInstanceProfileRequest) (*gen.Unit, error) {
	p, err := s.profile(ctx, in.InstanceProfileName)
	if err != nil {
		return nil, err
	}
	if len(p.Roles) > 0 {
		return nil, gen.NewDeleteConflictExceptionError("Cannot delete entity, must remove roles from instance profile first.")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM instance_profiles WHERE account = ? AND name = ?`, account(ctx), in.InstanceProfileName); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// AddRoleToInstanceProfile puts a role in an instance profile, which holds one at most.
func (s *Service) AddRoleToInstanceProfile(ctx context.Context, in *gen.AddRoleToInstanceProfileRequest) (*gen.Unit, error) {
	if _, err := s.role(ctx, in.RoleName); err != nil {
		return nil, err
	}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var exists bool
		var roles int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM instance_profiles WHERE account = ?1 AND name = ?2),
			(SELECT COUNT(*) FROM profile_roles WHERE account = ?1 AND profile = ?2)`, account(ctx), in.InstanceProfileName).Scan(&exists, &roles); err != nil {
			return err
		}
		switch {
		case !exists:
			return noSuch("instance profile", in.InstanceProfileName)
		case roles >= rolesPerProfile:
			return gen.NewLimitExceededExceptionError("Cannot exceed quota for InstanceSessionsPerInstanceProfile: 1")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO profile_roles (account, profile, role) VALUES (?, ?, ?)`, account(ctx), in.InstanceProfileName, in.RoleName)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// RemoveRoleFromInstanceProfile takes a role out of an instance profile.
func (s *Service) RemoveRoleFromInstanceProfile(ctx context.Context, in *gen.RemoveRoleFromInstanceProfileRequest) (*gen.Unit, error) {
	if _, err := s.profile(ctx, in.InstanceProfileName); err != nil {
		return nil, err
	}
	if _, err := s.role(ctx, in.RoleName); err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM profile_roles WHERE account = ? AND profile = ? AND role = ?`, account(ctx), in.InstanceProfileName, in.RoleName)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return nil, gen.NewNoSuchEntityExceptionError("The role with name " + in.RoleName + " isn't in instance profile " + in.InstanceProfileName + ".")
	}
	return &gen.Unit{}, nil
}

// TagInstanceProfile adds tags to an instance profile.
func (s *Service) TagInstanceProfile(ctx context.Context, in *gen.TagInstanceProfileRequest) (*gen.Unit, error) {
	p, err := s.profile(ctx, in.InstanceProfileName)
	if err != nil {
		return nil, err
	}
	if p.Tags, err = mergeTags(p.Tags, in.Tags); err != nil {
		return nil, err
	}
	if err := s.saveProfile(ctx, p); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// UntagInstanceProfile removes tags from an instance profile.
func (s *Service) UntagInstanceProfile(ctx context.Context, in *gen.UntagInstanceProfileRequest) (*gen.Unit, error) {
	p, err := s.profile(ctx, in.InstanceProfileName)
	if err != nil {
		return nil, err
	}
	p.Tags = removeTags(p.Tags, in.TagKeys)
	if err := s.saveProfile(ctx, p); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListInstanceProfileTags lists an instance profile's tags, a page at a time.
func (s *Service) ListInstanceProfileTags(ctx context.Context, in *gen.ListInstanceProfileTagsRequest) (*gen.ListInstanceProfileTagsResponse, error) {
	p, err := s.profile(ctx, in.InstanceProfileName)
	if err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(p.Tags, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListInstanceProfileTagsResponse{Tags: items, Marker: marker, IsTruncated: truncated}, nil
}

// ---- Service-linked roles

const serviceRolePath = "/aws-service-role/"

// serviceRoleNames are the names AWS gives the service-linked roles of common services.
// Others are named after the service, which may differ from AWS's name for them.
var serviceRoleNames = map[string]string{
	"autoscaling":          "AutoScaling",
	"ecs":                  "ECS",
	"elasticbeanstalk":     "ElasticBeanstalk",
	"elasticloadbalancing": "ElasticLoadBalancing",
	"rds":                  "RDS",
	"spot":                 "EC2Spot",
	"lambda":               "Lambda",
	"dynamodb":             "DynamoDBReplication",
	"es":                   "AmazonElasticsearchService",
	"opensearchservice":    "AmazonOpenSearchService",
	"eks":                  "AmazonEKS",
	"organizations":        "Organizations",
	"sso":                  "SSO",
	"config":               "Config",
	"cloudtrail":           "CloudTrail",
}

// isCode reports whether err is the AWS error with the code given.
func isCode(err error, code string) bool {
	var e *awserr.Error
	return errors.As(err, &e) && e.Code() == code
}

func isServiceLinked(r gen.Role) bool { return strings.HasPrefix(r.Path, serviceRolePath) }

// serviceRoleName is the name of a service's service-linked role.
func serviceRoleName(service string) string {
	label, _, _ := strings.Cut(service, ".")
	if name, ok := serviceRoleNames[label]; ok {
		return "AWSServiceRoleFor" + name
	}
	var b strings.Builder
	for _, word := range strings.FieldsFunc(label, func(r rune) bool { return r == '-' }) {
		b.WriteString(strings.ToUpper(word[:1]) + word[1:])
	}
	return "AWSServiceRoleFor" + b.String()
}

// CreateServiceLinkedRole creates the role a service uses on the account's behalf, which only
// that service can assume.
func (s *Service) CreateServiceLinkedRole(ctx context.Context, in *gen.CreateServiceLinkedRoleRequest) (*gen.CreateServiceLinkedRoleResponse, error) {
	label, ok := strings.CutSuffix(in.AWSServiceName, ".amazonaws.com")
	if !ok || label == "" || strings.ContainsAny(label, "/ ") {
		return nil, invalidInput("AWSServiceName must be a service principal, such as elasticbeanstalk.amazonaws.com")
	}
	name := serviceRoleName(in.AWSServiceName)
	if in.CustomSuffix != "" {
		name += "_" + in.CustomSuffix
	}
	trust, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{ // Only strings.
		"Effect": "Allow", "Principal": map[string]any{"Service": []string{in.AWSServiceName}}, "Action": "sts:AssumeRole"}}})
	out, err := s.CreateRole(ctx, &gen.CreateRoleRequest{RoleName: name, Path: serviceRolePath + in.AWSServiceName + "/", Description: in.Description,
		AssumeRolePolicyDocument: string(trust)})
	if isCode(err, "EntityAlreadyExists") {
		return nil, invalidInput("Service role name " + name + " has been taken in this account, please try a different suffix.")
	}
	if err != nil {
		return nil, err
	}
	return &gen.CreateServiceLinkedRoleResponse{Role: out.Role}, nil
}

// DeleteServiceLinkedRole deletes a service-linked role and what's attached to it. AWS does
// this in the background; here it's done at once, and the task reports success.
func (s *Service) DeleteServiceLinkedRole(ctx context.Context, in *gen.DeleteServiceLinkedRoleRequest) (*gen.DeleteServiceLinkedRoleResponse, error) {
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	if !isServiceLinked(r) {
		return nil, invalidInput("Role " + r.RoleName + " isn't a service-linked role.")
	}
	acct := account(ctx)
	task := "task" + r.Path + r.RoleName + "/" + rand.Text()
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM attachments WHERE account = ? AND kind = 'role' AND principal = ?`,
			`DELETE FROM inline_policies WHERE account = ? AND kind = 'role' AND principal = ?`,
			`DELETE FROM profile_roles WHERE account = ? AND role = ?`,
			`DELETE FROM roles WHERE account = ? AND name = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, acct, r.RoleName); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO deletion_tasks (id, account, status) VALUES (?, ?, 'SUCCEEDED')`, task, acct)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.DeleteServiceLinkedRoleResponse{DeletionTaskId: task}, nil
}

// GetServiceLinkedRoleDeletionStatus reports how a deletion went.
func (s *Service) GetServiceLinkedRoleDeletionStatus(ctx context.Context, in *gen.GetServiceLinkedRoleDeletionStatusRequest) (*gen.GetServiceLinkedRoleDeletionStatusResponse, error) {
	var status string
	err := s.db.QueryRowContext(ctx, `SELECT status FROM deletion_tasks WHERE id = ? AND account = ?`, in.DeletionTaskId, account(ctx)).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, gen.NewNoSuchEntityExceptionError("Deletion task " + in.DeletionTaskId + " cannot be found.")
	}
	if err != nil {
		return nil, err
	}
	return &gen.GetServiceLinkedRoleDeletionStatusResponse{Status: status}, nil
}
