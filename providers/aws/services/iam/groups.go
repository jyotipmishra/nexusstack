package iam

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/iam/api"
)

// maxGroupsPerUser is how many groups a user can belong to, as on AWS.
const maxGroupsPerUser = 10

func (s *Service) group(ctx context.Context, name string) (gen.Group, error) {
	var g gen.Group
	found, err := s.getJSON(ctx, &g, `SELECT data FROM groups WHERE account = ? AND name = ?`, account(ctx), name)
	if err == nil && !found {
		err = noSuch("group", name)
	}
	return g, err
}

// CreateGroup creates a group.
func (s *Service) CreateGroup(ctx context.Context, in *gen.CreateGroupRequest) (*gen.CreateGroupResponse, error) {
	if err := checkName("group", in.GroupName, policyName); err != nil {
		return nil, err
	}
	path, err := checkCommon(in.Path, "", nil)
	if err != nil {
		return nil, err
	}
	acct := account(ctx)
	g := gen.Group{GroupName: in.GroupName, GroupId: newID(groupPrefix), Path: path, Arn: "arn:aws:iam::" + acct + ":group" + path + in.GroupName, CreateDate: s.now()}
	data, _ := json.Marshal(g) // A generated type always marshals.
	_, err = s.db.ExecContext(ctx, `INSERT INTO groups (account, name, data) VALUES (?, ?, ?)`, acct, in.GroupName, string(data))
	if isUniqueViolation(err) {
		return nil, gen.NewEntityAlreadyExistsExceptionError("Group with name " + in.GroupName + " already exists.")
	}
	if err != nil {
		return nil, err
	}
	return &gen.CreateGroupResponse{Group: &g}, nil
}

