package dynamodb

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/jyotipmishra/nexusstack/kernel/store"
	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/expr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/partiql"
)

const (
	maxBatchStatements    = 25
	maxTransactStatements = 100
)

// parseStatement parses a PartiQL statement and its parameters.
func parseStatement(src string, params []gen.AttributeValue) (*partiql.Statement, error) {
	values := make([]attr.Value, len(params))
	for i, p := range params {
		v, err := attr.Normalize(p)
		if err != nil {
			return nil, toValidation(err)
		}
		values[i] = v
	}
	st, err := partiql.Parse(src, values)
	var pe *partiql.Error
	if errors.As(err, &pe) {
		return nil, validation("%s", pe.Message)
	}
	return st, err
}

// keyEqualities collects the attribute = value comparisons joined by AND at the top of a
// condition, which is how a statement names an item or a partition.
func keyEqualities(c expr.Cond, out map[string]attr.Value) {
	switch c := c.(type) {
	case *expr.And:
		keyEqualities(c.Left, out)
		keyEqualities(c.Right, out)
	case *expr.Compare:
		if c.Op != "=" {
			return
		}
		path, pok := c.Left.(*expr.PathOperand)
		value, vok := c.Right.(*expr.ValueOperand)
		if !pok || !vok {
			path, pok = c.Right.(*expr.PathOperand)
			value, vok = c.Left.(*expr.ValueOperand)
		}
		if pok && vok && len(path.Path) == 1 {
			out[path.Path[0].Name] = value.Value
		}
	}
}

// itemKeyOf finds the full primary key a write's WHERE names.
func (t table) itemKeyOf(where expr.Cond) (map[string]gen.AttributeValue, error) {
	eq := map[string]attr.Value{}
	keyEqualities(where, eq)
	key := map[string]gen.AttributeValue{}
	for _, k := range t.keys() {
		v, ok := eq[k.name]
		if !ok {
			return nil, validation("Where clause does not contain a mandatory equality on all key attributes")
		}
		key[k.name] = v
	}
	return key, nil
}

func and(conds ...expr.Cond) expr.Cond {
	var out expr.Cond
	for _, c := range conds {
		switch {
		case c == nil:
		case out == nil:
			out = c
		default:
			out = &expr.And{Left: out, Right: c}
		}
	}
	return out
}

func exists(name string) expr.Cond {
	return &expr.Func{Name: "attribute_exists", Path: attr.Path{{Name: name}}}
}

// writeFor turns an INSERT, UPDATE or DELETE into a write action. An INSERT needs the item
// to be new, and an UPDATE or DELETE needs it to exist, as on AWS.
func (s *Service) writeFor(ctx context.Context, st *partiql.Statement, onFailure string) (*writeAction, error) {
	if err := checkOnFailure(onFailure); err != nil {
		return nil, err
	}
	t, err := lookup(ctx, s.db, st.Table)
	if err != nil {
		return nil, err
	}
	a := &writeAction{t: t, onFailure: onFailure, update: &expr.Update{}}
	if st.Kind == "INSERT" {
		a.kind = actionPut
		a.cond = &expr.Not{Cond: exists(t.hash.name)}
		return a, a.preparePut(st.Item)
	}
	key, err := t.itemKeyOf(st.Where)
	if err != nil {
		return nil, err
	}
	if a.keyAttrs, a.key, err = t.parseKey(key); err != nil {
		return nil, err
	}
	a.cond = and(exists(t.hash.name), st.Where)
	a.kind = actionDelete
	if st.Kind == "UPDATE" {
		a.kind = actionUpdate
		if a.update, err = updateOf(st); err != nil {
			return nil, err
		}
		for _, p := range a.update.Paths() {
			for _, k := range t.keys() {
				if p[0].Name == k.name {
					return nil, validation("One or more parameter values were invalid: Cannot update attribute %s. This attribute is part of the key", k.name)
				}
			}
		}
	}
	return a, nil
}

// updateWriter writes an UPDATE's SET and REMOVE clauses as an update expression with
// generated placeholders, so the expression parser checks and applies them.
type updateWriter struct {
	names  map[string]string
	values map[string]attr.Value
}

