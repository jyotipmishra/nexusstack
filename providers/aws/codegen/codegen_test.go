package codegen

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGeneratedCodeIsUpToDate fails if someone edits generated code by hand or changes
// the generator without regenerating.
func TestGeneratedCodeIsUpToDate(t *testing.T) {
	models, _ := filepath.Glob("../services/*/model.json") // The pattern is always valid.
	if len(models) < 3 {
		t.Fatalf("found only %d service models", len(models))
	}
	for _, model := range models {
		dir := filepath.Dir(model)
		files, err := Generate(mustRead(t, model), "api")
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range files {
			got, err := os.ReadFile(filepath.Join(dir, "api", name))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s/api/%s is stale: run make generate", dir, name)
			}
		}
	}
	files, err := Generate(mustRead(t, "../services/sqs/model.json"), "api")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(Render(files), []byte("--- ops_gen.go")) {
		t.Fatal("Render left out a file")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const service = `"a.b#S":{"type":"service","operations":[%OPS%],"traits":{"aws.protocols#awsJson1_0":{},"aws.auth#sigv4":{"name":"s"}}}`

func modelWith(ops, shapes string) []byte {
	body := strings.ReplaceAll(service, "%OPS%", ops)
	if shapes != "" {
		body += "," + shapes
	}
	return []byte(`{"shapes":{` + body + `}}`)
}

func TestGenerateErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		model, pkg, want string
	}{
		"not json":          {"{", "p", "parse model"},
		"no service":        {`{"shapes":{}}`, "p", "no service"},
		"two services":      {`{"shapes":{"a#A":{"type":"service"},"a#B":{"type":"service"}}}`, "p", "more than one"},
		"wrong protocol":    {`{"shapes":{"a#A":{"type":"service"}}}`, "p", "awsJson1_0"},
		"missing operation": {string(modelWith(`{"target":"a.b#Nope"}`, "")), "p", "isn't defined"},
		"not an operation":  {string(modelWith(`{"target":"a.b#T"}`, `"a.b#T":{"type":"string"}`)), "p", "isn't defined"},
		"unknown target":    {string(modelWith("", `"a.b#T":{"type":"structure","members":{"x":{"target":"a.b#Gone"}}}`)), "p", "isn't defined"},
		"unknown kind":      {string(modelWith("", `"a.b#U":{"type":"bigDecimal"},"a.b#T":{"type":"structure","members":{"x":{"target":"a.b#U"}}}`)), "p", "unsupported type"},
		"bad list":          {string(modelWith("", `"a.b#L":{"type":"list","member":{"target":"a.b#Gone"}},"a.b#T":{"type":"structure","members":{"x":{"target":"a.b#L"}}}`)), "p", "isn't defined"},
		"bad map":           {string(modelWith("", `"a.b#M":{"type":"map","value":{"target":"a.b#Gone"}},"a.b#T":{"type":"structure","members":{"x":{"target":"a.b#M"}}}`)), "p", "isn't defined"},
		"bad signing trait": {`{"shapes":{"a#A":{"type":"service","traits":{"aws.protocols#awsJson1_0":{}}}}}`, "p", "signing name"},
		"bad query error":   {string(modelWith("", `"a.b#E":{"type":"structure","traits":{"smithy.api#error":"client","aws.protocols#awsQueryError":"nope"}}`)), "p", "awsQueryError"},
		"bad http error":    {string(modelWith("", `"a.b#E":{"type":"structure","traits":{"smithy.api#error":"client","smithy.api#httpError":"nope"}}`)), "p", "httpError"},
		"bad package":       {string(modelWith("", "")), "1bad", "format"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Generate([]byte(tc.model), tc.pkg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// allKinds exercises every shape type, a recursive structure, optional and required
// members, and error defaults, then checks the output compiles as Go through format.
const allKinds = `
"a.b#Op":{"type":"operation","input":{"target":"a.b#In"},"output":{"target":"smithy.api#Unit"}},
"a.b#Op2":{"type":"operation","input":{"target":"a.b#In"},"output":{"target":"a.b#Out"}},
"a.b#Str":{"type":"string"},
"a.b#En":{"type":"enum"},
"a.b#Int":{"type":"integer"},
"a.b#Lng":{"type":"long"},
"a.b#Bool":{"type":"boolean"},
"a.b#Blb":{"type":"blob"},
"a.b#Dbl":{"type":"double"},
"a.b#Flt":{"type":"float"},
"a.b#When":{"type":"timestamp"},
"a.b#Times":{"type":"list","member":{"target":"a.b#When"}},
"a.b#Value":{"type":"union","members":{"s":{"target":"a.b#Str"},"e":{"target":"a.b#En"},"n":{"target":"a.b#Int"},"l":{"target":"a.b#Values"},"m":{"target":"a.b#ValueMap"}}},
"a.b#Values":{"type":"list","member":{"target":"a.b#Value"}},
"a.b#ValueMap":{"type":"map","key":{"target":"a.b#Str"},"value":{"target":"a.b#Value"}},
"a.b#LI":{"type":"list","member":{"target":"a.b#Int"}},
"a.b#LL":{"type":"list","member":{"target":"a.b#Lng"}},
"a.b#LB":{"type":"list","member":{"target":"a.b#Bool"}},
"a.b#LS":{"type":"list","member":{"target":"a.b#Node"}},
"a.b#M":{"type":"map","key":{"target":"a.b#Str"},"value":{"target":"a.b#En"}},
"a.b#Node":{"type":"structure","members":{"next":{"target":"a.b#Node"},"v":{"target":"a.b#Str"}}},
"a.b#Out":{"type":"structure","members":{"n":{"target":"a.b#Node"}}},
"a.b#In":{"type":"structure","members":{
  "s":{"target":"a.b#Str","traits":{"smithy.api#required":{}}},
  "e":{"target":"a.b#En","traits":{"smithy.api#required":{}}},
  "l":{"target":"a.b#LI","traits":{"smithy.api#required":{}}},
  "i":{"target":"a.b#Int"},"lo":{"target":"a.b#Lng"},"b":{"target":"a.b#Bool"},"bl":{"target":"a.b#Blb"},
  "ll":{"target":"a.b#LL"},"lb":{"target":"a.b#LB"},"ls":{"target":"a.b#LS"},"m":{"target":"a.b#M"},"n":{"target":"a.b#Node"},
  "d":{"target":"a.b#Dbl"},"f":{"target":"a.b#Flt"},"w":{"target":"a.b#When"},"ws":{"target":"a.b#Times"},"v":{"target":"a.b#Value"}
}},
"a.b#ClientErr":{"type":"structure","members":{"message":{"target":"a.b#Str"}},"traits":{"smithy.api#error":"client"}},
"a.b#ServerErr":{"type":"structure","traits":{"smithy.api#error":"server"}},
"a.b#Coded":{"type":"structure","traits":{"smithy.api#error":"client","smithy.api#httpError":404,"aws.protocols#awsQueryError":{"code":"C.D","httpResponseCode":400}}}
`

func TestGenerateHandlesEveryKind(t *testing.T) {
	files, err := Generate(modelWith(`{"target":"a.b#Op"},{"target":"a.b#Op2"}`, allKinds), "p")
	if err != nil {
		t.Fatal(err)
	}
	ops := string(files["ops_gen.go"])
	// Collapsing whitespace undoes gofmt's column alignment, so field checks read naturally.
	typ := strings.Join(strings.Fields(string(files["types_gen.go"])), " ")
	tests := string(files["gen_gen_test.go"])
	for _, want := range []string{
		"Op(context.Context, *In) (*Unit, error)",
		"Op2(context.Context, *In) (*Out, error)",
		`v.S == ""`, `v.E == ""`, "v.L == nil",
		`Type: "a.b#ClientErr", QueryCode: "", Status: 400`,
		`Type: "a.b#ServerErr", QueryCode: "", Status: 500`,
		`Type: "a.b#Coded", QueryCode: "C.D", Status: 404`,
	} {
		if !strings.Contains(ops, want) {
			t.Errorf("ops_gen.go is missing %q", want)
		}
	}
	for _, want := range []string{
		"[]int32", "[]int64", "[]bool", "[]Node", "map[string]string", "*Node", "*int32", "*int64", "*bool", "[]byte",
		"S string `json:\"s\"`", "E string `json:\"e\"`", "L []int32 `json:\"l,omitzero\"`",
		"*float64", "*float32", "*awsjson.Time", "[]awsjson.Time", `"github.com/jyotipmishra/nexusstack/providers/aws/protocols/awsjson"`,
		// A union's members are told apart by presence, so its strings are pointers and empty values survive.
		"S *string `json:\"s,omitzero\"`", "E *string `json:\"e,omitzero\"`", "L []Value `json:\"l,omitzero\"`", "M map[string]Value `json:\"m,omitzero\"`",
	} {
		if !strings.Contains(typ, want) {
			t.Errorf("types_gen.go is missing %q", want)
		}
	}
	for _, want := range []string{
		`[]int32{int32(1)}`, `[]int64{int64(1)}`, `[]bool{true}`, `ptr(int32(1))`, `ptr(int64(1))`, `ptr(true)`, `[]byte("x")`, `map[string]string{"k": "x"}`,
		`ptr(float64(1.5))`, `ptr(float32(1.5))`, `ptr(awsjson.Time{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})`,
		`[]awsjson.Time{awsjson.Time{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}`, `S: ptr("x")`, `E: ptr("x")`,
	} {
		if !strings.Contains(tests, want) {
			t.Errorf("gen_gen_test.go is missing %q", want)
		}
	}
	if strings.Contains(tests, "Next:") || strings.Contains(tests, "L: []Value") || strings.Contains(tests, "M: map[string]Value") {
		t.Error("a recursive member was expanded")
	}
}

const queryService = `"a.b#Q":{"type":"service","version":"2020-01-01","operations":[%OPS%],"traits":{"aws.protocols#awsQuery":{},"aws.auth#sigv4":{"name":"q"},"smithy.api#xmlNamespace":{"uri":"https://q.test/doc/"}}}`

func queryModel(ops, shapes string) []byte {
	body := strings.ReplaceAll(queryService, "%OPS%", ops)
	if shapes != "" {
		body += "," + shapes
	}
	return []byte(`{"shapes":{` + body + `}}`)
}

// TestQueryProtocolWireNames covers the tags awsQuery needs: renamed members, wrapped lists with
// custom item names, flattened lists, and timestamps.
func TestQueryProtocolWireNames(t *testing.T) {
	files, err := Generate(queryModel(`{"target":"a.b#Op"}`, `
"a.b#Op":{"type":"operation","input":{"target":"a.b#In"},"output":{"target":"smithy.api#Unit"}},
"a.b#Str":{"type":"string"},
"a.b#When":{"type":"timestamp"},
"a.b#Times":{"type":"list","member":{"target":"a.b#When"}},
"a.b#Named":{"type":"list","member":{"target":"a.b#Str","traits":{"smithy.api#xmlName":"Item"}}},
"a.b#Bytes":{"type":"blob"},
"a.b#Counts":{"type":"map","key":{"target":"a.b#Str"},"value":{"target":"a.b#Num"}},
"a.b#Num":{"type":"integer"},
"a.b#Either":{"type":"union","members":{"name":{"target":"a.b#Str"},"count":{"target":"a.b#Num"}}},
"a.b#In":{"type":"structure","members":{
  "renamed":{"target":"a.b#Str","traits":{"smithy.api#xmlName":"Renamed"}},
  "emptyName":{"target":"a.b#Str","traits":{"smithy.api#xmlName":""}},
  "items":{"target":"a.b#Named"},
  "flat":{"target":"a.b#Named","traits":{"smithy.api#xmlFlattened":{}}},
  "times":{"target":"a.b#Times"},
  "when":{"target":"a.b#When","traits":{"smithy.api#required":{}}},
  "bytes":{"target":"a.b#Bytes"},
  "counts":{"target":"a.b#Counts"},
  "either":{"target":"a.b#Either"}
}}`), "q")
	if err != nil {
		t.Fatal(err)
	}
	types := string(files["types_gen.go"])
	for _, want := range []string{
		`query:"Renamed" xml:"Renamed,omitempty"`,
		`query:"emptyName" xml:"emptyName,omitempty"`,
		`query:"items,list=Item" xml:"items>Item,omitempty"`,
		`query:"flat,flat" xml:"flat,omitempty"`,
		"[]time.Time",
		"*time.Time",
		`"time"`,
		"awsquery.Blob",
		"awsquery.Map[int32]",
		"type Either struct",
	} {
		if !strings.Contains(types, want) {
			t.Errorf("types_gen.go is missing %q", want)
		}
	}
	ops := string(files["ops_gen.go"])
	for _, want := range []string{`Version      = "2020-01-01"`, `XMLNamespace = "https://q.test/doc/"`, "awsquery.Op(h.Op)", "v.When == nil"} {
		if !strings.Contains(ops, want) {
			t.Errorf("ops_gen.go is missing %q", want)
		}
	}
	tests := string(files["gen_gen_test.go"])
	for _, want := range []string{"TestStructuresRoundTripThroughQueryAndXML", "[]time.Time{time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}", "awsquery.Encode(body)", `awsquery.Blob("x")`, `awsquery.Map[int32]{"k": int32(1)}`} {
		if !strings.Contains(tests, want) {
			t.Errorf("gen_gen_test.go is missing %q", want)
		}
	}
}

// TestUnsupportedShapesFailClearly checks that the generator refuses shapes a protocol can't
// encode correctly yet, rather than generating code that would be wrong on the wire.
func TestUnsupportedShapesFailClearly(t *testing.T) {
	for name, tc := range map[string]struct {
		model []byte
		want  string
	}{
		"query double":   {queryModel("", `"a.b#D":{"type":"double"},"a.b#T":{"type":"structure","members":{"x":{"target":"a.b#D"}}}`), "doubles are only supported for JSON protocols"},
		"no namespace":   {[]byte(`{"shapes":{"a.b#Q":{"type":"service","traits":{"aws.protocols#awsQuery":{},"aws.auth#sigv4":{"name":"q"}}}}}`), "XML namespace"},
		"no protocol":    {[]byte(`{"shapes":{"a.b#Q":{"type":"service"}}}`), "awsJson1_0, awsQuery and restXml"},
		"rest namespace": {[]byte(`{"shapes":{"a.b#R":{"type":"service","traits":{"aws.protocols#restXml":{},"aws.auth#sigv4":{"name":"r"}}}}}`), "XML namespace"},
		"rest body map": {restModel(`"a.b#Op":{"type":"operation","input":{"target":"a.b#In"},"output":{"target":"smithy.api#Unit"},"traits":{"smithy.api#http":{"method":"GET","uri":"/"}}},
"a.b#S":{"type":"string"},"a.b#M":{"type":"map","key":{"target":"a.b#S"},"value":{"target":"a.b#S"}},
"a.b#In":{"type":"structure","members":{"m":{"target":"a.b#M"}}}`), "maps are only supported as prefixed headers"},
		"rest prefix": {restModel(`"a.b#Op":{"type":"operation","input":{"target":"a.b#In"},"output":{"target":"smithy.api#Unit"},"traits":{"smithy.api#http":{"method":"GET","uri":"/"}}},
"a.b#S":{"type":"string"},
"a.b#In":{"type":"structure","members":{"t":{"target":"a.b#S","traits":{"smithy.api#xmlAttribute":{},"smithy.api#xmlName":"zz:type"}}}}`), `unknown XML prefix "zz"`},
		"rest prefixed number": {restModel(`"a.b#Op":{"type":"operation","input":{"target":"a.b#In"},"output":{"target":"smithy.api#Unit"},"traits":{"smithy.api#http":{"method":"GET","uri":"/"}}},
"a.b#N":{"type":"integer"},
"a.b#In":{"type":"structure","members":{"t":{"target":"a.b#N","traits":{"smithy.api#xmlAttribute":{},"smithy.api#xmlName":"xsi:type"}}}}`), "prefixed XML attribute t must be a string"},
		"rest no http": {restModel(`"a.b#Op":{"type":"operation","input":{"target":"a.b#In"},"output":{"target":"smithy.api#Unit"}},
"a.b#In":{"type":"structure","members":{}}`), "http trait"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Generate(tc.model, "p"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

const restService = `"a.b#R":{"type":"service","operations":[{"target":"a.b#Op"}],"traits":{"aws.protocols#restXml":{},"aws.auth#sigv4":{"name":"r"},"smithy.api#xmlNamespace":{"uri":"https://r.test/doc/"}}}`

func restModel(shapes string) []byte {
	return []byte(`{"shapes":{` + restService + "," + shapes + `}}`)
}

// TestRestXMLBindings covers what REST-XML needs from the model: routes from the http trait,
// members bound to the path, query, headers and payload, timestamp formats, and XML names.
func TestRestXMLBindings(t *testing.T) {
	model := []byte(`{"shapes":{"a.b#R":{"type":"service","operations":[{"target":"a.b#Get"},{"target":"a.b#Put"},{"target":"a.b#Where"}],
"traits":{"aws.protocols#restXml":{},"aws.auth#sigv4":{"name":"r"},"smithy.api#xmlNamespace":{"uri":"https://r.test/doc/"}}},
"a.b#Get":{"type":"operation","input":{"target":"a.b#GetIn"},"output":{"target":"a.b#GetOut"},"traits":{"smithy.api#http":{"method":"GET","uri":"/{Bucket}/{Key+}?x-id=Get"}}},
"a.b#Put":{"type":"operation","input":{"target":"a.b#PutIn"},"output":{"target":"smithy.api#Unit"},"traits":{"smithy.api#http":{"method":"PUT","uri":"/{Bucket}?tagging&list-type=2","code":204}}},
"a.b#Where":{"type":"operation","input":{"target":"a.b#WhereIn"},"output":{"target":"a.b#WhereOut"},"traits":{"smithy.api#http":{"method":"GET","uri":"/{Bucket}?location"},"aws.customizations#s3UnwrappedXmlOutput":{}}},
"a.b#S":{"type":"string"},
"a.b#N":{"type":"integer"},
"a.b#When":{"type":"timestamp"},
"a.b#Dated":{"type":"timestamp","traits":{"smithy.api#timestampFormat":"date-time"}},
"a.b#Stream":{"type":"blob","traits":{"smithy.api#streaming":{}}},
"a.b#Raw":{"type":"blob"},
"a.b#Meta":{"type":"map","key":{"target":"a.b#S"},"value":{"target":"a.b#S"}},
"a.b#Names":{"type":"list","member":{"target":"a.b#S","traits":{"smithy.api#xmlName":"Name"}}},
"a.b#Tags":{"type":"structure","members":{"names":{"target":"a.b#Names"},"flat":{"target":"a.b#Names","traits":{"smithy.api#xmlFlattened":{}}},
  "who":{"target":"a.b#S","traits":{"smithy.api#required":{}}},"kind":{"target":"a.b#S","traits":{"smithy.api#xmlAttribute":{},"smithy.api#xmlName":"xsi:type"}},
  "plain":{"target":"a.b#S","traits":{"smithy.api#xmlAttribute":{}}},
  "role":{"target":"a.b#S","traits":{"smithy.api#xmlAttribute":{},"smithy.api#xmlName":"xsi:role","smithy.api#required":{}}}},"traits":{"smithy.api#xmlName":"Tagging"}},
"a.b#Other":{"type":"structure","members":{"v":{"target":"a.b#S"},"choice":{"target":"a.b#Choice"}}},
"a.b#Choice":{"type":"union","members":{"kms":{"target":"a.b#S","traits":{"smithy.api#xmlName":"SSE-KMS"}}}},
"a.b#GetIn":{"type":"structure","members":{
  "Bucket":{"target":"a.b#S","traits":{"smithy.api#httpLabel":{},"smithy.api#required":{}}},
  "Key":{"target":"a.b#S","traits":{"smithy.api#httpLabel":{},"smithy.api#required":{}}},
  "max":{"target":"a.b#N","traits":{"smithy.api#httpQuery":"max-keys"}},
  "since":{"target":"a.b#When","traits":{"smithy.api#httpHeader":"If-Modified-Since"}},
  "until":{"target":"a.b#Dated","traits":{"smithy.api#httpHeader":"x-until"}},
  "epoch":{"target":"a.b#When","traits":{"smithy.api#httpHeader":"x-epoch","smithy.api#timestampFormat":"epoch-seconds"}},
  "after":{"target":"a.b#When","traits":{"smithy.api#httpQuery":"after"}},
  "meta":{"target":"a.b#Meta","traits":{"smithy.api#httpPrefixHeaders":"x-amz-meta-"}}}},
"a.b#GetOut":{"type":"structure","members":{
  "Body":{"target":"a.b#Stream","traits":{"smithy.api#httpPayload":{},"smithy.api#required":{}}},
  "Length":{"target":"a.b#N","traits":{"smithy.api#httpHeader":"Content-Length"}}}},
"a.b#PutIn":{"type":"structure","members":{
  "Bucket":{"target":"a.b#S","traits":{"smithy.api#httpLabel":{},"smithy.api#required":{}}},
  "Tags":{"target":"a.b#Tags","traits":{"smithy.api#httpPayload":{}}},
  "Other":{"target":"a.b#Other","traits":{"smithy.api#httpPayload":{},"smithy.api#xmlName":"Renamed"}},
  "Raw":{"target":"a.b#Raw","traits":{"smithy.api#httpPayload":{}}},
  "Body":{"target":"a.b#Stream","traits":{"smithy.api#httpPayload":{},"smithy.api#required":{}}}}},
"a.b#WhereIn":{"type":"structure","members":{"Bucket":{"target":"a.b#S","traits":{"smithy.api#httpLabel":{},"smithy.api#required":{}}},"Filter":{"target":"a.b#S"}}},
"a.b#WhereOut":{"type":"structure","members":{"LocationConstraint":{"target":"a.b#S"}},"traits":{"smithy.api#xmlName":"LocationConstraint"}}
}}`)
	files, err := Generate(model, "r")
	if err != nil {
		t.Fatal(err)
	}
	ops := strings.Join(strings.Fields(string(files["ops_gen.go"])), " ")
	for _, want := range []string{
		`XMLNamespace = "https://r.test/doc/"`,
		`restxml.Op(restxml.Route{Method: "GET", Path: "/{Bucket}/{Key+}", ID: "Get", Status: 200}, h.Get)`,
		`restxml.Op(restxml.Route{Method: "PUT", Path: "/{Bucket}", Query: map[string]string{"list-type": "2", "tagging": ""}, Status: 204}, h.Put)`,
		`restxml.Op(restxml.Route{Method: "GET", Path: "/{Bucket}", Query: map[string]string{"location": ""}, Status: 200, InputRoot: "WhereIn", Root: "LocationConstraint", Unwrapped: true}, h.Where)`,
	} {
		if !strings.Contains(ops, want) {
			t.Errorf("ops_gen.go is missing %q", want)
		}
	}
	if strings.Contains(ops, "v.Body == nil") {
		t.Error("a required stream was checked for presence, but it's always present")
	}
	types := strings.Join(strings.Fields(string(files["types_gen.go"])), " ")
	for _, want := range []string{
		// The xsi prefix is declared once, a required attribute is always written, and an
		// optional one only when set.
		`func (v Tags) MarshalXML(e *xml.Encoder, start xml.StartElement) error {`,
		`start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: "xmlns:xsi"}, Value: "http://www.w3.org/2001/XMLSchema-instance"}) if p.Kind != "" {`,
		`start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: "xsi:role"}, Value: p.Role}) p.Role = "" return e.EncodeElement(p, start) }`,
		"Bucket string `json:\"Bucket\" http:\"label=Bucket\" xml:\"-\"`",
		"Max *int32 `json:\"max,omitempty\" http:\"query=max-keys\" xml:\"-\"`",
		"Since *time.Time `json:\"since,omitempty\" http:\"header=If-Modified-Since,format=http-date\" xml:\"-\"`",
		"Until *time.Time `json:\"until,omitempty\" http:\"header=x-until,format=date-time\" xml:\"-\"`",
		"Epoch *time.Time `json:\"epoch,omitempty\" http:\"header=x-epoch,format=epoch-seconds\" xml:\"-\"`",
		"After *time.Time `json:\"after,omitempty\" http:\"query=after\" xml:\"-\"`",
		"Meta map[string]string `json:\"meta,omitempty\" http:\"headers=x-amz-meta-\" xml:\"-\"`",
		"Body io.ReadCloser `json:\"-\" http:\"payload\" xml:\"-\"`",
		"Tags *Tags `json:\"Tags,omitempty\" http:\"payload=Tagging\" xml:\"-\"`",
		"Other *Other `json:\"Other,omitempty\" http:\"payload=Renamed\" xml:\"-\"`",
		"Raw []byte `json:\"Raw,omitempty\" http:\"payload\" xml:\"-\"`",
		"Names []string `json:\"names,omitempty\" xml:\"names>Name,omitempty\"`",
		"Flat []string `json:\"flat,omitempty\" xml:\"flat,omitempty\"`",
		"Who string `json:\"who\" xml:\"who\"`",
		// A union's members are pointers, told apart by presence, and keep their XML names.
		"Kms *string `json:\"kms,omitempty\" xml:\"SSE-KMS,omitempty\"`",
		"Kind string `json:\"kind,omitempty\" xml:\"http://www.w3.org/2001/XMLSchema-instance type,attr,omitempty\"`",
		"Plain string `json:\"plain,omitempty\" xml:\"plain,attr,omitempty\"`",
		"Filter string `json:\"Filter,omitempty\" xml:\"Filter,omitempty\"`",
		`"io"`,
	} {
		if !strings.Contains(types, want) {
			t.Errorf("types_gen.go is missing %q", want)
		}
	}
	tests := string(files["gen_gen_test.go"])
	xmlTrip := tests[strings.Index(tests, "TestStructuresRoundTripThroughXML"):strings.Index(tests, "TestRequestsRoundTrip")]
	for _, want := range []string{"TestRequestsRoundTrip", "TestResponsesRoundTrip", "func dropStreams(v any)"} {
		if !strings.Contains(tests, want) {
			t.Errorf("gen_gen_test.go is missing %q", want)
		}
	}
	// Inputs and outputs are bound to HTTP, so the request and response round trips check
	// them. Only the structures inside them are round-tripped through XML on their own.
	if !strings.Contains(xmlTrip, `"Tags":`) || strings.Contains(xmlTrip, `"GetIn":`) {
		t.Errorf("the XML round trip covers the wrong structures:\n%s", xmlTrip)
	}

	// Without streams, the generated tests still need dropStreams, but it does nothing.
	files, err = Generate(restModel(`"a.b#Op":{"type":"operation","input":{"target":"a.b#In"},"output":{"target":"smithy.api#Unit"},"traits":{"smithy.api#http":{"method":"GET","uri":"/"}}},
"a.b#In":{"type":"structure","members":{}}`), "r")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(files["gen_gen_test.go"]), "func dropStreams(any) {}") {
		t.Error("the no-op dropStreams is missing")
	}
}