// GetGroup returns a group and its members, a page of members at a time.
func (s *Service) GetGroup(ctx context.Context, in *gen.GetGroupRequest) (*gen.GetGroupResponse, error) {
	g, err := s.group(ctx, in.GroupName)
	if err != nil {
		return nil, err
	}
	users, err := listJSON[gen.User](ctx, s.db, `SELECT u.data AS data FROM users u JOIN group_members m ON m.account = u.account AND m.user_name = u.name
		WHERE m.account = ? AND m.group_name = ? ORDER BY u.name`, account(ctx), in.GroupName)
	if err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(users, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.GetGroupResponse{Group: &g, Users: items, Marker: marker, IsTruncated: truncated}, nil
}

// ListGroups lists groups in name order, optionally under a path.
func (s *Service) ListGroups(ctx context.Context, in *gen.ListGroupsRequest) (*gen.ListGroupsResponse, error) {
	groups, err := listJSON[gen.Group](ctx, s.db, `SELECT data FROM groups WHERE account = ? ORDER BY name`, account(ctx))
	if err != nil {
		return nil, err
	}
	groups = underPath(groups, in.PathPrefix, func(g gen.Group) string { return g.Path })
	items, marker, truncated, err := page(groups, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListGroupsResponse{Groups: items, Marker: marker, IsTruncated: truncated}, nil
}

// UpdateGroup renames a group or moves it to a new path. Its members and policies follow it.
func (s *Service) UpdateGroup(ctx context.Context, in *gen.UpdateGroupRequest) (*gen.Unit, error) {
	if in.NewGroupName != "" {
		if err := checkName("group", in.NewGroupName, policyName); err != nil {
			return nil, err
		}
	}
	if in.NewPath != "" && !validPath.MatchString(in.NewPath) {
		return nil, invalidInput("Path must begin and end with /, such as /division/")
	}
	g, err := s.group(ctx, in.GroupName)
	if err != nil {
		return nil, err
	}
	if in.NewGroupName != "" {
		g.GroupName = in.NewGroupName
	}
	if in.NewPath != "" {
		g.Path = in.NewPath
	}
	acct := account(ctx)
	g.Arn = "arn:aws:iam::" + acct + ":group" + g.Path + g.GroupName
	data, _ := json.Marshal(g) // A generated type always marshals.
	err = store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE groups SET name = ?, data = ? WHERE account = ? AND name = ?`, g.GroupName, string(data), acct, in.GroupName); err != nil {
			return err
		}
		for _, q := range []string{
			`UPDATE attachments SET principal = ? WHERE account = ? AND kind = 'group' AND principal = ?`,
			`UPDATE inline_policies SET principal = ? WHERE account = ? AND kind = 'group' AND principal = ?`,
			`UPDATE group_members SET group_name = ? WHERE account = ? AND group_name = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, g.GroupName, acct, in.GroupName); err != nil {
				return err
			}
		}
		return nil
	})
	if isUniqueViolation(err) {
		return nil, gen.NewEntityAlreadyExistsExceptionError("Group with name " + in.NewGroupName + " already exists.")
	}
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DeleteGroup deletes a group with no members or policies.
func (s *Service) DeleteGroup(ctx context.Context, in *gen.DeleteGroupRequest) (*gen.Unit, error) {
	if _, err := s.group(ctx, in.GroupName); err != nil {
		return nil, err
	}
	if err := s.deleteEntity(ctx, kindGroup, "groups", in.GroupName); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// membership checks that a group and a user both exist.
func (s *Service) membership(ctx context.Context, group, user string) error {
	if _, err := s.group(ctx, group); err != nil {
		return err
	}
	_, err := s.user(ctx, user)
	return err
}

// AddUserToGroup adds a user to a group. Adding a member again changes nothing. A user can
// belong to 10 groups.
func (s *Service) AddUserToGroup(ctx context.Context, in *gen.AddUserToGroupRequest) (*gen.Unit, error) {
	if err := s.membership(ctx, in.GroupName, in.UserName); err != nil {
		return nil, err
	}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		var groups int
		var member bool
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(group_name = ?), 0) > 0 FROM group_members WHERE account = ? AND user_name = ?`,
			in.GroupName, account(ctx), in.UserName).Scan(&groups, &member); err != nil {
			return err
		}
		if groups >= maxGroupsPerUser && !member {
			return gen.NewLimitExceededExceptionError("Cannot exceed quota for GroupsPerUser: 10")
		}
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO group_members (account, group_name, user_name) VALUES (?, ?, ?)`, account(ctx), in.GroupName, in.UserName)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// RemoveUserFromGroup removes a user from a group.
func (s *Service) RemoveUserFromGroup(ctx context.Context, in *gen.RemoveUserFromGroupRequest) (*gen.Unit, error) {
	if err := s.membership(ctx, in.GroupName, in.UserName); err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM group_members WHERE account = ? AND group_name = ? AND user_name = ?`, account(ctx), in.GroupName, in.UserName)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 { // SQLite always reports the count.
		return nil, gen.NewNoSuchEntityExceptionError("The user with name " + in.UserName + " isn't a member of group " + in.GroupName + ".")
	}
	return &gen.Unit{}, nil
}

// ListGroupsForUser lists the groups a user belongs to, in name order.
func (s *Service) ListGroupsForUser(ctx context.Context, in *gen.ListGroupsForUserRequest) (*gen.ListGroupsForUserResponse, error) {
	if _, err := s.user(ctx, in.UserName); err != nil {
		return nil, err
	}
	groups, err := listJSON[gen.Group](ctx, s.db, `SELECT g.data AS data FROM groups g JOIN group_members m ON m.account = g.account AND m.group_name = g.name
		WHERE m.account = ? AND m.user_name = ? ORDER BY g.name`, account(ctx), in.UserName)
	if err != nil {
		return nil, err
	}
	items, marker, truncated, err := page(groups, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListGroupsForUserResponse{Groups: items, Marker: marker, IsTruncated: truncated}, nil
}

// AttachGroupPolicy attaches a managed policy to a group.
func (s *Service) AttachGroupPolicy(ctx context.Context, in *gen.AttachGroupPolicyRequest) (*gen.Unit, error) {
	if _, err := s.group(ctx, in.GroupName); err != nil {
		return nil, err
	}
	if err := s.attach(ctx, kindGroup, in.GroupName, in.PolicyArn); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// DetachGroupPolicy detaches a managed policy from a group.
func (s *Service) DetachGroupPolicy(ctx context.Context, in *gen.DetachGroupPolicyRequest) (*gen.Unit, error) {
	if _, err := s.group(ctx, in.GroupName); err != nil {
		return nil, err
	}
	if err := s.detach(ctx, kindGroup, in.GroupName, in.PolicyArn); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListAttachedGroupPolicies lists the managed policies attached to a group.
func (s *Service) ListAttachedGroupPolicies(ctx context.Context, in *gen.ListAttachedGroupPoliciesRequest) (*gen.ListAttachedGroupPoliciesResponse, error) {
	if _, err := s.group(ctx, in.GroupName); err != nil {
		return nil, err
	}
	items, marker, truncated, err := s.attached(ctx, kindGroup, in.GroupName, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListAttachedGroupPoliciesResponse{AttachedPolicies: items, Marker: marker, IsTruncated: truncated}, nil
}

// PutGroupPolicy creates or replaces an inline policy on a group.
func (s *Service) PutGroupPolicy(ctx context.Context, in *gen.PutGroupPolicyRequest) (*gen.Unit, error) {
	if err := s.putInline(ctx, kindGroup, in.GroupName, in.PolicyName, in.PolicyDocument); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// GetGroupPolicy returns an inline policy on a group.
func (s *Service) GetGroupPolicy(ctx context.Context, in *gen.GetGroupPolicyRequest) (*gen.GetGroupPolicyResponse, error) {
	doc, err := s.getInline(ctx, kindGroup, in.GroupName, in.PolicyName)
	if err != nil {
		return nil, err
	}
	return &gen.GetGroupPolicyResponse{GroupName: in.GroupName, PolicyName: in.PolicyName, PolicyDocument: doc}, nil
}

// ListGroupPolicies lists the names of a group's inline policies.
func (s *Service) ListGroupPolicies(ctx context.Context, in *gen.ListGroupPoliciesRequest) (*gen.ListGroupPoliciesResponse, error) {
	items, marker, truncated, err := s.listInline(ctx, kindGroup, in.GroupName, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}
	return &gen.ListGroupPoliciesResponse{PolicyNames: items, Marker: marker, IsTruncated: truncated}, nil
}

// DeleteGroupPolicy deletes an inline policy from a group.
func (s *Service) DeleteGroupPolicy(ctx context.Context, in *gen.DeleteGroupPolicyRequest) (*gen.Unit, error) {
	if err := s.deleteInline(ctx, kindGroup, in.GroupName, in.PolicyName); err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}
