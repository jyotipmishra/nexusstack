package dynamodb

import (
	"math"
	"strconv"
	"strings"
	"testing"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/dynamodb/api"
)

const docsTable = `{"TableName":"docs","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
	"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST",
	"VectorIndexes":[{"IndexName":"byEmbedding","VectorAttribute":{"AttributeName":"embedding"},"Dimensions":2,"DistanceFunction":"COSINE",
		"Projection":{"ProjectionType":"KEYS_ONLY"},
		"SearchSchema":[{"AttributeName":"tenant","SearchSchemaElementType":"HASH"},{"AttributeName":"lang","SearchSchemaElementType":"INLINE_FILTER"}]}]}`

// docs makes a table with a vector index and documents in two tenants and languages, plus
// some items the index leaves out.
func (e *env) docs(t testing.TB) {
	t.Helper()
	if _, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, docsTable)); err != nil {
		t.Fatal(err)
	}
	for _, item := range []string{
		`{"pk":{"S":"a"},"tenant":{"S":"t1"},"lang":{"S":"en"},"title":{"S":"A"},"embedding":{"L":[{"N":"1"},{"N":"0"}]}}`,
		`{"pk":{"S":"b"},"tenant":{"S":"t1"},"lang":{"S":"en"},"title":{"S":"B"},"embedding":{"L":[{"N":"0.6"},{"N":"0.8"}]}}`,
		`{"pk":{"S":"c"},"tenant":{"S":"t1"},"lang":{"S":"fr"},"title":{"S":"C"},"embedding":{"L":[{"N":"0"},{"N":"2"}]}}`,
		`{"pk":{"S":"d"},"tenant":{"S":"t2"},"lang":{"S":"en"},"embedding":{"L":[{"N":"1"},{"N":"0"}]}}`,
		// Left out: the wrong dimensions, not numbers, no vector, and a zero vector COSINE can't score.
		`{"pk":{"S":"e"},"tenant":{"S":"t1"},"lang":{"S":"en"},"embedding":{"L":[{"N":"1"},{"N":"0"},{"N":"0"}]}}`,
		`{"pk":{"S":"f"},"tenant":{"S":"t1"},"lang":{"S":"en"},"embedding":{"L":[{"S":"1"},{"N":"0"}]}}`,
		`{"pk":{"S":"g"},"tenant":{"S":"t1"},"lang":{"S":"en"},"embedding":{"S":"none"}}`,
		`{"pk":{"S":"h"},"tenant":{"S":"t1"},"lang":{"S":"en"},"embedding":{"L":[{"N":"0"},{"N":"0"}]}}`,
		`{"pk":{"S":"i"},"tenant":{"S":"t1"},"lang":{"S":"en"}}`,
	} {
		e.put(t, "docs", item)
	}
}

func (e *env) search(t testing.TB, in string) (*gen.SearchVectorsOutput, error) {
	t.Helper()
	return e.s.SearchVectors(e.ctx, decode[gen.SearchVectorsInput](t, in))
}

// keysOf returns the pk of each result, with its score rounded to 3 places.
func keysOf(t testing.TB, out *gen.SearchVectorsOutput) []string {
	t.Helper()
	var keys []string
	for _, r := range out.SearchResults {
		score := math.Round(*r.Score*1000)/1000 + 0 // + 0 turns -0 into 0.
		keys = append(keys, *r.Item["pk"].S+"="+strconv.FormatFloat(score, 'f', -1, 64))
	}
	return keys
}

