package devtool

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	generated = `package svc

import "context"

type Thing struct{}

type Handler interface {
	Done(context.Context, *DoneIn) (*DoneOut, error)
	Planned(context.Context, *PlannedIn) (*PlannedOut, error)
	Stubbed(context.Context, *StubbedIn) (*StubbedOut, error)
	unusual()
}
`
	serviceSource = `package svc

import "context"

type Service struct{}

var migrations = []string{"A"}

func (s *Service) Done(context.Context, *In) (*Out, error) { return &Out{}, nil }

func (s *Service) Stubbed(context.Context, *In) (*Out, error) {
	return nil, awsjson.NotImplemented("svc", "Stubbed")
}

func (s *Service) helper() {}
`
	serviceTests = `package svc

import "testing"

func TestDoneErrors(t *testing.T) { new(Service).Done(nil, nil) }
func TestUnrelated(t *testing.T)  { helper() }
`
	e2eTests = `package e2e

import "testing"

func TestDoneSDK(t *testing.T)  { client.Done(nil, nil) }
func TestOther(t *testing.T)    {}
func TestScenario(t *testing.T) {}
`
	conformance = `{"operations":{"Done":{"level":"partial","gaps":"Some gaps.","sdkTests":["TestDoneSDK"],"errorTests":["TestDoneErrors"]}}}`
)

// fixture builds a small project that passes every gate, so each test can break one thing.
func fixture(t *testing.T) Repo {
	t.Helper()
	r := Repo{Root: t.TempDir()}
	for path, content := range map[string]string{
		"go.mod":                                             "module example.test/m\n\ngo 1.27\n",
		"Makefile":                                           "mutation:\n\t./scripts/mutation.sh 90 ./kernel/alpha\n",
		"kernel/alpha/a.go":                                  "package alpha\n",
		"kernel/plain.go":                                    "package kernel\n",
		"providers/aws/generated/svc/ops_gen.go":             generated,
		"providers/aws/services/svc/svc.go":                  serviceSource,
		"providers/aws/services/svc/svc_test.go":             serviceTests,
		"providers/aws/services/svc/conformance.json":        conformance,
		"providers/aws/services/svc/testdata/migrations.sum": "abc\n",
		"providers/aws/services/README":                      "not a service\n",
		"providers/aws/protocols/p/p_test.go":                "package p\n\nimport \"testing\"\n\nfunc FuzzP(f *testing.F) {}\n",
		"test/e2e/e2e_test.go":                               e2eTests,
		"docs/.keep":                                         "",
	} {
		write(t, r, path, content)
	}
	if err := r.WriteCoverage(); err != nil {
		t.Fatal(err)
	}
	return r
}

func write(t *testing.T, r Repo, path, content string) {
	t.Helper()
	full := r.path(path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, r Repo, path string) {
	t.Helper()
	if err := os.RemoveAll(r.path(path)); err != nil {
		t.Fatal(err)
	}
}

func wantProblem(t *testing.T, r Repo, want string) {
	t.Helper()
	problems, err := r.Check()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		if strings.Contains(p, want) {
			return
		}
	}
	t.Fatalf("no problem mentions %q: %v", want, problems)
}

func TestFixturePasses(t *testing.T) {
	problems, err := fixture(t).Check()
	if err != nil || len(problems) != 0 {
		t.Fatalf("%v, %v", problems, err)
	}
}

// TestTheRealRepositoryPasses fails if this project breaks its own rules.
func TestTheRealRepositoryPasses(t *testing.T) {
	problems, err := Repo{Root: "../../.."}.Check()
	if err != nil || len(problems) != 0 {
		t.Fatalf("%v, %v", problems, err)
	}
}

func entry(body string) string { return `{"operations":{"Done":` + body + `}}` }

