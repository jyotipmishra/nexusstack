package dynamodb

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/attr"
	"github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/expr"
)

// A vector index finds the items whose vector attribute is nearest a search vector. A search
// compares the search vector with every item's vector, so it always finds the true nearest
// items, where AWS's index is approximate. That suits the table sizes used in development.
// An item is in the index when its vector attribute is a list of numbers of the index's
// dimensions; other items are left out, as items without a key attribute are left out of a
// global secondary index.

const (
	distanceCosine      = "COSINE"
	distanceEuclidean   = "EUCLIDEAN"
	distanceDot         = "DOT_PRODUCT"
	searchHash          = "HASH"
	searchFilter        = "INLINE_FILTER"
	maxVectorDimensions = 4096
)

// vectorIndex is a vector index's settings, stored as JSON with its table.
type vectorIndex struct {
	Name       string   `json:"name"`
	Attribute  string   `json:"attribute"`
	Dimensions int64    `json:"dimensions"`
	Distance   string   `json:"distance"`
	Hash       string   `json:"hash,omitempty"`
	Filters    []string `json:"filters,omitempty"`
	Projection string   `json:"projection"`
	NonKey     []string `json:"nonKey,omitempty"`
}

func vectorsJSON(v []vectorIndex) string {
	raw, _ := json.Marshal(append([]vectorIndex{}, v...)) // Strings and numbers always encode.
	return string(raw)
}

// newVectorIndex validates one vector index definition.
func newVectorIndex(v gen.VectorIndex) (vectorIndex, error) {
	if !validTableName.MatchString(v.IndexName) {
		return vectorIndex{}, validation("1 validation error detected: Value '%s' at 'indexName' failed to satisfy constraint: Member must satisfy regular expression pattern: [a-zA-Z0-9_.-]+ and have length between 3 and 255", v.IndexName)
	}
	switch {
	case v.VectorAttribute == nil || v.VectorAttribute.AttributeName == "":
		return vectorIndex{}, validation("One or more parameter values were invalid: VectorAttribute must be specified for vector index: %s", v.IndexName)
	case v.Dimensions == nil || *v.Dimensions < 1 || *v.Dimensions > maxVectorDimensions:
		return vectorIndex{}, validation("One or more parameter values were invalid: Dimensions for vector index %s must be between 1 and 4096", v.IndexName)
	case v.DistanceFunction != distanceCosine && v.DistanceFunction != distanceEuclidean && v.DistanceFunction != distanceDot:
		return vectorIndex{}, validation("1 validation error detected: Value '%s' at 'distanceFunction' failed to satisfy constraint: Member must satisfy enum value set: [COSINE, DOT_PRODUCT, EUCLIDEAN]", v.DistanceFunction)
	}
	if err := checkProjection(v.IndexName, v.Projection); err != nil {
		return vectorIndex{}, err
	}
	ix := vectorIndex{Name: v.IndexName, Attribute: v.VectorAttribute.AttributeName, Dimensions: *v.Dimensions, Distance: v.DistanceFunction,
		Projection: v.Projection.ProjectionType, NonKey: v.Projection.NonKeyAttributes}
	seen := map[string]bool{ix.Attribute: true}
	for _, e := range v.SearchSchema {
		name := e.AttributeName
		switch {
		case e.SearchSchemaElementType != searchHash && e.SearchSchemaElementType != searchFilter:
			return vectorIndex{}, validation("1 validation error detected: Value '%s' at 'searchSchemaElementType' failed to satisfy constraint: Member must satisfy enum value set: [HASH, INLINE_FILTER]", e.SearchSchemaElementType)
		case name == "" || seen[name]:
			return vectorIndex{}, validation("One or more parameter values were invalid: Attribute '%s' can be used only once in vector index %s", name, ix.Name)
		case e.SearchSchemaElementType == searchFilter:
			ix.Filters = append(ix.Filters, name)
		case ix.Hash != "":
			return vectorIndex{}, validation("One or more parameter values were invalid: Vector index %s can have only one HASH search schema element", ix.Name)
		default:
			ix.Hash = name
		}
		seen[name] = true
	}
	return ix, nil
}