func TestVectorSearchFindsTheNearestItems(t *testing.T) {
	e := newEnv(t)
	e.docs(t)
	search := func(in string) *gen.SearchVectorsOutput {
		t.Helper()
		out, err := e.search(t, in)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	t1 := `"ExpressionAttributeValues":{":t":{"S":"t1"},":l":{"S":"en"}}`
	out := search(`{"TableName":"docs","IndexName":"byEmbedding","SearchVector":[{"N":"1"},{"N":"0"}],"TopK":2,
		"SearchConditionExpression":"tenant = :t AND lang = :l",` + t1 + `,"ReturnConsumedCapacity":"TOTAL"}`)
	if got := strings.Join(keysOf(t, out), " "); got != "a=0 b=0.4" {
		t.Fatalf("results = %s", got)
	}
	// A KEYS_ONLY index holds the keys, the vector and the search schema attributes.
	if got := encode(t, out.SearchResults[0].Item); got != `{"embedding":{"L":[{"N":"1"},{"N":"0"}]},"lang":{"S":"en"},"pk":{"S":"a"},"tenant":{"S":"t1"}}` {
		t.Fatalf("item = %s", got)
	}
	if *out.ConsumedCapacity.VectorSearchRequestBytes != 8 {
		t.Fatalf("consumed = %v", *out.ConsumedCapacity.VectorSearchRequestBytes)
	}
	// Inline filters are optional; the HASH value can come first in the comparison.
	out = search(`{"TableName":"arn:aws:dynamodb:us-east-1:111:table/docs","IndexName":"byEmbedding","SearchVector":[{"N":"0"},{"N":"2"}],"TopK":10,
		"SearchConditionExpression":":t = tenant","ExpressionAttributeValues":{":t":{"S":"t1"}},"ProjectionExpression":"pk, #l","ExpressionAttributeNames":{"#l":"lang"}}`)
	if got := strings.Join(keysOf(t, out), " "); got != "c=0 b=0.2 a=1" {
		t.Fatalf("results = %s", got)
	}
	if got := encode(t, out.SearchResults[0].Item); got != `{"lang":{"S":"fr"},"pk":{"S":"c"}}` || out.ConsumedCapacity != nil {
		t.Fatalf("projected item = %s, consumed = %v", got, out.ConsumedCapacity)
	}
	out = search(`{"TableName":"docs","IndexName":"byEmbedding","SearchVector":[{"N":"1"},{"N":"0"}],"TopK":5,
		"SearchConditionExpression":"tenant = :t","ExpressionAttributeValues":{":t":{"S":"t3"}}}`)
	if out.SearchResults != nil {
		t.Fatalf("results for a tenant with no documents = %s", encode(t, out))
	}

	d := e.describeTable(t, "docs").VectorIndexes
	if len(d) != 1 || encode(t, d[0]) != `{"Backfilling":false,"Dimensions":2,"DistanceFunction":"COSINE","IndexArn":"arn:aws:dynamodb:us-east-1:111:table/docs/index/byEmbedding",`+
		`"IndexName":"byEmbedding","IndexSizeBytes":0,"IndexStatus":"ACTIVE","ItemCount":0,"Projection":{"ProjectionType":"KEYS_ONLY"},`+
		`"SearchSchema":[{"AttributeName":"tenant","SearchSchemaElementType":"HASH"},{"AttributeName":"lang","SearchSchemaElementType":"INLINE_FILTER"}],"VectorAttribute":{"AttributeName":"embedding"}}` {
		t.Fatalf("DescribeTable vector indexes = %s", encode(t, d))
	}
}

const placesTable = `{"TableName":"places","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],
	"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"BillingMode":"PAY_PER_REQUEST",
	"VectorIndexes":[
		{"IndexName":"byDistance","VectorAttribute":{"AttributeName":"at"},"Dimensions":2,"DistanceFunction":"EUCLIDEAN","Projection":{"ProjectionType":"ALL"}},
		{"IndexName":"byDot","VectorAttribute":{"AttributeName":"at"},"Dimensions":2,"DistanceFunction":"DOT_PRODUCT",
			"Projection":{"ProjectionType":"INCLUDE","NonKeyAttributes":["name"]}}]}`

func TestVectorSearchDistanceFunctions(t *testing.T) {
	e := newEnv(t)
	if _, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, placesTable)); err != nil {
		t.Fatal(err)
	}
	e.put(t, "places", `{"pk":{"S":"p1"},"name":{"S":"one"},"other":{"S":"x"},"at":{"L":[{"N":"1"},{"N":"1"}]}}`)
	e.put(t, "places", `{"pk":{"S":"p2"},"name":{"S":"two"},"at":{"L":[{"N":"3"},{"N":"0"}]}}`)
	e.put(t, "places", `{"pk":{"S":"p3"},"name":{"S":"three"},"at":{"L":[{"N":"-1"},{"N":"-1"}]}}`)
	// A tie keeps the table's order.
	e.put(t, "places", `{"pk":{"S":"p4"},"name":{"S":"four"},"at":{"L":[{"N":"1"},{"N":"-1"}]}}`)
	for index, want := range map[string]string{
		"byDistance": "p1=1 p4=1 p2=2 p3=2.236",
		"byDot":      "p2=3 p1=1 p4=1 p3=-1",
	} {
		out, err := e.search(t, `{"TableName":"places","IndexName":"`+index+`","SearchVector":[{"N":"1"},{"N":"0"}],"TopK":4,"ReturnConsumedCapacity":"INDEXES"}`)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(keysOf(t, out), " "); got != want {
			t.Errorf("%s: results = %s, want %s", index, got, want)
		}
		item := encode(t, out.SearchResults[0].Item)
		if index == "byDistance" && !strings.Contains(item, `"other"`) || index == "byDot" && item != `{"at":{"L":[{"N":"3"},{"N":"0"}]},"name":{"S":"two"},"pk":{"S":"p2"}}` {
			t.Errorf("%s: item = %s", index, item)
		}
	}
	// An ALL index can return any attribute.
	out, err := e.search(t, `{"TableName":"places","IndexName":"byDistance","SearchVector":[{"N":"1"},{"N":"1"}],"TopK":1,"ProjectionExpression":"other"}`)
	if err != nil || encode(t, out.SearchResults[0].Item) != `{"other":{"S":"x"}}` {
		t.Fatalf("SearchVectors = %v, %v", out, err)
	}
}