func TestConformanceGates(t *testing.T) {
	const conf = "providers/aws/services/svc/conformance.json"
	good := `"gaps":"g","sdkTests":["TestDoneSDK"],"errorTests":["TestDoneErrors"]`
	for name, tc := range map[string]struct{ conf, want string }{
		"not in the API":     {`{"operations":{"Done":{"level":"partial","gaps":"g","sdkTests":["TestDoneSDK"],"errorTests":["TestDoneErrors"]},"Invented":{"level":"partial"}}}`, "Invented is declared in conformance.json, but isn't in the API"},
		"no handler":         {`{"operations":{"Done":{"level":"partial",` + good + `},"Planned":{"level":"partial"}}}`, "Planned is declared partial, but has no handler"},
		"only a stub":        {`{"operations":{"Done":{"level":"partial",` + good + `},"Stubbed":{"level":"partial"}}}`, `Stubbed is declared partial, but its handler only returns`},
		"no gaps":            {entry(`{"level":"partial","sdkTests":["TestDoneSDK"],"errorTests":["TestDoneErrors"]}`), "needs its gaps documented"},
		"stub level no gaps": {entry(`{"level":"stub","sdkTests":["TestDoneSDK"],"errorTests":["TestDoneErrors"]}`), "level stub needs its gaps documented"},
		"no SDK test":        {entry(`{"level":"partial","gaps":"g","errorTests":["TestDoneErrors"]}`), "needs at least one SDK test"},
		"no error test":      {entry(`{"level":"partial","gaps":"g","sdkTests":["TestDoneSDK"]}`), "needs at least one error-case test"},
		"missing SDK test":   {entry(`{"level":"partial","gaps":"g","sdkTests":["TestGone"],"errorTests":["TestDoneErrors"]}`), "names SDK test TestGone, which doesn't exist"},
		"SDK test elsewhere": {entry(`{"level":"partial","gaps":"g","sdkTests":["TestDoneErrors"],"errorTests":["TestDoneErrors"]}`), "names SDK test TestDoneErrors, which doesn't exist"},
		"test doesn't call":  {entry(`{"level":"partial","gaps":"g","sdkTests":["TestOther"],"errorTests":["TestDoneErrors"]}`), "names SDK test TestOther, which never calls Done"},
		"error test no call": {entry(`{"level":"partial","gaps":"g","sdkTests":["TestDoneSDK"],"errorTests":["TestUnrelated"]}`), "names error-case test TestUnrelated, which never calls Done"},
		"declared none":      {entry(`{"level":"none"}`), "level none shouldn't be declared"},
		"unknown level":      {entry(`{"level":"mostly"}`), `unknown level "mostly"`},
		"full, no languages": {entry(`{"level":"full",` + good + `}`), "level full needs a python SDK test"},
		"full, no fixture":   {entry(`{"level":"full",` + good + `}`), "needs a recorded response"},
		"full, no parity":    {entry(`{"level":"full",` + good + `}`), "needs a live parity test"},
		"full, bad fixture":  {entry(`{"level":"full",` + good + `,"fixture":"none.json"}`), "fixture none.json doesn't exist"},
	} {
		t.Run(name, func(t *testing.T) {
			r := fixture(t)
			write(t, r, conf, tc.conf)
			wantProblem(t, r, tc.want)
		})
	}
}

func TestFullLevelPassesWithEverythingInPlace(t *testing.T) {
	r := fixture(t)
	write(t, r, "conformance/fixtures/done.json", "{}")
	write(t, r, "providers/aws/services/svc/conformance.json", entry(`{"level":"full","sdkTests":["TestDoneSDK"],"errorTests":["TestDoneErrors"],"languages":{"go":"a","java":"b","javascript":"c","python":"d"},"fixture":"conformance/fixtures/done.json","parityTest":"TestOther"}`))
	if err := r.WriteCoverage(); err != nil {
		t.Fatal(err)
	}
	problems, err := r.Check()
	if err != nil || len(problems) != 0 {
		t.Fatalf("%v, %v", problems, err)
	}
}

func TestUndeclaredHandlerIsCaught(t *testing.T) {
	r := fixture(t)
	write(t, r, "providers/aws/services/svc/extra.go", "package svc\n\nfunc (s Service) Planned(a, b int) (int, error) { work(); return 1, nil }\n")
	wantProblem(t, r, "Planned has a handler, but isn't declared")
}

