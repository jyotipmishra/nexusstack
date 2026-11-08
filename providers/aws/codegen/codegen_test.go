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
		"query double": {queryModel("", `"a.b#D":{"type":"double"},"a.b#T":{"type":"structure","members":{"x":{"target":"a.b#D"}}}`), "doubles are only supported for JSON protocols"},
		"no namespace": {[]byte(`{"shapes":{"a.b#Q":{"type":"service","traits":{"aws.protocols#awsQuery":{},"aws.auth#sigv4":{"name":"q"}}}}}`), "XML namespace"},
		"no protocol":  {[]byte(`{"shapes":{"a.b#Q":{"type":"service"}}}`), "awsJson1_0 and awsQuery"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Generate(tc.model, "p"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
