package dynamodb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/iam/policy"
)

// Resource policies, Contributor Insights settings and replica auto scaling are kept and
// reported, but have no effect locally: policies aren't evaluated yet, there are no metrics
// to analyze, and capacity isn't limited.

const (
	maxPolicyChars       = 20480
	insightsAccessed     = "ACCESSED_AND_THROTTLED_KEYS"
	insightsThrottled    = "THROTTLED_KEYS"
	maxInsightsSummaries = 100
)

// checkPolicy validates a resource-based policy document.
func checkPolicy(doc string) error {
	_, err := policy.Parse(doc, policy.ResourceBased, maxPolicyChars)
	var pe *policy.Error
	if errors.As(err, &pe) {
		return validation("Invalid policy document: %s", pe.Reason)
	}
	return nil
}

// storePolicy saves a table's policy with a new revision, returning the revision.
func (s *Service) storePolicy(ctx context.Context, x execer, t table, doc string) (string, error) {
	revision := ""
	if doc != "" {
		revision = strconv.FormatInt(s.clock.Now().UnixNano()/1000, 10)
	}
	_, err := x.ExecContext(ctx, `UPDATE tables SET policy = ?, policy_revision = ? WHERE id = ?`, doc, revision, t.rowID)
	return revision, err
}

func noPolicy(arn string) error {
	return gen.NewPolicyNotFoundExceptionError("Resource-based policy not found for the provided ResourceArn: " + arn)
}

// PutResourcePolicy attaches a resource-based policy to a table, replacing any it has.
func (s *Service) PutResourcePolicy(ctx context.Context, in *gen.PutResourcePolicyInput) (*gen.PutResourcePolicyOutput, error) {
	if err := checkPolicy(in.Policy); err != nil {
		return nil, err
	}
	var revision string
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := tableFromARN(ctx, tx, in.ResourceArn)
		if err != nil {
			return err
		}
		switch {
		case in.ExpectedRevisionId != "" && t.revision == "":
			return noPolicy(in.ResourceArn)
		case in.ExpectedRevisionId != "" && in.ExpectedRevisionId != t.revision:
			return gen.NewPolicyNotFoundExceptionError("Resource-based policy not found for the provided ResourceArn: Requested update for policy revision id " +
				in.ExpectedRevisionId + ", but the policy associated to target table " + t.name + " has revision id " + t.revision + ".")
		}
		revision, err = s.storePolicy(ctx, tx, t, in.Policy)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.PutResourcePolicyOutput{RevisionId: revision}, nil
}

