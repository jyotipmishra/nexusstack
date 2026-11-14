package iam

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

const (
	maxTagKey   = 128
	maxTagValue = 256
)

// ---- Updates

// UpdateRole changes a role's description and maximum session duration. A field left out
// keeps its value.
func (s *Service) UpdateRole(ctx context.Context, in *gen.UpdateRoleRequest) (*gen.UpdateRoleResponse, error) {
	if len(in.Description) > maxDescription {
		return nil, invalidInput("Description must be at most 1000 characters")
	}
	if d := in.MaxSessionDuration; d != nil && (*d < minSession || *d > maxSession) {
		return nil, invalidInput("MaxSessionDuration must be between 3600 and 43200")
	}
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	if in.Description != "" {
		r.Description = in.Description
	}
	if in.MaxSessionDuration != nil {
		r.MaxSessionDuration = in.MaxSessionDuration
	}
	if err := s.saveRole(ctx, r); err != nil {
		return nil, err
	}
	return &gen.UpdateRoleResponse{}, nil
}

// UpdateRoleDescription replaces a role's description and returns the role.
func (s *Service) UpdateRoleDescription(ctx context.Context, in *gen.UpdateRoleDescriptionRequest) (*gen.UpdateRoleDescriptionResponse, error) {
	if len(in.Description) > maxDescription {
		return nil, invalidInput("Description must be at most 1000 characters")
	}
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	r.Description = in.Description
	if err := s.saveRole(ctx, r); err != nil {
		return nil, err
	}
	return &gen.UpdateRoleDescriptionResponse{Role: presentRole(r)}, nil
}

func (s *Service) saveUser(ctx context.Context, tx *sql.Tx, oldName string, u gen.User) error {
	data, _ := json.Marshal(u) // A generated type always marshals.
	_, err := tx.ExecContext(ctx, `UPDATE users SET name = ?, data = ? WHERE account = ? AND name = ?`, u.UserName, string(data), account(ctx), oldName)
	return err
}

