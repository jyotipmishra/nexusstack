package dynamodb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jyotipmishra/nexusstack/kernel/scheduler"
	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
)

const (
	expireTimerKind = "dynamodb.expire-items"
	expireEvery     = time.Minute
	expireBatch     = 1000
	// TTL leaves alone items whose expiry is more than five years in the past, as on AWS.
	ttlHorizon  = 5 * 365 * 24 * time.Hour
	maxTags     = 50
	maxTagKey   = 128
	maxTagValue = 256
)

type hostKey struct{}

// expiresAt returns when an item expires, in seconds since 1970, or nil if it doesn't: TTL is
// off, the item has no TTL attribute, or the attribute isn't a number.
func expiresAt(ttl string, item attr.Item) any {
	v, ok := item[ttl]
	if ttl == "" || !ok || v.N == nil {
		return nil
	}
	seconds, _ := strconv.ParseFloat(*v.N, 64) // Stored numbers always parse.
	if seconds >= math.MaxInt64 || seconds <= math.MinInt64 {
		return nil
	}
	return int64(math.Floor(seconds))
}

// expireItems deletes expired items, with their index entries, recording each deletion in
// the table's stream as DynamoDB's own. It also prunes old stream records.
func (s *Service) expireItems(ctx context.Context, _ scheduler.Timer) error {
	now := s.clock.Now()
	for ctx.Err() == nil {
		n, err := s.expireBatch(ctx, now)
		if err != nil {
			return err
		}
		if n < expireBatch {
			if err := s.pruneHistory(ctx, now); err != nil {
				return err
			}
			return s.pruneStreams(ctx, now)
		}
	}
	return ctx.Err()
}

func (s *Service) expireBatch(ctx context.Context, at time.Time) (int, error) {
	now, horizon := at.Unix(), at.Add(-ttlHorizon).Unix()
	n := 0
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT table_id, hk, rk FROM items WHERE expires IS NOT NULL AND expires <= ? AND expires > ? LIMIT ?`, now, horizon, expireBatch)
		if err != nil {
			return err
		}
		type expired struct {
			table int64
			key   itemKey
		}
		var items []expired
		for rows.Next() {
			var e expired
			_ = rows.Scan(&e.table, &e.key.hk, &e.key.rk) // The columns are NOT NULL.
			e.key = e.key.stored()
			items = append(items, e)
		}
		rows.Close()
		tables := map[int64]table{}
		for _, e := range items {
			t, ok := tables[e.table]
			if !ok {
				if t, err = scanTable(tx.QueryRowContext(ctx, `SELECT `+tableColumns+` FROM tables WHERE id = ?`, e.table)); err != nil {
					return err
				}
				tables[e.table] = t
			}
			old, err := load(ctx, tx, t, e.key)
			if err != nil {
				return err
			}
			if err := remove(ctx, tx, t, e.key); err != nil {
				return err
			}
			if err := recordHistory(ctx, tx, t, e.key, nil, at); err != nil {
				return err
			}
			if err := recordChange(ctx, tx, t, old, nil, at, true); err != nil {
				return err
			}
		}
		n = len(items)
		return nil
	})
	return n, err
}

// UpdateTimeToLive turns TTL on or off. Turning it on applies to the items already stored.
func (s *Service) UpdateTimeToLive(ctx context.Context, in *gen.UpdateTimeToLiveInput) (*gen.UpdateTimeToLiveOutput, error) {
	spec := in.TimeToLiveSpecification
	if spec == nil || spec.Enabled == nil || spec.AttributeName == "" {
		return nil, validation("1 validation error detected: TimeToLiveSpecification must have both Enabled and AttributeName set")
	}
	if err := attr.CheckName(spec.AttributeName); err != nil {
		return nil, toValidation(err)
	}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := lookup(ctx, tx, in.TableName)
		if err != nil {
			return err
		}
		switch {
		case *spec.Enabled && t.ttl != "":
			return validation("TimeToLive is already enabled")
		case !*spec.Enabled && t.ttl == "":
			return validation("TimeToLive is already disabled")
		case !*spec.Enabled && t.ttl != spec.AttributeName:
			return validation("TimeToLive is active on a different AttributeName: current AttributeName is %s", t.ttl)
		}
		ttl := ""
		if *spec.Enabled {
			ttl = spec.AttributeName
		}
		// A version 2019.11.21 global table has the same TTL setting in every replica.
		targets := []table{t}
		if t.global.Version == versionCurrent {
			replicas, err := replicasOf(ctx, tx, t)
			if err != nil {
				return err
			}
			targets = append(targets, replicas...)
		}
		for _, r := range targets {
			r.ttl = ttl
			if _, err := tx.ExecContext(ctx, `UPDATE tables SET ttl_attribute = ? WHERE id = ?`, r.ttl, r.rowID); err != nil {
				return err
			}
			if err := setExpiry(ctx, tx, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &gen.UpdateTimeToLiveOutput{TimeToLiveSpecification: spec}, nil
}

// setExpiry recomputes every item's expiry after TTL changes.
func setExpiry(ctx context.Context, tx *sql.Tx, t table) error {
	if t.ttl == "" {
		_, err := tx.ExecContext(ctx, `UPDATE items SET expires = NULL WHERE table_id = ?`, t.rowID)
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT hk, rk, item FROM items WHERE table_id = ?`, t.rowID)
	if err != nil {
		return err
	}
	type stored struct {
		key  itemKey
		item string
	}
	var items []stored
	for rows.Next() {
		var s stored
		_ = rows.Scan(&s.key.hk, &s.key.rk, &s.item) // The columns are NOT NULL.
		s.key = s.key.stored()
		items = append(items, s)
	}
	rows.Close()
	for _, s := range items {
		if _, err := tx.ExecContext(ctx, `UPDATE items SET expires = ? WHERE table_id = ? AND hk = ? AND rk = ?`,
			expiresAt(t.ttl, decodeItem(s.item)), t.rowID, s.key.hk, s.key.rk); err != nil {
			return err
		}
	}
	return nil
}

