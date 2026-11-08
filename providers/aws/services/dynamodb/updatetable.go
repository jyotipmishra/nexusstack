package dynamodb

import (
	"context"
	"database/sql"
	"slices"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

// checkUnsupportedUpdates rejects table changes this build doesn't have yet.
func checkUnsupportedUpdates(in *gen.UpdateTableInput) error {
	switch {
	case in.GlobalTableSettingsReplicationMode != "", len(in.GlobalTableWitnessUpdates) > 0, in.MultiRegionConsistency != "":
		return awserr.Unsupported("Multi-Region strong consistency and settings replication modes")
	}
	if err := checkReplicaUpdates(in.ReplicaUpdates); err != nil {
		return err
	}
	creates := 0
	for _, u := range in.GlobalSecondaryIndexUpdates {
		if u.Create != nil || u.Delete != nil {
			creates++
		}
	}
	if creates > 1 {
		return gen.NewLimitExceededExceptionError("Subscriber limit exceeded: Only 1 online index can be created or deleted simultaneously per table")
	}
	return nil
}

// UpdateTable changes a table's billing mode, throughput or deletion protection, creates,
// deletes or resizes a global secondary index, creates or deletes a vector index, or adds, changes or deletes replicas in other
// regions. A new index or replica is filled from the existing items before the call returns,
// so it's active at once. Capacity and index changes apply to every replica.
func (s *Service) UpdateTable(ctx context.Context, in *gen.UpdateTableInput) (*gen.UpdateTableOutput, error) {
	if err := checkUnsupportedUpdates(in); err != nil {
		return nil, err
	}
	var out *gen.TableDescription
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		t, err := lookup(ctx, tx, in.TableName)
		if err != nil {
			return err
		}
		changed, err := applyTableSettings(&t, in)
		if err != nil {
			return err
		}
		created, err := applyIndexUpdates(&t, in)
		if err != nil {
			return err
		}
		if err := applyVectorUpdates(&t, in.VectorIndexUpdates); err != nil {
			return err
		}
		if !changed && len(in.GlobalSecondaryIndexUpdates) == 0 && len(in.ReplicaUpdates) == 0 && len(in.VectorIndexUpdates) == 0 {
			return validation("At least one of ProvisionedThroughput, BillingMode, UpdateStreamEnabled, GlobalSecondaryIndexUpdates or SSESpecification or ReplicaUpdates is required")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tables SET billing_mode = ?, read_units = ?, write_units = ?, deletion_protection = ?, indexes = ?, vectors = ? WHERE id = ?`,
			t.billing, t.readUnits, t.writeUnits, t.deletionProtection, mustJSON(t.indexes), vectorsJSON(t.vectors), t.rowID); err != nil {
			return err
		}
		if err := s.applyIndexData(ctx, tx, t, in, created); err != nil {
			return err
		}
		if err := s.applyStreamUpdate(ctx, tx, &t, in.StreamSpecification); err != nil {
			return err
		}
		if err := s.syncReplicas(ctx, tx, t, in, created); err != nil {
			return err
		}
		if err := s.applyReplicaUpdates(ctx, tx, &t, in.ReplicaUpdates); err != nil {
			return err
		}
		st, err := stats(ctx, tx, t)
		out = describe(t, st)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gen.UpdateTableOutput{TableDescription: out}, nil
}

// applyTableSettings applies the table-level changes, reporting whether there were any.
func applyTableSettings(t *table, in *gen.UpdateTableInput) (bool, error) {
	changed := in.SSESpecification != nil || in.TableClass != "" || in.OnDemandThroughput != nil || in.WarmThroughput != nil || in.StreamSpecification != nil
	if in.DeletionProtectionEnabled != nil {
		t.deletionProtection, changed = *in.DeletionProtectionEnabled, true
	}
	if in.BillingMode == "" && in.ProvisionedThroughput == nil {
		return changed, nil
	}
	mode := in.BillingMode
	if mode == "" {
		mode = t.billing
	}
	pt := in.ProvisionedThroughput
	if mode == provisioned && pt == nil && t.billing == provisioned {
		return true, nil // Already provisioned, and the throughput stays.
	}
	billing, read, write, err := checkBilling(mode, pt)
	if err != nil {
		return false, err
	}
	for i, ix := range t.indexes {
		switch {
		case !ix.Global:
		case billing == payPerRequest:
			t.indexes[i].ReadUnits, t.indexes[i].WriteUnits = 0, 0
		case ix.ReadUnits == 0:
			// Switching to provisioned: indexes take the table's throughput until they're given their own.
			t.indexes[i].ReadUnits, t.indexes[i].WriteUnits = read, write
		}
	}
	t.billing, t.readUnits, t.writeUnits = billing, read, write
	return true, nil
}

// keyTypes returns the types of the table's and its indexes' key attributes, with any new
// definitions. A definition can't change an existing key attribute's type.
func keyTypes(t table, defs []gen.AttributeDefinition) (map[string]string, error) {
	types, err := attributeTypes(defs)
	if err != nil {
		return nil, err
	}
	existing := t.keys()
	for _, ix := range t.indexes {
		existing = append(existing, ix.keys()...)
	}
	for _, k := range existing {
		if kind, ok := types[k.name]; ok && kind != k.kind {
			return nil, validation("One or more parameter values were invalid: Cannot change the type of attribute %s from %s to %s", k.name, k.kind, kind)
		}
		types[k.name] = k.kind
	}
	return types, nil
}

// applyIndexUpdates applies GlobalSecondaryIndexUpdates to the table's settings, returning
// the name of an index being created, if any.
func applyIndexUpdates(t *table, in *gen.UpdateTableInput) (string, error) {
	created := ""
	for _, u := range in.GlobalSecondaryIndexUpdates {
		switch {
		case u.Create != nil:
			types, err := keyTypes(*t, in.AttributeDefinitions)
			if err != nil {
				return "", err
			}
			c := u.Create
			ix, err := newIndex(c.IndexName, c.KeySchema, c.Projection, types, true)
			if err != nil {
				return "", err
			}
			if _, exists := t.findIndex(ix.Name); exists {
				return "", validation("One or more parameter values were invalid: Attempting to create an index which already exists")
			}
			if countGlobal(*t) >= maxGlobalIndexes {
				return "", gen.NewLimitExceededExceptionError("Subscriber limit exceeded: The number of global secondary indexes for this table exceeds the limit of 20")
			}
			if err := checkIndexThroughput(&ix, t.billing, c.ProvisionedThroughput); err != nil {
				return "", err
			}
			t.indexes = append(t.indexes, ix)
			created = ix.Name
		case u.Delete != nil:
			i := slices.IndexFunc(t.indexes, func(ix index) bool { return ix.Global && ix.Name == u.Delete.IndexName })
			if i < 0 {
				return "", gen.NewResourceNotFoundExceptionError("Requested resource not found: Index: " + u.Delete.IndexName + " not found")
			}
			t.indexes = slices.Delete(t.indexes, i, i+1)
		case u.Update != nil:
			i := slices.IndexFunc(t.indexes, func(ix index) bool { return ix.Global && ix.Name == u.Update.IndexName })
			if i < 0 {
				return "", gen.NewResourceNotFoundExceptionError("Requested resource not found: Index: " + u.Update.IndexName + " not found")
			}
			if u.Update.ProvisionedThroughput != nil {
				if err := checkIndexThroughput(&t.indexes[i], t.billing, u.Update.ProvisionedThroughput); err != nil {
					return "", err
				}
			}
		default:
			return "", validation("One or more parameter values were invalid: One of GlobalSecondaryIndexUpdate.Create, Update or Delete must be specified")
		}
	}
	return created, nil
}

func countGlobal(t table) int {
	n := 0
	for _, ix := range t.indexes {
		if ix.Global {
			n++
		}
	}
	return n
}

// applyIndexData removes a deleted index's entries and fills a new one from the table's
// items. An item whose key attribute has the wrong type is left out, as AWS's backfill does.
func (s *Service) applyIndexData(ctx context.Context, tx *sql.Tx, t table, in *gen.UpdateTableInput, created string) error {
	for _, u := range in.GlobalSecondaryIndexUpdates {
		if u.Delete != nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM index_items WHERE table_id = ? AND idx = ?`, t.rowID, u.Delete.IndexName); err != nil {
				return err
			}
		}
	}
	if created == "" {
		return nil
	}
	ix, _ := t.findIndex(created) // applyIndexUpdates just added it.
	rows, err := tx.QueryContext(ctx, `SELECT item FROM items WHERE table_id = ?`, t.rowID)
	if err != nil {
		return err
	}
	var items []string
	for rows.Next() {
		var raw string
		_ = rows.Scan(&raw) // The column is NOT NULL text.
		items = append(items, raw)
	}
	rows.Close()
	for _, raw := range items {
		item := decodeItem(raw)
		e, in, err := ix.entry(item)
		if err != nil || !in {
			continue
		}
		k, _ := t.keyOf(item) // Stored items always have valid keys.
		if _, err := tx.ExecContext(ctx, `INSERT INTO index_items (table_id, idx, hk, rk, thk, trk, segment) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			t.rowID, ix.Name, e.hk, e.rk, k.hk, k.rk, segmentOf(e.hk)); err != nil {
			return err
		}
	}
	return nil
}

// applyStreamUpdate turns a table's stream on or off.
func (s *Service) applyStreamUpdate(ctx context.Context, tx *sql.Tx, t *table, spec *gen.StreamSpecification) error {
	if spec == nil {
		return nil
	}
	on, view, err := checkStreamSpec(spec)
	switch {
	case err != nil:
		return err
	case on && t.streamID != 0:
		label, _ := latestStream(ctx, tx, *t) // The enabled stream is the latest.
		return validation("Table already has an enabled stream: %s", t.streamARN(label))
	case !on && t.streamID == 0:
		return validation("One or more parameter values were invalid: StreamSpecification: the table doesn't have an enabled stream")
	case on:
		return createStream(ctx, tx, t, view, s.clock.Now().UnixMilli())
	}
	return disableStream(ctx, tx, t, s.clock.Now().UnixMilli())
}