// UpdateUser renames a user or moves it to a new path. Its policies and access keys follow
// it to the new name.
func (s *Service) UpdateUser(ctx context.Context, in *gen.UpdateUserRequest) (*gen.Unit, error) {
	if in.NewUserName != "" {
		if err := checkName("user", in.NewUserName, entityName); err != nil {
			return nil, err
		}
	}
	if in.NewPath != "" && !validPath.MatchString(in.NewPath) {
		return nil, invalidInput("Path must begin and end with /, such as /division/")
	}
	u, err := s.user(ctx, in.UserName)
	if err != nil {
		return nil, err
	}
	if in.NewUserName != "" {
		u.UserName = in.NewUserName
	}
	if in.NewPath != "" {
		u.Path = in.NewPath
	}
	acct := account(ctx)
	u.Arn = "arn:aws:iam::" + acct + ":user" + u.Path + u.UserName
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := s.saveUser(ctx, tx, in.UserName, u); err != nil {
			return err
		}
		for _, q := range []string{
			`UPDATE attachments SET principal = ? WHERE account = ? AND kind = 'user' AND principal = ?`,
			`UPDATE inline_policies SET principal = ? WHERE account = ? AND kind = 'user' AND principal = ?`,
			`UPDATE access_keys SET user_name = ?1, data = json_set(data, '$.UserName', ?1) WHERE account = ?2 AND user_name = ?3`,
			`UPDATE group_members SET user_name = ? WHERE account = ? AND user_name = ?`,
			`UPDATE login_profiles SET user_name = ? WHERE account = ? AND user_name = ?`,
			`UPDATE password_history SET user_name = ? WHERE account = ? AND user_name = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, u.UserName, acct, in.UserName); err != nil {
				return err
			}
		}
		return nil
	})
	if isUniqueViolation(err) {
		return nil, gen.NewEntityAlreadyExistsExceptionError("User with name " + in.NewUserName + " already exists.")
	}
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ---- Tags

// checkTags validates tags being added, as IAM does: keys of 1 to 128 characters that don't
// start with aws:, and values of up to 256.
func checkTags(tags []gen.Tag) error {
	for _, t := range tags {
		if t.Key == "" || utf8.RuneCountInString(t.Key) > maxTagKey || utf8.RuneCountInString(t.Value) > maxTagValue || strings.HasPrefix(strings.ToLower(t.Key), "aws:") {
			return invalidInput("Tag keys must have 1 to 128 characters and not start with aws:, and values at most 256")
		}
	}
	return nil
}

// mergeTags adds tags, replacing the values of keys already there.
func mergeTags(existing, added []gen.Tag) ([]gen.Tag, error) {
	if err := checkTags(added); err != nil {
		return nil, err
	}
	out := existing
	for _, t := range added {
		replaced := false
		for i := range out {
			if out[i].Key == t.Key {
				out[i].Value, replaced = t.Value, true
			}
		}
		if !replaced {
			out = append(out, t)
		}
	}
	if len(out) > maxTags {
		return nil, gen.NewLimitExceededExceptionError("The number of tags has reached the maximum limit of 50.")
	}
	return out, nil
}

// removeTags drops the tags with the keys given. Keys that aren't there are ignored.
func removeTags(existing []gen.Tag, keys []string) []gen.Tag {
	var out []gen.Tag
	for _, t := range existing {
		if !slices.Contains(keys, t.Key) {
			out = append(out, t)
		}
	}
	return out
}

// TagRole adds tags to a role.
func (s *Service) TagRole(ctx context.Context, in *gen.TagRoleRequest) (*gen.Unit, error) {
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	if r.Tags, err = mergeTags(r.Tags, in.Tags); err != nil {
		return nil, err
	}
	if err := s.saveRole(ctx, r); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// UntagRole removes tags from a role.
func (s *Service) UntagRole(ctx context.Context, in *gen.UntagRoleRequest) (*gen.Unit, error) {
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	r.Tags = removeTags(r.Tags, in.TagKeys)
	if err := s.saveRole(ctx, r); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListRoleTags lists a role's tags, a page at a time.
func (s *Service) ListRoleTags(ctx context.Context, in *gen.ListRoleTagsRequest) (*gen.ListRoleTagsResponse, error) {
	r, err := s.role(ctx, in.RoleName)
	if err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(r.Tags, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListRoleTagsResponse{Tags: items, Marker: marker, IsTruncated: truncated}, nil
}

func (s *Service) updateUser(ctx context.Context, u gen.User) error {
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error { return s.saveUser(ctx, tx, u.UserName, u) })
}

// TagUser adds tags to a user.
func (s *Service) TagUser(ctx context.Context, in *gen.TagUserRequest) (*gen.Unit, error) {
	u, err := s.user(ctx, in.UserName)
	if err != nil {
		return nil, err
	}
	if u.Tags, err = mergeTags(u.Tags, in.Tags); err != nil {
		return nil, err
	}
	if err := s.updateUser(ctx, u); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// UntagUser removes tags from a user.
func (s *Service) UntagUser(ctx context.Context, in *gen.UntagUserRequest) (*gen.Unit, error) {
	u, err := s.user(ctx, in.UserName)
	if err != nil {
		return nil, err
	}
	u.Tags = removeTags(u.Tags, in.TagKeys)
	if err := s.updateUser(ctx, u); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListUserTags lists a user's tags, a page at a time.
func (s *Service) ListUserTags(ctx context.Context, in *gen.ListUserTagsRequest) (*gen.ListUserTagsResponse, error) {
	u, err := s.user(ctx, in.UserName)
	if err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(u.Tags, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListUserTagsResponse{Tags: items, Marker: marker, IsTruncated: truncated}, nil
}

func (s *Service) savePolicy(ctx context.Context, p gen.Policy) error {
	data, _ := json.Marshal(p) // A generated type always marshals.
	_, err := s.db.ExecContext(ctx, `UPDATE policies SET data = ? WHERE arn = ? AND account = ?`, string(data), p.Arn, account(ctx))
	return err
}

// TagPolicy adds tags to a customer managed policy.
func (s *Service) TagPolicy(ctx context.Context, in *gen.TagPolicyRequest) (*gen.Unit, error) {
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	if p.policy.Tags, err = mergeTags(p.policy.Tags, in.Tags); err != nil {
		return nil, err
	}
	if err := s.savePolicy(ctx, p.policy); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// UntagPolicy removes tags from a customer managed policy.
func (s *Service) UntagPolicy(ctx context.Context, in *gen.UntagPolicyRequest) (*gen.Unit, error) {
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	p.policy.Tags = removeTags(p.policy.Tags, in.TagKeys)
	if err := s.savePolicy(ctx, p.policy); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListPolicyTags lists a customer managed policy's tags, a page at a time.
func (s *Service) ListPolicyTags(ctx context.Context, in *gen.ListPolicyTagsRequest) (*gen.ListPolicyTagsResponse, error) {
	p, err := s.policyByARN(ctx, in.PolicyArn)
	if err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(p.policy.Tags, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListPolicyTagsResponse{Tags: items, Marker: marker, IsTruncated: truncated}, nil
}

// ---- Access keys

// accessKey finds one of the account's keys, and checks it belongs to the user named, if any.
func (s *Service) accessKey(ctx context.Context, id, userName string) (gen.AccessKeyMetadata, error) {
	var key gen.AccessKeyMetadata
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM access_keys WHERE access_key = ? AND account = ? AND (? = '' OR user_name = ?)`,
		id, account(ctx), userName, userName).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return key, gen.NewNoSuchEntityExceptionError("The Access Key with id " + id + " cannot be found.")
	}
	_ = json.Unmarshal([]byte(raw), &key) // Written by this service from the same type.
	return key, err
}

// UpdateAccessKey makes a key active or inactive.
func (s *Service) UpdateAccessKey(ctx context.Context, in *gen.UpdateAccessKeyRequest) (*gen.Unit, error) {
	if in.Status != "Active" && in.Status != "Inactive" {
		return nil, invalidInput("Status must be Active or Inactive")
	}
	if in.UserName != "" {
		if _, err := s.user(ctx, in.UserName); err != nil {
			return nil, err
		}
	}
	key, err := s.accessKey(ctx, in.AccessKeyId, in.UserName)
	if err != nil {
		return nil, err
	}
	key.Status = in.Status
	data, _ := json.Marshal(key) // A generated type always marshals.
	if _, err := s.db.ExecContext(ctx, `UPDATE access_keys SET data = ? WHERE access_key = ?`, string(data), in.AccessKeyId); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// GetAccessKeyLastUsed reports when a key was last used. NexusStack doesn't record that yet,
// so it answers as AWS does for a key that's never been used.
func (s *Service) GetAccessKeyLastUsed(ctx context.Context, in *gen.GetAccessKeyLastUsedRequest) (*gen.GetAccessKeyLastUsedResponse, error) {
	key, err := s.accessKey(ctx, in.AccessKeyId, "")
	if err != nil {
		return nil, err
	}
	return &gen.GetAccessKeyLastUsedResponse{UserName: key.UserName, AccessKeyLastUsed: &gen.AccessKeyLastUsed{Region: "N/A", ServiceName: "N/A"}}, nil
}