func TestVectorIndexesCanBeAddedAndRemoved(t *testing.T) {
	e := newEnv(t)
	e.docs(t)
	update := func(in string) error {
		t.Helper()
		_, err := e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"docs","VectorIndexUpdates":[`+in+`]}`))
		return err
	}
	if err := update(`{"Create":{"IndexName":"plain","VectorAttribute":{"AttributeName":"embedding"},"Dimensions":2,"DistanceFunction":"EUCLIDEAN","Projection":{"ProjectionType":"KEYS_ONLY"}}}`); err != nil {
		t.Fatal(err)
	}
	// The new index covers the existing items at once, and has no search schema.
	out, err := e.search(t, `{"TableName":"docs","IndexName":"plain","SearchVector":[{"N":"1"},{"N":"0"}],"TopK":2}`)
	if err != nil || strings.Join(keysOf(t, out), " ") != "a=0 d=0" {
		t.Fatalf("SearchVectors = %v, %v", out, err)
	}
	if err := update(`{"Delete":{"IndexName":"plain"}}`); err != nil {
		t.Fatal(err)
	}
	_, err = e.search(t, `{"TableName":"docs","IndexName":"plain","SearchVector":[{"N":"1"},{"N":"0"}],"TopK":2}`)
	wantError(t, err, "ResourceNotFoundException", "Index: plain not found")
	create := func(name, attribute, dims string) string {
		return `{"Create":{"IndexName":"` + name + `","VectorAttribute":{"AttributeName":"` + attribute + `"},"Dimensions":` + dims + `,"DistanceFunction":"COSINE","Projection":{"ProjectionType":"ALL"}}}`
	}
	for _, tc := range []struct{ in, typ, want string }{
		{create("one", "v", "2") + "," + create("two", "v", "2"), "LimitExceededException", "Only 1 vector index"},
		{`{}`, validationError, "exactly one of Create and Delete"},
		{`{"Delete":{"IndexName":"nope"}}`, "ResourceNotFoundException", "Index: nope not found"},
		{create("byEmbedding", "v", "2"), validationError, "Duplicate index name: byEmbedding"},
		{create("other", "embedding", "3"), validationError, "use attribute embedding with different dimensions"},
		{create("x", "v", "2"), validationError, "indexName"},
	} {
		wantError(t, update(tc.in), tc.typ, tc.want)
	}
	// A global secondary index can't take a vector index's name either.
	_, err = e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"docs","AttributeDefinitions":[{"AttributeName":"tenant","AttributeType":"S"}],
		"GlobalSecondaryIndexUpdates":[{"Create":{"IndexName":"byEmbedding","KeySchema":[{"AttributeName":"tenant","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}}]}`))
	wantError(t, err, validationError, "Duplicate index name: byEmbedding")
	// The first vector index can be deleted too.
	if err := update(`{"Delete":{"IndexName":"byEmbedding"}}`); err != nil {
		t.Fatal(err)
	}
	if d := e.describeTable(t, "docs"); d.VectorIndexes != nil {
		t.Fatalf("vector indexes after deleting both = %s", encode(t, d.VectorIndexes))
	}
}