// buildVectorIndexes validates a new table's vector indexes.
func buildVectorIndexes(defs []gen.VectorIndex) ([]vectorIndex, error) {
	var out []vectorIndex
	for _, d := range defs {
		v, err := newVectorIndex(d)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// checkVectorIndexes checks a table's vector indexes against each other and its other
// indexes: names are unique, and indexes of one attribute agree on its dimensions.
func checkVectorIndexes(t table) error {
	for i, v := range t.vectors {
		if _, ok := t.findIndex(v.Name); ok || slices.ContainsFunc(t.vectors[:i], func(o vectorIndex) bool { return o.Name == v.Name }) {
			return validation("One or more parameter values were invalid: Duplicate index name: %s", v.Name)
		}
		if j := slices.IndexFunc(t.vectors[:i], func(o vectorIndex) bool { return o.Attribute == v.Attribute && o.Dimensions != v.Dimensions }); j >= 0 {
			return validation("One or more parameter values were invalid: Vector indexes %s and %s use attribute %s with different dimensions", t.vectors[j].Name, v.Name, v.Attribute)
		}
	}
	return nil
}

// applyVectorUpdates creates or deletes a vector index. It's ready at once: searches read
// the table's items, so there's nothing to fill.
func applyVectorUpdates(t *table, updates []gen.VectorIndexUpdate) error {
	if len(updates) > 1 {
		return gen.NewLimitExceededExceptionError("Subscriber limit exceeded: Only 1 vector index can be created or deleted per UpdateTable call")
	}
	for _, u := range updates {
		switch {
		case (u.Create == nil) == (u.Delete == nil):
			return validation("One or more parameter values were invalid: A vector index update must have exactly one of Create and Delete")
		case u.Create != nil:
			v, err := newVectorIndex(gen.VectorIndex(*u.Create))
			if err != nil {
				return err
			}
			t.vectors = append(slices.Clone(t.vectors), v)
		default:
			i := t.findVectorIndex(u.Delete.IndexName)
			if i < 0 {
				return gen.NewResourceNotFoundExceptionError("Requested resource not found: Index: " + u.Delete.IndexName + " not found")
			}
			t.vectors = slices.Delete(slices.Clone(t.vectors), i, i+1)
		}
	}
	return checkVectorIndexes(*t)
}

// findVectorIndex returns the position of a vector index in the table's, or -1.
func (t table) findVectorIndex(name string) int {
	return slices.IndexFunc(t.vectors, func(v vectorIndex) bool { return v.Name == name })
}

func (v vectorIndex) schema() []gen.SearchSchemaElement {
	var out []gen.SearchSchemaElement
	if v.Hash != "" {
		out = append(out, gen.SearchSchemaElement{AttributeName: v.Hash, SearchSchemaElementType: searchHash})
	}
	for _, f := range v.Filters {
		out = append(out, gen.SearchSchemaElement{AttributeName: f, SearchSchemaElementType: searchFilter})
	}
	return out
}

// describeVectors reports a table's vector indexes. Their item count and size are 0, as
// AWS reports them only every six hours.
func describeVectors(out *gen.TableDescription, t table) {
	for _, v := range t.vectors {
		dims, backfilling, zero := v.Dimensions, false, int64(0)
		out.VectorIndexes = append(out.VectorIndexes, gen.VectorIndexDescription{
			IndexName: v.Name, IndexArn: t.arn() + "/index/" + v.Name, IndexStatus: statusActive, Backfilling: &backfilling,
			Dimensions: &dims, DistanceFunction: v.Distance, VectorAttribute: &gen.VectorAttributeDefinition{AttributeName: v.Attribute},
			SearchSchema: v.schema(), Projection: &gen.Projection{ProjectionType: v.Projection, NonKeyAttributes: v.NonKey},
			ItemCount: &zero, IndexSizeBytes: &zero,
		})
	}
}

// vectorInfo reports a backed-up table's vector indexes.
func vectorInfo(vectors []vectorIndex) []gen.VectorIndexInfo {
	var out []gen.VectorIndexInfo
	for _, v := range vectors {
		dims := v.Dimensions
		out = append(out, gen.VectorIndexInfo{
			IndexName: v.Name, Dimensions: &dims, DistanceFunction: v.Distance, VectorAttribute: &gen.VectorAttributeDefinition{AttributeName: v.Attribute},
			SearchSchema: v.schema(), Projection: &gen.Projection{ProjectionType: v.Projection, NonKeyAttributes: v.NonKey},
		})
	}
	return out
}

// float32Of reads a number as a 32-bit float, the precision vectors are compared in.
func float32Of(v attr.Value) (float64, bool) {
	if attr.Kind(v) != attr.N {
		return 0, false
	}
	f, err := strconv.ParseFloat(*v.N, 32)
	return f, err == nil
}

// vectorOf reads a list of numbers as a vector of the index's dimensions.
func (v vectorIndex) vectorOf(val attr.Value, ok bool) ([]float64, bool) {
	if !ok || attr.Kind(val) != attr.L || int64(len(val.L)) != v.Dimensions {
		return nil, false
	}
	out := make([]float64, len(val.L))
	for i, e := range val.L {
		if out[i], ok = float32Of(e); !ok {
			return nil, false
		}
	}
	return out, true
}

// score returns how near a vector is to the search vector, and false if a COSINE score is
// undefined because the vector is all zeros.
func (v vectorIndex) score(a, b []float64) (float64, bool) {
	var dot, na, nb, sq float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
		sq += (a[i] - b[i]) * (a[i] - b[i])
	}
	switch v.Distance {
	case distanceCosine:
		return 1 - dot/math.Sqrt(na*nb), na != 0 && nb != 0
	case distanceEuclidean:
		return math.Sqrt(sq), true
	}
	return dot, true
}

// project returns the attributes of an item the index holds: the table's keys, the vector,
// the search schema attributes and the index's other attributes.
func (v vectorIndex) project(t table, item attr.Item) attr.Item {
	if v.Projection == projectAll {
		return item
	}
	out := attr.Item{}
	for _, name := range v.projected(t) {
		if val, ok := item[name]; ok {
			out[name] = val
		}
	}
	return out
}

func (v vectorIndex) projected(t table) []string {
	return slices.Concat(v.NonKey, v.Filters, []string{t.hash.name, t.rng.name, v.Attribute, v.Hash})
}

// term is one equality in a search condition.
type term struct {
	name  string
	value attr.Value
}

// searchTerms reads a search condition, which can only test search schema attributes for
// equality, joined with AND. A HASH attribute must be tested.
func (v vectorIndex) searchTerms(c expr.Cond) ([]term, error) {
	var terms []term
	var walk func(expr.Cond) bool
	walk = func(c expr.Cond) bool {
		switch c := c.(type) {
		case nil:
			return true
		case *expr.And:
			return walk(c.Left) && walk(c.Right)
		case *expr.Compare:
			p, path := c.Left.(*expr.PathOperand)
			val, value := c.Right.(*expr.ValueOperand)
			if !path {
				p, path = c.Right.(*expr.PathOperand)
				val, value = c.Left.(*expr.ValueOperand)
			}
			if c.Op != "=" || !path || !value || len(p.Path) != 1 || p.Path[0].Name != v.Hash && !slices.Contains(v.Filters, p.Path[0].Name) {
				return false
			}
			terms = append(terms, term{p.Path[0].Name, val.Value})
			return true
		}
		return false
	}
	if !walk(c) {
		return nil, validation("Invalid SearchConditionExpression: only equality comparisons of the vector index's HASH and INLINE_FILTER attributes, joined with AND, are supported")
	}
	if v.Hash != "" && !slices.ContainsFunc(terms, func(t term) bool { return t.name == v.Hash }) {
		return nil, validation("Invalid SearchConditionExpression: the vector index's HASH attribute %s must be given a value", v.Hash)
	}
	return terms, nil
}

func matches(item attr.Item, terms []term) bool {
	for _, t := range terms {
		if got, ok := item[t.name]; !ok || !attr.Equal(got, t.value) {
			return false
		}
	}
	return true
}

// searchTarget finds the table SearchVectors names, by name or ARN.
func (s *Service) searchTarget(ctx context.Context, name string) (table, error) {
	if strings.HasPrefix(name, "arn:") {
		return tableFromARN(ctx, s.db, name)
	}
	return lookup(ctx, s.db, name)
}

type searchRequest struct {
	index      vectorIndex
	vector     []float64
	terms      []term
	projection []attr.Path
}

// prepareSearch validates a SearchVectors request against the index.
func prepareSearch(t table, in *gen.SearchVectorsInput) (*searchRequest, error) {
	i := t.findVectorIndex(in.IndexName)
	if i < 0 {
		return nil, gen.NewResourceNotFoundExceptionError("Requested resource not found: Index: " + in.IndexName + " not found")
	}
	r := &searchRequest{index: t.vectors[i]}
	vector, ok := r.index.vectorOf(attr.Value{L: in.SearchVector}, true)
	switch {
	case int64(len(in.SearchVector)) != r.index.Dimensions:
		return nil, validation("One or more parameter values were invalid: SearchVector has %d dimensions, but vector index %s has %d", len(in.SearchVector), r.index.Name, r.index.Dimensions)
	case !ok:
		return nil, validation("One or more parameter values were invalid: SearchVector must hold only numbers that fit in a 32-bit float")
	}
	if _, ok := r.index.score(vector, vector); !ok {
		return nil, validation("One or more parameter values were invalid: A search vector for a COSINE vector index can't be all zeros")
	}
	r.vector = vector
	exprs, err := newExpressions(in.ExpressionAttributeNames, in.ExpressionAttributeValues, in.SearchConditionExpression != "" || in.ProjectionExpression != "")
	if err != nil {
		return nil, err
	}
	cond, err := exprs.condition("SearchConditionExpression", in.SearchConditionExpression)
	if err != nil {
		return nil, err
	}
	if r.projection, err = exprs.projection(in.ProjectionExpression); err != nil {
		return nil, err
	}
	if err := exprs.done(); err != nil {
		return nil, err
	}
	if r.terms, err = r.index.searchTerms(cond); err != nil {
		return nil, err
	}
	for _, p := range r.projection {
		if r.index.Projection != projectAll && !slices.Contains(r.index.projected(t), p[0].Name) {
			return nil, validation("One or more parameter values were invalid: ProjectionExpression can retrieve only attributes projected into vector index %s, not %s", r.index.Name, p[0].Name)
		}
	}
	return r, nil
}

// SearchVectors returns the items nearest a search vector, nearest first.
func (s *Service) SearchVectors(ctx context.Context, in *gen.SearchVectorsInput) (*gen.SearchVectorsOutput, error) {
	switch {
	case in.TopK == nil || *in.TopK < 1:
		return nil, validation("1 validation error detected: Value at 'topK' failed to satisfy constraint: Member must have value greater than or equal to 1")
	case len(in.SearchVector) == 0 || len(in.SearchVector) > maxVectorDimensions:
		return nil, validation("1 validation error detected: Value at 'searchVector' failed to satisfy constraint: Member must have length between 1 and 4096")
	}
	if err := checkCapacityMode(in.ReturnConsumedCapacity); err != nil {
		return nil, err
	}
	t, err := s.searchTarget(ctx, in.TableName)
	if err != nil {
		return nil, err
	}
	r, err := prepareSearch(t, in)
	if err != nil {
		return nil, err
	}
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT json_group_array(json(item)) FROM items WHERE table_id = ?`, t.rowID).Scan(&raw); err != nil {
		return nil, err
	}
	var items []attr.Item
	_ = json.Unmarshal([]byte(raw), &items) // SQLite produced this JSON from stored items.
	type result struct {
		item  attr.Item
		score float64
	}
	var found []result
	for _, item := range items {
		val, ok := item[r.index.Attribute]
		vector, ok := r.index.vectorOf(val, ok)
		if !ok || !matches(item, r.terms) {
			continue
		}
		if score, ok := r.index.score(r.vector, vector); ok {
			found = append(found, result{item, score})
		}
	}
	slices.SortStableFunc(found, func(a, b result) int {
		if r.index.Distance == distanceDot {
			return cmp.Compare(b.score, a.score) // Higher dot products are nearer.
		}
		return cmp.Compare(a.score, b.score)
	})
	out := &gen.SearchVectorsOutput{}
	for _, f := range found[:min(len(found), int(*in.TopK))] {
		item := r.index.project(t, f.item)
		if r.projection != nil {
			item = attr.Project(item, r.projection)
		}
		score := f.score
		out.SearchResults = append(out.SearchResults, gen.SearchResultItem{Item: item, Score: &score})
	}
	if in.ReturnConsumedCapacity == "TOTAL" || in.ReturnConsumedCapacity == "INDEXES" {
		bytes := float64(4 * len(r.vector))
		out.ConsumedCapacity = &gen.VectorCapacity{VectorSearchRequestBytes: &bytes}
	}
	return out, nil
}