// DescribeTimeToLive reports whether TTL is on, and its attribute.
func (s *Service) DescribeTimeToLive(ctx context.Context, in *gen.DescribeTimeToLiveInput) (*gen.DescribeTimeToLiveOutput, error) {
	t, err := lookup(ctx, s.db, in.TableName)
	if err != nil {
		return nil, err
	}
	d := &gen.TimeToLiveDescription{TimeToLiveStatus: "DISABLED"}
	if t.ttl != "" {
		d.TimeToLiveStatus, d.AttributeName = "ENABLED", t.ttl
	}
	return &gen.DescribeTimeToLiveOutput{TimeToLiveDescription: d}, nil
}

// addTags validates tags and adds them to a table's.
func addTags(current map[string]string, tags []gen.Tag) (map[string]string, error) {
	out := maps.Clone(current)
	if out == nil {
		out = map[string]string{}
	}
	for _, tag := range tags {
		switch {
		case tag.Key == "" || len(tag.Key) > maxTagKey:
			return nil, validation("1 validation error detected: Value '%s' at 'tags.member.key' failed to satisfy constraint: Member must have length less than or equal to 128 and greater than or equal to 1", tag.Key)
		case len(tag.Value) > maxTagValue:
			return nil, validation("1 validation error detected: Value at 'tags.member.value' failed to satisfy constraint: Member must have length less than or equal to 256")
		case strings.HasPrefix(tag.Key, "aws:"):
			return nil, validation("One or more parameter values were invalid: Tag keys can't start with the reserved prefix aws:")
		}
		out[tag.Key] = tag.Value
	}
	if len(out) > maxTags {
		return nil, validation("One or more parameter values were invalid: Too many tags; a table can have at most 50")
	}
	return out, nil
}

func tagsJSON(tags map[string]string) string {
	raw, _ := json.Marshal(tags) // Strings always encode.
	return string(raw)
}

// tableFromARN finds the table an ARN names, in the caller's account and region.
func tableFromARN(ctx context.Context, q querier, arn string) (table, error) {
	missing := gen.NewResourceNotFoundExceptionError("Requested resource not found: ResourcArn: " + arn + " not found")
	account, region := scope(ctx)
	name, ok := strings.CutPrefix(arn, "arn:aws:dynamodb:"+region+":"+account+":table/")
	if !ok || strings.Contains(name, "/") {
		return table{}, missing
	}
	// An API error here means the name isn't valid or the table doesn't exist.
	t, err := lookup(ctx, q, name)
	var e *awserr.Error
	if errors.As(err, &e) {
		return table{}, missing
	}
	return t, err
}

// TagResource adds or replaces tags on a table.
func (s *Service) TagResource(ctx context.Context, in *gen.TagResourceInput) (*gen.Unit, error) {
	return &gen.Unit{}, s.changeTags(ctx, in.ResourceArn, func(t table) (map[string]string, error) { return addTags(t.tags, in.Tags) })
}

// UntagResource removes tags from a table. Removing a tag it doesn't have succeeds.
func (s *Service) UntagResource(ctx context.Context, in *gen.UntagResourceInput) (*gen.Unit, error) {
	return &gen.Unit{}, s.changeTags(ctx, in.ResourceArn, func(t table) (map[string]string, error) {
		out := maps.Clone(t.tags)
		for _, k := range in.TagKeys {
			delete(out, k)
		}
		return out, nil
	})
}

func (s *Service) changeTags(ctx context.Context, arn string, change func(table) (map[string]string, error)) error {
	return store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := tableFromARN(ctx, tx, arn)
		if err != nil {
			return err
		}
		tags, err := change(t)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tables SET tags = ? WHERE id = ?`, tagsJSON(tags), t.rowID)
		return err
	})
}

// ListTagsOfResource returns a table's tags in key order, all in one page.
func (s *Service) ListTagsOfResource(ctx context.Context, in *gen.ListTagsOfResourceInput) (*gen.ListTagsOfResourceOutput, error) {
	t, err := tableFromARN(ctx, s.db, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	out := &gen.ListTagsOfResourceOutput{}
	for _, k := range slices.Sorted(maps.Keys(t.tags)) {
		out.Tags = append(out.Tags, gen.Tag{Key: k, Value: t.tags[k]})
	}
	return out, nil
}

// DescribeLimits returns AWS's default capacity quotas. Nothing enforces them locally.
func (s *Service) DescribeLimits(context.Context, *gen.DescribeLimitsInput) (*gen.DescribeLimitsOutput, error) {
	account, table := int64(80000), int64(40000)
	return &gen.DescribeLimitsOutput{
		AccountMaxReadCapacityUnits: &account, AccountMaxWriteCapacityUnits: &account,
		TableMaxReadCapacityUnits: &table, TableMaxWriteCapacityUnits: &table,
	}, nil
}

// DescribeEndpoints returns the address the client used, so endpoint discovery keeps it here.
func (s *Service) DescribeEndpoints(ctx context.Context, _ *gen.DescribeEndpointsRequest) (*gen.DescribeEndpointsResponse, error) {
	host, _ := ctx.Value(hostKey{}).(string)
	minutes := int64(1440)
	return &gen.DescribeEndpointsResponse{Endpoints: []gen.Endpoint{{Address: host, CachePeriodInMinutes: &minutes}}}, nil
}