func TestVectorIndexValidation(t *testing.T) {
	e := newEnv(t)
	index := func(fields string) string {
		return `{"TableName":"vecs","AttributeDefinitions":[{"AttributeName":"pk","AttributeType":"S"}],"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],
			"BillingMode":"PAY_PER_REQUEST","VectorIndexes":[{"IndexName":"byV",` + fields + `}]}`
	}
	good := `"VectorAttribute":{"AttributeName":"v"},"Dimensions":2,"DistanceFunction":"COSINE","Projection":{"ProjectionType":"ALL"}`
	for _, tc := range []struct{ in, want string }{
		{`"Dimensions":2,"DistanceFunction":"COSINE","Projection":{"ProjectionType":"ALL"}`, "VectorAttribute must be specified"},
		{`"VectorAttribute":{"AttributeName":""},"Dimensions":2,"DistanceFunction":"COSINE","Projection":{"ProjectionType":"ALL"}`, "VectorAttribute must be specified"},
		{`"VectorAttribute":{"AttributeName":"v"},"DistanceFunction":"COSINE","Projection":{"ProjectionType":"ALL"}`, "between 1 and 4096"},
		{`"VectorAttribute":{"AttributeName":"v"},"Dimensions":4097,"DistanceFunction":"COSINE","Projection":{"ProjectionType":"ALL"}`, "between 1 and 4096"},
		{`"VectorAttribute":{"AttributeName":"v"},"Dimensions":2,"DistanceFunction":"MANHATTAN","Projection":{"ProjectionType":"ALL"}`, "distanceFunction"},
		{`"VectorAttribute":{"AttributeName":"v"},"Dimensions":2,"DistanceFunction":"COSINE"`, "Projection must be specified"},
		{good + `,"SearchSchema":[{"AttributeName":"a","SearchSchemaElementType":"RANGE"}]`, "searchSchemaElementType"},
		{good + `,"SearchSchema":[{"AttributeName":"v","SearchSchemaElementType":"HASH"}]`, "Attribute 'v' can be used only once"},
		{good + `,"SearchSchema":[{"AttributeName":"","SearchSchemaElementType":"INLINE_FILTER"}]`, "Attribute '' can be used only once"},
		{good + `,"SearchSchema":[{"AttributeName":"a","SearchSchemaElementType":"HASH"},{"AttributeName":"b","SearchSchemaElementType":"HASH"}]`, "only one HASH"},
	} {
		_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, index(tc.in)))
		wantError(t, err, validationError, tc.want)
	}
	_, err := e.s.CreateTable(e.ctx, decode[gen.CreateTableInput](t, strings.Replace(index(good), `"VectorIndexes":[{`, `"VectorIndexes":[{"IndexName":"byV",`+good+`},{`, 1)))
	wantError(t, err, validationError, "Duplicate index name: byV")
}

func TestSearchVectorsValidation(t *testing.T) {
	e := newEnv(t)
	e.docs(t)
	base := `"TableName":"docs","IndexName":"byEmbedding","TopK":1`
	t1 := `"SearchConditionExpression":"tenant = :t","ExpressionAttributeValues":{":t":{"S":"t1"}}`
	vector := `"SearchVector":[{"N":"1"},{"N":"0"}]`
	for _, tc := range []struct{ in, typ, want string }{
		{`"TableName":"docs","IndexName":"byEmbedding",` + vector, validationError, "topK"},
		{base + `,"SearchVector":[]`, validationError, "searchVector"},
		{base + `,` + vector + `,"ReturnConsumedCapacity":"SOME"`, validationError, "returnConsumedCapacity"},
		{`"TableName":"missing","IndexName":"byEmbedding","TopK":1,` + vector, "ResourceNotFoundException", "not found"},
		{`"TableName":"docs","IndexName":"nope","TopK":1,` + vector, "ResourceNotFoundException", "Index: nope not found"},
		{base + `,"SearchVector":[{"N":"1"}]`, validationError, "SearchVector has 1 dimensions, but vector index byEmbedding has 2"},
		{base + `,"SearchVector":[{"N":"1"},{"S":"0"}]`, validationError, "32-bit float"},
		{base + `,"SearchVector":[{"N":"1"},{"N":"1e100"}]`, validationError, "32-bit float"},
		{base + `,"SearchVector":[{"N":"0"},{"N":"0"}]`, validationError, "can't be all zeros"},
		{base + `,` + vector + `,"ExpressionAttributeNames":{"#t":"tenant"}`, validationError, "ExpressionAttributeNames can only be specified"},
		{base + `,` + vector + `,"SearchConditionExpression":"tenant ="`, validationError, "SearchConditionExpression"},
		{base + `,` + vector + `,` + t1 + `,"ProjectionExpression":"pk,"`, validationError, "ProjectionExpression"},
		{base + `,` + vector + `,"SearchConditionExpression":"tenant = :t","ExpressionAttributeValues":{":t":{"S":"t1"},":u":{"S":"x"}}`, validationError, ":u"},
		{base + `,` + vector, validationError, "HASH attribute tenant must be given a value"},
		{base + `,` + vector + `,"SearchConditionExpression":"lang = :t","ExpressionAttributeValues":{":t":{"S":"en"}}`, validationError, "HASH attribute tenant"},
		{base + `,` + vector + `,"SearchConditionExpression":"tenant = :t OR lang = :t","ExpressionAttributeValues":{":t":{"S":"t1"}}`, validationError, "only equality comparisons"},
		{base + `,` + vector + `,"SearchConditionExpression":"tenant < :t","ExpressionAttributeValues":{":t":{"S":"t1"}}`, validationError, "only equality comparisons"},
		{base + `,` + vector + `,"SearchConditionExpression":"tenant = lang"`, validationError, "only equality comparisons"},
		{base + `,` + vector + `,"SearchConditionExpression":"tenant.x = :t","ExpressionAttributeValues":{":t":{"S":"t1"}}`, validationError, "only equality comparisons"},
		{base + `,` + vector + `,"SearchConditionExpression":"title = :t","ExpressionAttributeValues":{":t":{"S":"t1"}}`, validationError, "only equality comparisons"},
		{base + `,` + vector + `,` + t1 + `,"ProjectionExpression":"title"`, validationError, "projected into vector index byEmbedding, not title"},
	} {
		_, err := e.s.SearchVectors(e.ctx, decode[gen.SearchVectorsInput](t, `{`+tc.in+`}`))
		wantError(t, err, tc.typ, tc.want)
	}
	e.sabotage(t, `ALTER TABLE items RENAME TO old_items`)
	if _, err := e.search(t, `{`+base+`,`+vector+`,`+t1+`}`); err == nil {
		t.Error("SearchVectors with no items table: no error")
	}
}

