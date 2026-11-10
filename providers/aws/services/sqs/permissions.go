package sqs

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/sqs/api"
)

const (
	maxTags        = 50
	maxTagKey      = 128
	maxTagValue    = 256
	policyVersion  = "2012-10-17"
	maxPermissions = 7 // The most actions AddPermission grants at once.
)

var (
	validLabel   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
	validAccount = regexp.MustCompile(`^[0-9]{12}$`)
	// grantable are the actions AddPermission can grant. Batch actions share their single forms.
	grantable = []string{"*", "SendMessage", "ReceiveMessage", "DeleteMessage", "ChangeMessageVisibility", "GetQueueAttributes", "GetQueueUrl",
		"ListDeadLetterSourceQueues", "PurgeQueue"}
)

// checkTags validates tags being set, which leave a queue with total tags.
func checkTags(tags map[string]string, total int) error {
	if total > maxTags {
		return awsjson.InvalidParameter("A queue can have up to 50 tags")
	}
	for k, v := range tags {
		if k == "" || utf8.RuneCountInString(k) > maxTagKey || utf8.RuneCountInString(v) > maxTagValue || strings.HasPrefix(strings.ToLower(k), "aws:") {
			return awsjson.InvalidParameter("Tag keys have 1 to 128 characters and can't start with aws:, and tag values up to 256")
		}
	}
	return nil
}

func tagsJSON(tags map[string]string) string {
	if tags == nil {
		tags = map[string]string{}
	}
	text, _ := json.Marshal(tags) // Only strings.
	return string(text)
}

// decodeTags reads a queue's tags, which tagsJSON wrote.
func decodeTags(text string) map[string]string {
	tags := map[string]string{}
	_ = json.Unmarshal([]byte(text), &tags)
	return tags
}

// updateTags changes a queue's tags in a transaction, so concurrent changes don't overwrite
// each other.
func (s *Service) updateTags(ctx context.Context, queueURL string, change func(map[string]string) error) error {
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		q, err := s.lookupIn(ctx, tx, queueURL)
		if err != nil {
			return err
		}
		tags := decodeTags(q.tags)
		if err := change(tags); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE queues SET tags = ? WHERE id = ?`, tagsJSON(tags), q.id)
		return err
	})
}

// TagQueue adds tags to a queue, replacing the values of keys it already has.
func (s *Service) TagQueue(ctx context.Context, in *gen.TagQueueRequest) (*gen.Unit, error) {
	err := s.updateTags(ctx, in.QueueUrl, func(tags map[string]string) error {
		maps.Copy(tags, in.Tags)
		return checkTags(in.Tags, len(tags))
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// UntagQueue removes tags from a queue. Keys it doesn't have are ignored.
func (s *Service) UntagQueue(ctx context.Context, in *gen.UntagQueueRequest) (*gen.Unit, error) {
	err := s.updateTags(ctx, in.QueueUrl, func(tags map[string]string) error {
		for _, k := range in.TagKeys {
			delete(tags, k)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// ListQueueTags returns a queue's tags.
func (s *Service) ListQueueTags(ctx context.Context, in *gen.ListQueueTagsRequest) (*gen.ListQueueTagsResult, error) {
	q, err := s.lookup(ctx, in.QueueUrl)
	if err != nil {
		return nil, err
	}
	return &gen.ListQueueTagsResult{Tags: decodeTags(q.tags)}, nil
}

// statements returns a policy's statements, which a policy may give as one object or a list.
func statements(doc map[string]any) []any {
	switch v := doc["Statement"].(type) {
	case []any:
		return v
	case map[string]any:
		return []any{v}
	}
	return nil
}

func hasSid(statement any, label string) bool {
	m, ok := statement.(map[string]any)
	return ok && m["Sid"] == label
}

// changePolicy rewrites a queue's access policy in a transaction.
func (s *Service) changePolicy(ctx context.Context, queueURL string, change func(q queue, doc map[string]any) error) error {
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		q, err := s.lookupIn(ctx, tx, queueURL)
		if err != nil {
			return err
		}
		doc := map[string]any{"Version": policyVersion, "Id": q.arn() + "/SQSDefaultPolicy"}
		if q.policy != "" {
			doc = map[string]any{}
			_ = json.Unmarshal([]byte(q.policy), &doc) // parseAttributes checked that it's an object.
		}
		if err := change(q, doc); err != nil {
			return err
		}
		policy := ""
		if len(statements(doc)) > 0 {
			out, _ := json.Marshal(doc) // Decoded from JSON, so it encodes.
			policy = string(out)
		}
		_, err = tx.ExecContext(ctx, `UPDATE queues SET policy = ?, modified = ? WHERE id = ?`, policy, s.clock.Now().Unix(), q.id)
		return err
	})
}

// AddPermission adds a statement to a queue's policy allowing accounts some actions. The
// statement's ID is the label, which must be new.
func (s *Service) AddPermission(ctx context.Context, in *gen.AddPermissionRequest) (*gen.Unit, error) {
	switch {
	case !validLabel.MatchString(in.Label):
		return nil, awsjson.InvalidParameter("Labels have up to 80 letters, numbers, hyphens and underscores")
	case len(in.AWSAccountIds) == 0 || slices.ContainsFunc(in.AWSAccountIds, func(id string) bool { return !validAccount.MatchString(id) }):
		return nil, awsjson.InvalidParameter("AWSAccountIds must list 12-digit account IDs")
	case len(in.Actions) == 0 || len(in.Actions) > maxPermissions || slices.ContainsFunc(in.Actions, func(a string) bool { return !slices.Contains(grantable, a) }):
		return nil, awsjson.InvalidParameter("Actions must list 1 to 7 of " + strings.Join(grantable, ", "))
	}
	err := s.changePolicy(ctx, in.QueueUrl, func(q queue, doc map[string]any) error {
		list := statements(doc)
		if slices.ContainsFunc(list, func(st any) bool { return hasSid(st, in.Label) }) {
			return awsjson.InvalidParameter("Value " + in.Label + " for parameter Label is invalid. Reason: Already exists.")
		}
		var principals, actions []any
		for _, id := range in.AWSAccountIds {
			principals = append(principals, "arn:aws:iam::"+id+":root")
		}
		for _, a := range in.Actions {
			actions = append(actions, "SQS:"+a)
		}
		doc["Statement"] = append(list, map[string]any{"Sid": in.Label, "Effect": "Allow", "Principal": map[string]any{"AWS": principals},
			"Action": actions, "Resource": q.arn()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}

// RemovePermission removes the statement with the label from a queue's policy. A policy
// left without statements is removed.
func (s *Service) RemovePermission(ctx context.Context, in *gen.RemovePermissionRequest) (*gen.Unit, error) {
	err := s.changePolicy(ctx, in.QueueUrl, func(_ queue, doc map[string]any) error {
		list := statements(doc)
		kept := slices.DeleteFunc(slices.Clone(list), func(st any) bool { return hasSid(st, in.Label) })
		if len(kept) == len(list) {
			return awsjson.InvalidParameter("Value " + in.Label + " for parameter Label is invalid. Reason: can't find label.")
		}
		doc["Statement"] = kept
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.Unit{}, nil
}
