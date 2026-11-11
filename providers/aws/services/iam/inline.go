package iam

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/iam/policy"
)

// Inline policies are embedded in one role, user or group. They're kept by the kind and
// name of what they belong to.

// exists checks that a role, user or group exists.
func (s *Service) exists(ctx context.Context, kind, name string) error {
	var err error
	switch kind {
	case kindRole:
		_, err = s.role(ctx, name)
	case kindGroup:
		_, err = s.group(ctx, name)
	default:
		_, err = s.user(ctx, name)
	}
	return err
}

func noSuchInline(kind, name string) error {
	return gen.NewNoSuchEntityExceptionError("The " + kind + " policy with name " + name + " cannot be found.")
}

// putInline creates or replaces an inline policy.
func (s *Service) putInline(ctx context.Context, kind, principal, name, document string) error {
	if err := checkName("policy", name, policyName); err != nil {
		return err
	}
	if err := parsePolicy(document, policy.Identity, policy.MaxInline); err != nil {
		return err
	}
	if err := s.exists(ctx, kind, principal); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO inline_policies (account, kind, principal, name, document) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET document = excluded.document`,
		account(ctx), kind, principal, name, document)
	return err
}

// getInline returns an inline policy's document.
func (s *Service) getInline(ctx context.Context, kind, principal, name string) (string, error) {
	if err := s.exists(ctx, kind, principal); err != nil {
		return "", err
	}
	var doc string
	err := s.db.QueryRowContext(ctx, `SELECT document FROM inline_policies WHERE account = ? AND kind = ? AND principal = ? AND name = ?`,
		account(ctx), kind, principal, name).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", noSuchInline(kind, name)
	}
	return encodeDocument(doc), err
}

// listInline lists the names of an entity's inline policies, a page at a time.
func (s *Service) listInline(ctx context.Context, kind, principal, marker string, maxItems *int32) ([]string, string, *bool, error) {
	if err := s.exists(ctx, kind, principal); err != nil {
		return nil, "", nil, err
	}
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(json_group_array(name), '[]') FROM (SELECT name FROM inline_policies WHERE account = ? AND kind = ? AND principal = ? ORDER BY name)`,
		account(ctx), kind, principal).Scan(&raw)
	if err != nil {
		return nil, "", nil, err
	}
	var names []string
	_ = json.Unmarshal([]byte(raw), &names) // Produced by SQLite from text values.
	return page(names, marker, maxItems)
}

// deleteInline deletes an inline policy.
func (s *Service) deleteInline(ctx context.Context, kind, principal, name string) error {
	if err := s.exists(ctx, kind, principal); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM inline_policies WHERE account = ? AND kind = ? AND principal = ? AND name = ?`,
		account(ctx), kind, principal, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return noSuchInline(kind, name)
	}
	return nil
}

// PutRolePolicy creates or replaces an inline policy on a role.
func (s *Service) PutRolePolicy(ctx context.Context, in *gen.PutRolePolicyRequest) (*gen.Unit, error) {
	if err := s.putInline(ctx, kindRole, in.RoleName, in.PolicyName, in.PolicyDocument); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// GetRolePolicy returns an inline policy on a role.
func (s *Service) GetRolePolicy(ctx context.Context, in *gen.GetRolePolicyRequest) (*gen.GetRolePolicyResponse, error) {
	doc, err := s.getInline(ctx, kindRole, in.RoleName, in.PolicyName)
	if err != nil {
		return nil, err
	}
	return &gen.GetRolePolicyResponse{RoleName: in.RoleName, PolicyName: in.PolicyName, PolicyDocument: doc}, nil
}

// ListRolePolicies lists the names of a role's inline policies.
func (s *Service) ListRolePolicies(ctx context.Context, in *gen.ListRolePoliciesRequest) (*gen.ListRolePoliciesResponse, error) {
	items, marker, truncated, err := s.listInline(ctx, kindRole, in.RoleName, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListRolePoliciesResponse{PolicyNames: items, Marker: marker, IsTruncated: truncated}, nil
}

// DeleteRolePolicy deletes an inline policy from a role.
func (s *Service) DeleteRolePolicy(ctx context.Context, in *gen.DeleteRolePolicyRequest) (*gen.Unit, error) {
	if err := s.deleteInline(ctx, kindRole, in.RoleName, in.PolicyName); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// PutUserPolicy creates or replaces an inline policy on a user.
func (s *Service) PutUserPolicy(ctx context.Context, in *gen.PutUserPolicyRequest) (*gen.Unit, error) {
	if err := s.putInline(ctx, kindUser, in.UserName, in.PolicyName, in.PolicyDocument); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// GetUserPolicy returns an inline policy on a user.
func (s *Service) GetUserPolicy(ctx context.Context, in *gen.GetUserPolicyRequest) (*gen.GetUserPolicyResponse, error) {
	doc, err := s.getInline(ctx, kindUser, in.UserName, in.PolicyName)
	if err != nil {
		return nil, err
	}
	return &gen.GetUserPolicyResponse{UserName: in.UserName, PolicyName: in.PolicyName, PolicyDocument: doc}, nil
}

// ListUserPolicies lists the names of a user's inline policies.
func (s *Service) ListUserPolicies(ctx context.Context, in *gen.ListUserPoliciesRequest) (*gen.ListUserPoliciesResponse, error) {
	items, marker, truncated, err := s.listInline(ctx, kindUser, in.UserName, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListUserPoliciesResponse{PolicyNames: items, Marker: marker, IsTruncated: truncated}, nil
}

// DeleteUserPolicy deletes an inline policy from a user.
func (s *Service) DeleteUserPolicy(ctx context.Context, in *gen.DeleteUserPolicyRequest) (*gen.Unit, error) {
	if err := s.deleteInline(ctx, kindUser, in.UserName, in.PolicyName); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}