func TestStubDetection(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		stub bool
	}{
		"plain stub":      {`return nil, awsjson.NotImplemented("a", "b")`, true},
		"another call":    {`return nil, errors.New("x")`, false},
		"not a call":      {`return nil, err`, false},
		"one result":      {`return awsjson.NotImplemented("a", "b")`, false},
		"not a return":    {`panic("x")`, false},
		"more statements": {"work()\nreturn nil, awsjson.NotImplemented(\"a\", \"b\")", false},
		"plain function":  {`return nil, notImplemented()`, false},
	} {
		src := "package p\n\nfunc (s *Service) M() (any, error) {\n" + tc.body + "\n}\n"
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := isStub(serviceMethods([]*ast.File{f})["M"]); got != tc.stub {
			t.Errorf("%s: isStub = %v", name, got)
		}
	}
}

func TestMigrationGates(t *testing.T) {
	r := fixture(t)
	remove(t, r, "providers/aws/services/svc/testdata/migrations.sum")
	wantProblem(t, r, "has migrations, but no testdata/migrations.sum")

	r = fixture(t)
	write(t, r, "providers/aws/services/svc/svc.go", strings.Replace(serviceSource, `{"A"}`, `{"A", "B"}`, 1))
	wantProblem(t, r, "has 2 migrations, but no TestUpgrade test")

	r = fixture(t)
	write(t, r, "providers/aws/services/svc/svc.go", strings.Replace(serviceSource, `{"A"}`, `{"A", "B"}`, 1))
	write(t, r, "providers/aws/services/svc/upgrade_test.go", "package svc\n\nimport \"testing\"\n\nfunc TestUpgradeFromV1(t *testing.T) {}\n")
	if problems, err := r.Check(); err != nil || len(problems) != 0 {
		t.Fatalf("%v, %v", problems, err)
	}
}

func TestServiceWithoutMigrationsNeedsNoLock(t *testing.T) {
	for name, replacement := range map[string]string{"none": "", "computed": "var migrations = build()"} {
		r := fixture(t)
		write(t, r, "providers/aws/services/svc/svc.go", strings.Replace(serviceSource, `var migrations = []string{"A"}`, replacement, 1))
		remove(t, r, "providers/aws/services/svc/testdata/migrations.sum")
		if problems, err := r.Check(); err != nil || len(problems) != 0 {
			t.Fatalf("%s: %v, %v", name, problems, err)
		}
	}
}

func TestConnectionGates(t *testing.T) {
	sub := func(call string) string { return "package x\n\nfunc f() { " + call + " }\n" }
	const code = "providers/aws/services/svc/connect.go"
	const registry = "providers/aws/connections.json"

	r := fixture(t)
	write(t, r, code, sub(`bus.Subscribe("sqs-to-lambda", "t", h)`))
	wantProblem(t, r, "subscriber sqs-to-lambda isn't registered")

	r = fixture(t)
	write(t, r, code, sub(`bus.Subscribe("sqs-to-lambda", "t", h)`))
	write(t, r, registry, `{"connections":{"sqs-to-lambda":"TestGone"}}`)
	wantProblem(t, r, "names scenario TestGone, which doesn't exist")

	r = fixture(t)
	write(t, r, code, sub(`bus.Subscribe(name, "t", h)`))
	wantProblem(t, r, "must name its subscriber with a string literal")

	r = fixture(t)
	write(t, r, code, sub(`bus.Subscribe("sqs-to-lambda", "t", h); bus.Subscribe(); other(); bus.Notify()`))
	write(t, r, registry, `{"connections":{"sqs-to-lambda":"TestScenario"}}`)
	if problems, err := r.Check(); err != nil || len(problems) != 0 {
		t.Fatalf("%v, %v", problems, err)
	}
}

func TestParserAndKernelGates(t *testing.T) {
	r := fixture(t)
	write(t, r, "providers/aws/protocols/q/q.go", "package q\n")
	wantProblem(t, r, "protocol q has no fuzz target")

	r = fixture(t)
	write(t, r, "kernel/beta/b.go", "package beta\n")
	wantProblem(t, r, "kernel/beta isn't in the Makefile's mutation target")

	// A name that only starts with a listed package doesn't count as listed.
	r = fixture(t)
	write(t, r, "Makefile", "mutation:\n\t./scripts/mutation.sh 90 ./kernel/alphabet\n")
	wantProblem(t, r, "kernel/alpha isn't in the Makefile's mutation target")
}

