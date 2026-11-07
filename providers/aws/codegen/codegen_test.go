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
	model, err := os.ReadFile("../models/sqs.json")
	if err != nil {
		t.Fatal(err)
	}
	files, err := Generate(model, "sqs")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join("../generated/sqs", name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is stale: run make generate", name)
		}
	}
	if !bytes.Contains(Render(files), []byte("--- ops_gen.go")) {
		t.Fatal("Render left out a file")
	}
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
		"unknown kind":      {string(modelWith("", `"a.b#U":{"type":"union"},"a.b#T":{"type":"structure","members":{"x":{"target":"a.b#U"}}}`)), "p", "unsupported type"},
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
  "ll":{"target":"a.b#LL"},"lb":{"target":"a.b#LB"},"ls":{"target":"a.b#LS"},"m":{"target":"a.b#M"},"n":{"target":"a.b#Node"}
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
	typ := string(files["types_gen.go"])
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
	for _, want := range []string{"[]int32", "[]int64", "[]bool", "[]Node", "map[string]string", "*Node", "*int32", "*int64", "*bool", "[]byte"} {
		if !strings.Contains(typ, want) {
			t.Errorf("types_gen.go is missing %q", want)
		}
	}
	for _, want := range []string{`[]int32{int32(1)}`, `[]int64{int64(1)}`, `[]bool{true}`, `ptr(int32(1))`, `ptr(int64(1))`, `ptr(true)`, `[]byte("x")`, `map[string]string{"k": "x"}`} {
		if !strings.Contains(tests, want) {
			t.Errorf("gen_gen_test.go is missing %q", want)
		}
	}
	if strings.Contains(tests, "Next:") {
		t.Error("a recursive member was expanded")
	}
}