// GetResourcePolicy returns a table's resource-based policy.
func (s *Service) GetResourcePolicy(ctx context.Context, in *gen.GetResourcePolicyInput) (*gen.GetResourcePolicyOutput, error) {
	t, err := tableFromARN(ctx, s.db, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	if t.policy == "" {
		return nil, noPolicy(in.ResourceArn)
	}
	return &gen.GetResourcePolicyOutput{Policy: t.policy, RevisionId: t.revision}, nil
}

// DeleteResourcePolicy removes a table's resource-based policy.
func (s *Service) DeleteResourcePolicy(ctx context.Context, in *gen.DeleteResourcePolicyInput) (*gen.DeleteResourcePolicyOutput, error) {
	var revision string
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := tableFromARN(ctx, tx, in.ResourceArn)
		if err != nil {
			return err
		}
		if t.policy == "" || in.ExpectedRevisionId != "" && in.ExpectedRevisionId != t.revision {
			return noPolicy(in.ResourceArn)
		}
		revision = t.revision
		_, err = s.storePolicy(ctx, tx, t, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.DeleteResourcePolicyOutput{RevisionId: revision}, nil
}

// insightsTarget checks that an index named for Contributor Insights exists.
func (t table) insightsTarget(indexName string) error {
	if _, ok := t.findIndex(indexName); indexName != "" && !ok {
		return gen.NewResourceNotFoundExceptionError("Requested resource not found: Index: " + indexName + " not found")
	}
	return nil
}

// UpdateContributorInsights turns Contributor Insights on or off for a table or one of its
// indexes. The setting is kept and reported; there are no metrics to analyze locally.
func (s *Service) UpdateContributorInsights(ctx context.Context, in *gen.UpdateContributorInsightsInput) (*gen.UpdateContributorInsightsOutput, error) {
	mode := in.ContributorInsightsMode
	switch {
	case in.ContributorInsightsAction != "ENABLE" && in.ContributorInsightsAction != "DISABLE":
		return nil, validation("1 validation error detected: Value '%s' at 'contributorInsightsAction' failed to satisfy constraint: Member must satisfy enum value set: [ENABLE, DISABLE]", in.ContributorInsightsAction)
	case mode == "":
		mode = insightsAccessed
	case mode != insightsAccessed && mode != insightsThrottled:
		return nil, validation("1 validation error detected: Value '%s' at 'contributorInsightsMode' failed to satisfy constraint: Member must satisfy enum value set: [ACCESSED_AND_THROTTLED_KEYS, THROTTLED_KEYS]", mode)
	}
	out := &gen.UpdateContributorInsightsOutput{TableName: in.TableName, IndexName: in.IndexName}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := lookup(ctx, tx, in.TableName)
		if err != nil {
			return err
		}
		if err := t.insightsTarget(in.IndexName); err != nil {
			return err
		}
		insights := maps.Clone(t.insights) // Stored settings always decode to a map.
		out.ContributorInsightsStatus = "DISABLED"
		if in.ContributorInsightsAction == "ENABLE" {
			insights[in.IndexName], out.ContributorInsightsStatus, out.ContributorInsightsMode = mode, "ENABLED", mode
		} else {
			delete(insights, in.IndexName)
		}
		raw, _ := json.Marshal(insights) // Strings always encode.
		_, err = tx.ExecContext(ctx, `UPDATE tables SET insights = ? WHERE id = ?`, string(raw), t.rowID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// insightsRules names the rules Contributor Insights would create for a table or index.
func insightsRules(t table, indexName string) []string {
	target := t.name
	if indexName != "" {
		target += "-" + indexName
	}
	return []string{"DynamoDBContributorInsights-PKC-" + target, "DynamoDBContributorInsights-PKT-" + target}
}

// DescribeContributorInsights reports a table's or index's Contributor Insights setting.
func (s *Service) DescribeContributorInsights(ctx context.Context, in *gen.DescribeContributorInsightsInput) (*gen.DescribeContributorInsightsOutput, error) {
	t, err := lookup(ctx, s.db, in.TableName)
	if err != nil {
		return nil, err
	}
	if err := t.insightsTarget(in.IndexName); err != nil {
		return nil, err
	}
	out := &gen.DescribeContributorInsightsOutput{TableName: t.name, IndexName: in.IndexName, ContributorInsightsStatus: "DISABLED"}
	if mode, ok := t.insights[in.IndexName]; ok {
		out.ContributorInsightsStatus, out.ContributorInsightsMode = "ENABLED", mode
		out.ContributorInsightsRuleList = insightsRules(t, in.IndexName)
	}
	return out, nil
}

// ListContributorInsights lists the Contributor Insights settings that are on, for one table
// or all of the caller's tables.
func (s *Service) ListContributorInsights(ctx context.Context, in *gen.ListContributorInsightsInput) (*gen.ListContributorInsightsOutput, error) {
	limit := maxInsightsSummaries
	if in.MaxResults != nil {
		if *in.MaxResults < 1 || *in.MaxResults > maxInsightsSummaries {
			return nil, validation("1 validation error detected: Value '%d' at 'maxResults' failed to satisfy constraint: Member must have value less than or equal to 100", *in.MaxResults)
		}
		limit = int(*in.MaxResults)
	}
	var names []string
	if in.TableName != "" {
		t, err := lookup(ctx, s.db, in.TableName)
		if err != nil {
			return nil, err
		}
		names = []string{t.name}
	} else {
		var err error
		if names, err = s.tableNames(ctx, "", 1<<30); err != nil {
			return nil, err
		}
	}
	var all []gen.ContributorInsightsSummary
	for _, name := range names {
		t, err := lookup(ctx, s.db, name)
		if err != nil {
			return nil, err
		}
		for _, index := range slices.Sorted(maps.Keys(t.insights)) {
			all = append(all, gen.ContributorInsightsSummary{TableName: t.name, IndexName: index, ContributorInsightsStatus: "ENABLED", ContributorInsightsMode: t.insights[index]})
		}
	}
	start := 0
	if in.NextToken != "" {
		n, err := strconv.Atoi(in.NextToken)
		if err != nil || n < 0 || n > len(all) {
			return nil, validation("Invalid NextToken")
		}
		start = n
	}
	end := min(start+limit, len(all))
	out := &gen.ListContributorInsightsOutput{ContributorInsightsSummaries: all[start:end]}
	if end < len(all) {
		out.NextToken = strconv.Itoa(end)
	}
	return out, nil
}

func autoScalingOf(t table) *gen.TableAutoScalingDescription {
	out := &gen.TableAutoScalingDescription{TableName: t.name, TableStatus: statusActive}
	for _, region := range t.global.Regions {
		out.Replicas = append(out.Replicas, gen.ReplicaAutoScalingDescription{RegionName: region, ReplicaStatus: statusActive})
	}
	return out
}

// DescribeTableReplicaAutoScaling reports the replicas of a global table. Auto scaling isn't
// set up, as capacity isn't limited locally.
func (s *Service) DescribeTableReplicaAutoScaling(ctx context.Context, in *gen.DescribeTableReplicaAutoScalingInput) (*gen.DescribeTableReplicaAutoScalingOutput, error) {
	t, err := lookup(ctx, s.db, in.TableName)
	if err != nil {
		return nil, err
	}
	return &gen.DescribeTableReplicaAutoScalingOutput{TableAutoScalingDescription: autoScalingOf(t)}, nil
}

// UpdateTableReplicaAutoScaling accepts auto scaling settings. They have no effect locally,
// where capacity isn't limited.
func (s *Service) UpdateTableReplicaAutoScaling(ctx context.Context, in *gen.UpdateTableReplicaAutoScalingInput) (*gen.UpdateTableReplicaAutoScalingOutput, error) {
	t, err := lookup(ctx, s.db, in.TableName)
	if err != nil {
		return nil, err
	}
	for _, u := range in.ReplicaUpdates {
		if !slices.Contains(t.global.Regions, u.RegionName) {
			return nil, noReplica(u.RegionName)
		}
	}
	for _, u := range in.GlobalSecondaryIndexUpdates {
		if _, ok := t.findIndex(u.IndexName); !ok {
			return nil, gen.NewResourceNotFoundExceptionError("Requested resource not found: Index: " + u.IndexName + " not found")
		}
	}
	return &gen.UpdateTableReplicaAutoScalingOutput{TableAutoScalingDescription: autoScalingOf(t)}, nil
}