func TestCoverageDoc(t *testing.T) {
	r := fixture(t)
	doc, err := r.CoverageDoc()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## SVC", "1 of 3 operations supported", "| `Done` | `partial` | Some gaps. |", "| `Planned` | `none` |  |"} {
		if !strings.Contains(doc, want) {
			t.Errorf("missing %q in:\n%s", want, doc)
		}
	}
	write(t, r, "docs/COVERAGE.md", "stale")
	wantProblem(t, r, "docs/COVERAGE.md is out of date")
	remove(t, r, "docs/COVERAGE.md")
	wantProblem(t, r, "docs/COVERAGE.md is out of date")
}

func TestCheckCannotRun(t *testing.T) {
	for name, breakIt := range map[string]func(*testing.T, Repo){
		"no services":          func(t *testing.T, r Repo) { remove(t, r, "providers/aws/services") },
		"bad e2e test":         func(t *testing.T, r Repo) { write(t, r, "test/e2e/bad_test.go", "not go") },
		"no generated code":    func(t *testing.T, r Repo) { remove(t, r, "providers/aws/generated/svc") },
		"bad generated code":   func(t *testing.T, r Repo) { write(t, r, "providers/aws/generated/svc/bad.go", "not go") },
		"no conformance file":  func(t *testing.T, r Repo) { remove(t, r, "providers/aws/services/svc/conformance.json") },
		"bad conformance file": func(t *testing.T, r Repo) { write(t, r, "providers/aws/services/svc/conformance.json", "{") },
		"bad service source":   func(t *testing.T, r Repo) { write(t, r, "providers/aws/services/svc/bad.go", "not go") },
		"bad service test":     func(t *testing.T, r Repo) { write(t, r, "providers/aws/services/svc/bad_test.go", "not go") },
		"bad registry":         func(t *testing.T, r Repo) { write(t, r, "providers/aws/connections.json", `{"unknown":1}`) },
		"unreadable registry":  func(t *testing.T, r Repo) { write(t, r, "providers/aws/connections.json/x", "") },
		"bad other package":    func(t *testing.T, r Repo) { write(t, r, "providers/aws/other/bad.go", "not go") },
		"bad protocol test":    func(t *testing.T, r Repo) { write(t, r, "providers/aws/protocols/p/bad_test.go", "not go") },
		"no Makefile":          func(t *testing.T, r Repo) { remove(t, r, "Makefile") },
		"no kernel":            func(t *testing.T, r Repo) { remove(t, r, "kernel") },
		"unreadable directory": func(t *testing.T, r Repo) {
			dir := r.path("providers", "aws", "locked")
			if err := os.Mkdir(dir, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := fixture(t)
			breakIt(t, r)
			if problems, err := r.Check(); err == nil {
				t.Fatalf("expected an error, got problems %v", problems)
			}
		})
	}
}

func TestHandlerMustBeAnInterface(t *testing.T) {
	r := fixture(t)
	write(t, r, "providers/aws/generated/svc/ops_gen.go", "package svc\n\ntype Other struct{}\ntype Handler struct{}\n")
	if _, err := r.apiOperations("svc"); err == nil || !strings.Contains(err.Error(), "no generated Handler") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnusualMethodsAreSkipped(t *testing.T) {
	r := fixture(t)
	write(t, r, "providers/aws/generated/svc/ops_gen.go", `package svc

type Handler interface {
	fmt.Stringer
	NoResults(a, b int)
	OneParam(a int) (int, error)
	Good(context.Context, *In) (*Out, error)
	ByValue(context.Context, In) (Out, error)
	Qualified(context.Context, *pkg.In) (*Out, error)
}
`)
	ops, err := r.apiOperations("svc")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]operation{}
	for _, o := range ops {
		names[o.name] = o
	}
	if len(ops) != 3 || names["Good"].input != "In" || names["Good"].output != "Out" || names["ByValue"].input != "" || names["Qualified"].input != "" {
		t.Fatalf("%+v", ops)
	}
}