func (w *updateWriter) path(p attr.Path) string {
	var b strings.Builder
	for i, step := range p {
		if step.List {
			b.WriteString("[" + strconv.Itoa(step.Index) + "]")
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		k := "#p" + strconv.Itoa(len(w.names))
		w.names[k] = step.Name
		b.WriteString(k)
	}
	return b.String()
}

func (w *updateWriter) value(v partiql.Value) string {
	switch {
	case v.Path != nil:
		return w.path(v.Path)
	case v.Literal != nil:
		k := ":v" + strconv.Itoa(len(w.values))
		w.values[k] = *v.Literal
		return k
	case v.Op != "":
		return w.value(v.Args[0]) + " " + v.Op + " " + w.value(v.Args[1])
	}
	return v.Func + "(" + w.value(v.Args[0]) + ", " + w.value(v.Args[1]) + ")"
}

func updateOf(st *partiql.Statement) (*expr.Update, error) {
	w := &updateWriter{names: map[string]string{}, values: map[string]attr.Value{}}
	var set, add, del, remove []string
	for _, a := range st.Set {
		switch a.Value.Func {
		case "set_add", "set_delete":
			// set_add(s, <<...>>) assigned to s is ADD, and set_delete is DELETE.
			target := a.Value.Args[0]
			if target.Path == nil || target.Path.String() != a.Path.String() || a.Value.Args[1].Literal == nil {
				return nil, validation("%s must change the attribute it's assigned to, with a literal set", a.Value.Func)
			}
			action := w.path(a.Path) + " " + w.value(a.Value.Args[1])
			if a.Value.Func == "set_add" {
				add = append(add, action)
			} else {
				del = append(del, action)
			}
		default:
			set = append(set, w.path(a.Path)+" = "+w.value(a.Value))
		}
	}
	for _, p := range st.Remove {
		remove = append(remove, w.path(p))
	}
	var clauses []string
	for _, c := range []struct {
		keyword string
		actions []string
	}{{"SET", set}, {"REMOVE", remove}, {"ADD", add}, {"DELETE", del}} {
		if len(c.actions) > 0 {
			clauses = append(clauses, c.keyword+" "+strings.Join(c.actions, ", "))
		}
	}
	u, err := expr.ParseUpdate(expr.NewContext(w.names, w.values), strings.Join(clauses, " "))
	return u, toValidation(err)
}

// returned picks what RETURNING asks for.
func returned(st *partiql.Statement, a *writeAction, old, item attr.Item) []map[string]gen.AttributeValue {
	var out attr.Item
	switch st.Returning {
	case "ALL OLD":
		out = old
	case "ALL NEW":
		out = item
	case "MODIFIED OLD":
		out = nonEmpty(attr.Project(old, a.update.Paths()))
	case "MODIFIED NEW":
		out = nonEmpty(attr.Project(item, a.update.Paths()))
	}
	if out == nil {
		return nil
	}
	return []map[string]gen.AttributeValue{out}
}

// duplicate turns a failed INSERT condition into the error AWS reports for it.
func duplicate(st *partiql.Statement, err error) error {
	var e *awserr.Error
	if st.Kind == "INSERT" && errors.As(err, &e) && strings.HasSuffix(e.Type, "ConditionalCheckFailedException") {
		return gen.NewDuplicateItemExceptionError("Duplicate primary key exists in table")
	}
	return err
}

// nextToken encodes where a SELECT stopped, and parseNextToken reads it back.
func nextToken(key attr.Item) string {
	if key == nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString([]byte(mustEncode(key)))
}

func parseNextToken(token string) (map[string]gen.AttributeValue, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	var key map[string]gen.AttributeValue
	if err == nil {
		err = json.Unmarshal(raw, &key)
	}
	if err != nil {
		return nil, validation("Invalid NextToken")
	}
	return key, nil
}

// selectRows runs a SELECT. It reads one partition when the WHERE names the partition key,
// and scans otherwise; the whole WHERE filters what's read.
func (s *Service) selectRows(ctx context.Context, st *partiql.Statement, consistent *bool, limit *int32, token, consumed string) (page, readRequest, error) {
	if err := checkCapacityMode(consumed); err != nil {
		return page{}, readRequest{}, err
	}
	t, err := lookup(ctx, s.db, st.Table)
	if err != nil {
		return page{}, readRequest{}, err
	}
	r := readRequest{source: source{t: t}, filter: st.Where, projection: st.Projection, consistent: consistent != nil && *consistent, consumed: consumed}
	if st.Index != "" {
		ix, ok := t.findIndex(st.Index)
		if !ok {
			return page{}, readRequest{}, validation("The table does not have the specified index: %s", st.Index)
		}
		if ix.Global && r.consistent {
			return page{}, readRequest{}, validation("Consistent reads are not supported on global secondary indexes")
		}
		r.ix = &ix
	}
	if limit != nil {
		if *limit < 1 {
			return page{}, readRequest{}, validation("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value greater than or equal to 1", *limit)
		}
		r.limit = int(*limit)
	}
	eq := map[string]attr.Value{}
	keyEqualities(st.Where, eq)
	hash, partition := eq[r.hash().name]
	partition = partition && attr.Kind(hash) == r.hash().kind && len(attr.KeyBytes(hash)) > 0
	var where string
	var args []any
	cols := r.order(!partition)
	if partition {
		where, args = " AND k.hk = ?", []any{attr.KeyBytes(hash)}
	}
	if token != "" {
		raw, err := parseNextToken(token)
		if err != nil {
			return page{}, readRequest{}, err
		}
		start, err := r.parseStartKey(raw)
		if err != nil {
			return page{}, readRequest{}, err
		}
		where += after(cols, ">")
		args = append(args, r.position(start, !partition)...)
	}
	p, err := s.readRows(ctx, r, where, args, orderBy(cols, "ASC"))
	return p, r, err
}

// ExecuteStatement runs one PartiQL statement.
func (s *Service) ExecuteStatement(ctx context.Context, in *gen.ExecuteStatementInput) (*gen.ExecuteStatementOutput, error) {
	st, err := parseStatement(in.Statement, in.Parameters)
	if err != nil {
		return nil, err
	}
	if st.Kind == "SELECT" {
		p, r, err := s.selectRows(ctx, st, in.ConsistentRead, in.Limit, in.NextToken, in.ReturnConsumedCapacity)
		if err != nil {
			return nil, err
		}
		return &gen.ExecuteStatementOutput{Items: p.items, LastEvaluatedKey: p.lastKey, NextToken: nextToken(p.lastKey), ConsumedCapacity: r.consumedCapacity(p)}, nil
	}
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	a, err := s.writeFor(ctx, st, in.ReturnValuesOnConditionCheckFailure)
	if err != nil {
		return nil, err
	}
	old, item, err := s.run(ctx, a)
	if err != nil {
		return nil, duplicate(st, err)
	}
	out := &gen.ExecuteStatementOutput{Items: returned(st, a, old, item)}
	out.ConsumedCapacity, _ = capacity(in.ReturnConsumedCapacity, a.t.name, writeUnits(old, item), true)
	return out, nil
}

// getFor turns a SELECT that names one whole item into a read of that item, as batches and
// transactions need.
func (s *Service) getFor(ctx context.Context, st *partiql.Statement) (*getAction, error) {
	t, err := lookup(ctx, s.db, st.Table)
	if err != nil {
		return nil, err
	}
	if st.Index != "" {
		return nil, validation("Batch and transaction reads can't use an index")
	}
	key, err := t.itemKeyOf(st.Where)
	if err != nil {
		return nil, err
	}
	g := &getAction{t: t, projection: st.Projection}
	_, g.key, err = t.parseKey(key)
	return g, err
}

// statementKinds checks that statements are all reads or all writes, as AWS requires.
func statementKinds(sts []*partiql.Statement) (reads bool, err error) {
	reads = sts[0].Kind == "SELECT"
	for _, st := range sts {
		if (st.Kind == "SELECT") != reads {
			return false, validation("Statements must all be reads or all be writes")
		}
	}
	return reads, nil
}

// errorCode names an error for a batch response: its type without the Exception suffix.
func errorCode(err error) *gen.BatchStatementError {
	var e *awserr.Error
	if !errors.As(err, &e) {
		return &gen.BatchStatementError{Code: "InternalServerError", Message: "NexusStack hit an internal error. Check its logs."}
	}
	_, name, _ := strings.Cut(e.Type, "#")
	out := &gen.BatchStatementError{Code: strings.TrimSuffix(name, "Exception"), Message: e.Message}
	if item, ok := e.Fields["Item"].(attr.Item); ok {
		out.Item = item
	}
	return out
}

// BatchExecuteStatement runs up to 25 statements, all reads or all writes. Each succeeds or
// fails on its own, and a failure is reported in its response rather than as an error.
func (s *Service) BatchExecuteStatement(ctx context.Context, in *gen.BatchExecuteStatementInput) (*gen.BatchExecuteStatementOutput, error) {
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	if n := len(in.Statements); n < 1 || n > maxBatchStatements {
		return nil, validation("1 validation error detected: Value at 'statements' failed to satisfy constraint: Member must have length less than or equal to 25 and greater than or equal to 1")
	}
	out := &gen.BatchExecuteStatementOutput{Responses: make([]gen.BatchStatementResponse, len(in.Statements))}
	sts := make([]*partiql.Statement, len(in.Statements))
	for i, req := range in.Statements {
		st, err := parseStatement(req.Statement, req.Parameters)
		if err != nil {
			return nil, err
		}
		sts[i] = st
		out.Responses[i].TableName = st.Table
	}
	reads, err := statementKinds(sts)
	if err != nil {
		return nil, err
	}
	used := usage{}
	for i, st := range sts {
		var item attr.Item
		var units float64
		var err error
		if reads {
			item, units, err = s.batchRead(ctx, st, in.Statements[i].ConsistentRead)
		} else {
			units, err = s.batchWrite(ctx, st, in.Statements[i].ReturnValuesOnConditionCheckFailure)
		}
		if err != nil {
			out.Responses[i].Error = errorCode(duplicate(st, err))
			continue
		}
		out.Responses[i].Item = item
		used[st.Table] += units
	}
	out.ConsumedCapacity = used.report(in.ReturnConsumedCapacity, !reads)
	return out, nil
}

func (s *Service) batchRead(ctx context.Context, st *partiql.Statement, consistent *bool) (attr.Item, float64, error) {
	g, err := s.getFor(ctx, st)
	if err != nil {
		return nil, 0, err
	}
	item, err := g.read(ctx, s.db)
	return item, units(g.size, false, consistent != nil && *consistent), err
}

func (s *Service) batchWrite(ctx context.Context, st *partiql.Statement, onFailure string) (float64, error) {
	a, err := s.writeFor(ctx, st, onFailure)
	if err != nil {
		return 0, err
	}
	old, item, err := s.run(ctx, a)
	return writeUnits(old, item), err
}

// ExecuteTransaction runs up to 100 statements as one transaction: all reads, read at one
// point in time, or all writes, applied all or none.
func (s *Service) ExecuteTransaction(ctx context.Context, in *gen.ExecuteTransactionInput) (*gen.ExecuteTransactionOutput, error) {
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	if n := len(in.TransactStatements); n < 1 || n > maxTransactStatements {
		return nil, validation("1 validation error detected: Value at 'transactStatements' failed to satisfy constraint: Member must have length less than or equal to 100 and greater than or equal to 1")
	}
	sts := make([]*partiql.Statement, len(in.TransactStatements))
	for i, req := range in.TransactStatements {
		st, err := parseStatement(req.Statement, req.Parameters)
		if err != nil {
			return nil, err
		}
		sts[i] = st
	}
	reads, err := statementKinds(sts)
	if err != nil {
		return nil, err
	}
	if reads {
		return s.transactReads(ctx, sts, in.ReturnConsumedCapacity)
	}
	var actions []*writeAction
	for i, st := range sts {
		a, err := s.writeFor(ctx, st, in.TransactStatements[i].ReturnValuesOnConditionCheckFailure)
		if err != nil {
			return nil, err
		}
		for _, b := range actions {
			if sameItem(a.t, a.key, b.t, b.key) {
				return nil, errOneItemTwice
			}
		}
		actions = append(actions, a)
	}
	used, err := s.commit(ctx, in.ClientRequestToken, in.TransactStatements, actions)
	if err != nil {
		return nil, err
	}
	return &gen.ExecuteTransactionOutput{ConsumedCapacity: used.report(in.ReturnConsumedCapacity, true)}, nil
}

func (s *Service) transactReads(ctx context.Context, sts []*partiql.Statement, consumed string) (*gen.ExecuteTransactionOutput, error) {
	var gets []*getAction
	for _, st := range sts {
		g, err := s.getFor(ctx, st)
		if err != nil {
			return nil, err
		}
		for _, o := range gets {
			if sameItem(g.t, g.key, o.t, o.key) {
				return nil, errOneItemTwice
			}
		}
		gets = append(gets, g)
	}
	out := &gen.ExecuteTransactionOutput{Responses: make([]gen.ItemResponse, len(gets))}
	used := usage{}
	err := store.InTx(ctx, s.db, func(tx *sql.Tx) error {
		for i, g := range gets {
			item, err := g.read(ctx, tx)
			if err != nil {
				return err
			}
			out.Responses[i].Item = item
			used[g.t.name] += 2 * units(g.size, false, true)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out.ConsumedCapacity = used.report(consumed, false)
	return out, nil
}