func TestVectorIndexesFollowReplicasAndBackups(t *testing.T) {
	e := newEnv(t)
	e.docs(t)
	west := e.in("us-west-2")
	if _, err := e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"docs","ReplicaUpdates":[{"Create":{"RegionName":"us-west-2"}}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.UpdateTable(e.ctx, decode[gen.UpdateTableInput](t, `{"TableName":"docs","VectorIndexUpdates":[{"Create":{"IndexName":"plain","VectorAttribute":{"AttributeName":"embedding"},
		"Dimensions":2,"DistanceFunction":"EUCLIDEAN","Projection":{"ProjectionType":"KEYS_ONLY"}}}]}`)); err != nil {
		t.Fatal(err)
	}
	out, err := west.search(t, `{"TableName":"docs","IndexName":"plain","SearchVector":[{"N":"0"},{"N":"2"}],"TopK":1}`)
	if err != nil || strings.Join(keysOf(t, out), " ") != "c=0" {
		t.Fatalf("replica SearchVectors = %v, %v", out, err)
	}

	b := e.backup(t, "docs", "snap")
	desc, err := e.s.DescribeBackup(e.ctx, &gen.DescribeBackupInput{BackupArn: b.BackupArn})
	if err != nil || len(desc.BackupDescription.SourceTableFeatureDetails.VectorIndexes) != 2 {
		t.Fatalf("DescribeBackup = %s, %v", encode(t, desc), err)
	}
	restore := func(target, extra string) (*gen.RestoreTableFromBackupOutput, error) {
		return e.s.RestoreTableFromBackup(e.ctx, decode[gen.RestoreTableFromBackupInput](t, `{"TargetTableName":"`+target+`","BackupArn":"`+b.BackupArn+`"`+extra+`}`))
	}
	if r, err := restore("copy", ""); err != nil || len(r.TableDescription.VectorIndexes) != 2 {
		t.Fatalf("restore = %v, %v", r, err)
	}
	if r, err := restore("bare", `,"VectorIndexOverride":[]`); err != nil || r.TableDescription.VectorIndexes != nil {
		t.Fatalf("restore without vector indexes = %v, %v", r, err)
	}
	_, err = restore("bad", `,"VectorIndexOverride":[{"IndexName":"v"}]`)
	wantError(t, err, validationError, "indexName")
	_, err = restore("clash", `,"GlobalSecondaryIndexOverride":[{"IndexName":"plain","KeySchema":[{"AttributeName":"pk","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}}]`)
	wantError(t, err, validationError, "Duplicate index name: plain")
}