func TestCoverageDocFailures(t *testing.T) {
	r := Repo{Root: t.TempDir()}
	if _, err := r.CoverageDoc(); err == nil {
		t.Error("expected a failure with no services")
	}
	if err := r.WriteCoverage(); err == nil {
		t.Error("expected WriteCoverage to report it")
	}
	if _, err := r.checkCoverageDoc(); err == nil {
		t.Error("expected checkCoverageDoc to report it")
	}
	r = fixture(t)
	remove(t, r, "providers/aws/generated/svc")
	if _, err := r.CoverageDoc(); err == nil {
		t.Error("expected a failure with no generated code")
	}
	r = fixture(t)
	remove(t, r, "providers/aws/services/svc/conformance.json")
	if _, err := r.CoverageDoc(); err == nil {
		t.Error("expected a failure with no conformance file")
	}
	r = fixture(t)
	remove(t, r, "docs")
	if err := r.WriteCoverage(); err == nil {
		t.Error("expected a failure writing to a missing directory")
	}
}

func TestSnake(t *testing.T) {
	for in, want := range map[string]string{"SendMessage": "send_message", "GetQueueUrl": "get_queue_url", "ListS3": "list_s3", "AddARN": "add_arn"} {
		if got := snake(in); got != want {
			t.Errorf("snake(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNewOperationCreatesAValidStub(t *testing.T) {
	r := fixture(t)
	created, err := r.NewOperation("svc", "Planned")
	if err != nil || len(created) != 2 {
		t.Fatalf("%v, %v", created, err)
	}
	for _, path := range created {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), path, src, 0); err != nil {
			t.Fatalf("%s doesn't parse: %v\n%s", path, err, src)
		}
		if !strings.Contains(string(src), "example.test/m/providers/aws/generated/svc") {
			t.Fatalf("%s has the wrong import:\n%s", path, src)
		}
	}
	// A new stub changes nothing, so the gates still pass without any declaration.
	if problems, err := r.Check(); err != nil || len(problems) != 0 {
		t.Fatalf("%v, %v", problems, err)
	}
}

func TestNewOperationFailures(t *testing.T) {
	r := fixture(t)
	for name, tc := range map[string]struct{ service, op, want string }{
		"unknown service":   {"nope", "Planned", "no generated Handler"},
		"unknown operation": {"svc", "Invented", "isn't an operation"},
		"already handled":   {"svc", "Done", "already has a handler"},
	} {
		if _, err := r.NewOperation(tc.service, tc.op); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	r = fixture(t)
	write(t, r, "providers/aws/services/svc/bad.go", "not go")
	if _, err := r.NewOperation("svc", "Planned"); err == nil {
		t.Error("expected a failure with bad source")
	}

	r = fixture(t)
	remove(t, r, "go.mod")
	if _, err := r.NewOperation("svc", "Planned"); err == nil {
		t.Error("expected a failure with no go.mod")
	}

	r = fixture(t)
	write(t, r, "go.mod", "go 1.27\n")
	if _, err := r.NewOperation("svc", "Planned"); err == nil || !strings.Contains(err.Error(), "module line") {
		t.Errorf("err = %v", err)
	}

	r = fixture(t)
	write(t, r, "providers/aws/services/svc/op_planned_test.go", "package svc\n")
	if _, err := r.NewOperation("svc", "Planned"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(r.path("providers/aws/services/svc/op_planned.go")); !os.IsNotExist(err) {
		t.Error("a refused scaffold shouldn't leave files behind")
	}

	r = fixture(t)
	for _, from := range []string{"generated", "services"} {
		if err := os.Rename(r.path("providers/aws", from, "svc"), r.path("providers/aws", from, "1bad")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.NewOperation("1bad", "Planned"); err == nil || !strings.Contains(err.Error(), "format") {
		t.Errorf("err = %v", err)
	}

	r = fixture(t)
	dir := r.path("providers/aws/services/svc")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := r.NewOperation("svc", "Planned"); err == nil {
		t.Error("expected a failure writing to a read-only directory")
	}
}

func TestEmptyMigrationListStillNeedsALock(t *testing.T) {
	r := fixture(t)
	write(t, r, "providers/aws/services/svc/svc.go", strings.Replace(serviceSource, `[]string{"A"}`, `[]string{}`, 1))
	remove(t, r, "providers/aws/services/svc/testdata/migrations.sum")
	wantProblem(t, r, "has migrations, but no testdata/migrations.sum")
}
