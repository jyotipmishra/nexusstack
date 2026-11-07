// Package devtool implements nexus-dev: scaffolding for new operations, and the feature gates
// that CI runs. The gates read the source code, so a declaration can't drift from what's
// actually implemented and tested.
package devtool

import (
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/jyotipmishra/nexusstack/kernel"
)

const (
	conformanceFile = "conformance.json"
	connectionsFile = "connections.json"
	coverageDoc     = "docs/COVERAGE.md"
	e2eDir          = "test/e2e"
	migrationLock   = "testdata/migrations.sum"
)

// Languages an operation must be tested from to count as full support.
var requiredLanguages = []string{"go", "java", "javascript", "python"}

// Repo is a checkout of the project.
type Repo struct{ Root string }

func (r Repo) path(parts ...string) string {
	return filepath.Join(append([]string{r.Root}, parts...)...)
}

func (r Repo) servicesDir() string { return r.path("providers", "aws", "services") }

// services lists the AWS service directories, in name order.
func (r Repo) services() ([]string, error) {
	entries, err := os.ReadDir(r.servicesDir())
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// parseGo parses the Go files in dir: test files if tests is true, and other files if not.
func parseGo(dir string, tests bool) ([]*ast.File, error) {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.go")) // The pattern is always valid.
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") != tests {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

// operation is one method of a service's generated Handler interface.
type operation struct {
	name, input, output string
}

func identOf(field *ast.Field) string {
	if star, ok := field.Type.(*ast.StarExpr); ok {
		if id, ok := star.X.(*ast.Ident); ok {
			return id.Name
		}
	}
	return ""
}

// apiOperations reads the operations in a service's API from its generated code.
func (r Repo) apiOperations(service string) ([]operation, error) {
	files, err := parseGo(r.path("providers", "aws", "generated", service), false)
	if err != nil {
		return nil, err
	}
	var ops []operation
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			spec, ok := n.(*ast.TypeSpec)
			if !ok || spec.Name.Name != "Handler" {
				return true
			}
			iface, ok := spec.Type.(*ast.InterfaceType)
			if !ok {
				return true
			}
			for _, m := range iface.Methods.List {
				fn, ok := m.Type.(*ast.FuncType)
				if !ok || len(m.Names) != 1 || len(fn.Params.List) != 2 || fn.Results == nil || len(fn.Results.List) != 2 {
					continue
				}
				ops = append(ops, operation{m.Names[0].Name, identOf(fn.Params.List[1]), identOf(fn.Results.List[0])})
			}
			return false
		})
	}
	if len(ops) == 0 {
		return nil, fmt.Errorf("no generated Handler found for service %q", service)
	}
	slices.SortFunc(ops, func(a, b operation) int { return strings.Compare(a.name, b.name) })
	return ops, nil
}

// receiverName returns the type a method belongs to, whether it's declared on T or *T.
func receiverName(field *ast.Field) string {
	if id, ok := field.Type.(*ast.Ident); ok {
		return id.Name
	}
	return identOf(field)
}

// serviceMethods returns the methods hand-written on a package's Service type.
func serviceMethods(files []*ast.File) map[string]*ast.FuncDecl {
	methods := map[string]*ast.FuncDecl{}
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if ok && fn.Recv != nil && receiverName(fn.Recv.List[0]) == "Service" {
				methods[fn.Name.Name] = fn
			}
		}
	}
	return methods
}

// testFuncs returns the top-level functions in a set of test files.
func testFuncs(files []*ast.File) map[string]*ast.FuncDecl {
	funcs := map[string]*ast.FuncDecl{}
	for _, f := range files {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil {
				funcs[fn.Name.Name] = fn
			}
		}
	}
	return funcs
}

// isStub reports whether a method only returns "not implemented", as scaffolding creates it.
func isStub(fn *ast.FuncDecl) bool {
	if len(fn.Body.List) != 1 {
		return false
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 2 {
		return false
	}
	call, ok := ret.Results[1].(*ast.CallExpr)
	return ok && calledName(call) == "NotImplemented"
}

func calledName(call *ast.CallExpr) string {
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		return sel.Sel.Name
	}
	return ""
}

// calls reports whether a function directly calls a method with the given name. A test named
// as proof for an operation has to exercise that operation.
func calls(fn *ast.FuncDecl, name string) bool {
	found := false
	ast.Inspect(fn, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && calledName(call) == name {
			found = true
		}
		return !found
	})
	return found
}

func (r Repo) readConformance(service string) (kernel.Conformance, error) {
	data, err := os.ReadFile(filepath.Join(r.servicesDir(), service, conformanceFile))
	if err != nil {
		return kernel.Conformance{}, err
	}
	return kernel.ParseConformance(data)
}

// Check runs every gate and returns the problems found. An error means the check itself
// couldn't run.
func (r Repo) Check() ([]string, error) {
	services, err := r.services()
	if err != nil {
		return nil, err
	}
	e2eFiles, err := parseGo(r.path(e2eDir), true)
	if err != nil {
		return nil, err
	}
	e2e := testFuncs(e2eFiles)
	var problems []string
	for _, s := range services {
		found, err := r.checkService(s, e2e)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s, err)
		}
		problems = append(problems, found...)
	}
	for _, gate := range []func() ([]string, error){
		func() ([]string, error) { return r.checkConnections(e2e) },
		r.checkParsersAreFuzzed,
		r.checkKernelIsMutationTested,
		r.checkCoverageDoc,
	} {
		found, err := gate()
		if err != nil {
			return nil, err
		}
		problems = append(problems, found...)
	}
	return problems, nil
}

func (r Repo) checkService(service string, e2e map[string]*ast.FuncDecl) ([]string, error) {
	dir := filepath.Join(r.servicesDir(), service)
	ops, err := r.apiOperations(service)
	if err != nil {
		return nil, err
	}
	conf, err := r.readConformance(service)
	if err != nil {
		return nil, err
	}
	source, err := parseGo(dir, false)
	if err != nil {
		return nil, err
	}
	testFiles, err := parseGo(dir, true)
	if err != nil {
		return nil, err
	}
	methods, unit := serviceMethods(source), testFuncs(testFiles)
	var problems []string
	report := func(format string, args ...any) {
		problems = append(problems, service+": "+fmt.Sprintf(format, args...))
	}
	known := map[string]bool{}
	for _, op := range ops {
		known[op.name] = true
		method, hasMethod := methods[op.name]
		entry, declared := conf.Operations[op.name]
		switch {
		case declared && !hasMethod:
			report("%s is declared %s, but has no handler", op.name, entry.Level)
		case declared && isStub(method):
			report("%s is declared %s, but its handler only returns \"not implemented\"", op.name, entry.Level)
		case !declared && hasMethod && !isStub(method):
			report("%s has a handler, but isn't declared in %s", op.name, conformanceFile)
		}
	}
	for _, name := range sortedKeys(conf.Operations) {
		if !known[name] {
			report("%s is declared in %s, but isn't in the API", name, conformanceFile)
			continue
		}
		problems = append(problems, r.checkEntry(service, name, conf.Operations[name], unit, e2e)...)
	}
	return append(problems, r.checkMigrations(service, source, unit)...), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// checkEntry applies the requirements for an operation's declared level.
func (r Repo) checkEntry(service, name string, e kernel.ConformanceEntry, unit, e2e map[string]*ast.FuncDecl) []string {
	var problems []string
	report := func(format string, args ...any) {
		problems = append(problems, service+": "+name+": "+fmt.Sprintf(format, args...))
	}
	checkTests := func(kind string, tests []string, where map[string]*ast.FuncDecl) {
		if len(tests) == 0 {
			report("needs at least one %s test", kind)
		}
		for _, test := range tests {
			fn, ok := where[test]
			switch {
			case !ok:
				report("names %s test %s, which doesn't exist", kind, test)
			case !calls(fn, name):
				report("names %s test %s, which never calls %s", kind, test, name)
			}
		}
	}
	switch e.Level {
	case kernel.LevelPartial, kernel.LevelStub:
		if e.Gaps == "" {
			report("level %s needs its gaps documented", e.Level)
		}
	case kernel.LevelFull:
		for _, lang := range requiredLanguages {
			if e.Languages[lang] == "" {
				report("level full needs a %s SDK test", lang)
			}
		}
		if e.Fixture == "" {
			report("level full needs a recorded response from the real cloud")
		} else if _, err := os.Stat(r.path(e.Fixture)); err != nil {
			report("fixture %s doesn't exist", e.Fixture)
		}
		if _, ok := e2e[e.ParityTest]; !ok {
			report("level full needs a live parity test")
		}
	case kernel.LevelNone:
		report("level none shouldn't be declared: remove the entry")
		return problems
	default:
		report("unknown level %q", e.Level)
		return problems
	}
	checkTests("SDK", e.SDKTests, e2e)
	checkTests("error-case", e.ErrorTests, unit)
	return problems
}

// migrationCount returns how many migrations a package declares, or -1 if it declares none.
func migrationCount(files []*ast.File) int {
	count := -1
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok || len(spec.Names) != 1 || spec.Names[0].Name != "migrations" || len(spec.Values) != 1 {
				return true
			}
			if lit, ok := spec.Values[0].(*ast.CompositeLit); ok {
				count = len(lit.Elts)
			}
			return false
		})
	}
	return count
}

// checkMigrations requires a migration lock, and an upgrade test once a schema has changed.
func (r Repo) checkMigrations(service string, source []*ast.File, unit map[string]*ast.FuncDecl) []string {
	count := migrationCount(source)
	if count < 0 {
		return nil
	}
	var problems []string
	if _, err := os.Stat(filepath.Join(r.servicesDir(), service, migrationLock)); err != nil {
		problems = append(problems, fmt.Sprintf("%s: has migrations, but no %s", service, migrationLock))
	}
	if count > 1 && !slices.ContainsFunc(sortedKeys(unit), func(n string) bool { return strings.HasPrefix(n, "TestUpgrade") }) {
		problems = append(problems, fmt.Sprintf("%s: has %d migrations, but no TestUpgrade test using data from an earlier version", service, count))
	}
	return problems
}

// connectionsFileShape registers services that subscribe to other services' events.
type connectionsFileShape struct {
	Connections map[string]string `json:"connections"` // Subscriber name to scenario test name.
}

// checkConnections requires every event subscription in the AWS provider to be registered,
// with an end-to-end scenario test that exercises it.
func (r Repo) checkConnections(e2e map[string]*ast.FuncDecl) ([]string, error) {
	registered, err := readConnections(r.path("providers", "aws", connectionsFile))
	if err != nil {
		return nil, err
	}
	var problems []string
	err = filepath.WalkDir(r.path("providers", "aws"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		files, err := parseGo(path, false)
		if err != nil {
			return err
		}
		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || calledName(call) != "Subscribe" || len(call.Args) == 0 {
					return true
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok {
					problems = append(problems, "a Subscribe call in "+path+" must name its subscriber with a string literal")
					return true
				}
				name := strings.Trim(lit.Value, `"`)
				scenario, ok := registered[name]
				switch {
				case !ok:
					problems = append(problems, "subscriber "+name+" isn't registered in "+connectionsFile)
				case e2e[scenario] == nil:
					problems = append(problems, "subscriber "+name+" names scenario "+scenario+", which doesn't exist")
				}
				return true
			})
		}
		return nil
	})
	return problems, err
}

func readConnections(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // No connections exist yet.
	}
	if err != nil {
		return nil, err
	}
	var shape connectionsFileShape
	if err := unmarshalStrict(data, &shape); err != nil {
		return nil, fmt.Errorf("%s: %w", connectionsFile, err)
	}
	return shape.Connections, nil
}

// checkParsersAreFuzzed requires a fuzz target for every wire protocol.
func (r Repo) checkParsersAreFuzzed() ([]string, error) {
	dirs, _ := filepath.Glob(r.path("providers", "*", "protocols", "*")) // The pattern is always valid.
	var problems []string
	for _, dir := range dirs {
		files, err := parseGo(dir, true)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(sortedKeys(testFuncs(files)), func(n string) bool { return strings.HasPrefix(n, "Fuzz") }) {
			problems = append(problems, "protocol "+filepath.Base(dir)+" has no fuzz target")
		}
	}
	return problems, nil
}

// checkKernelIsMutationTested requires every kernel package to be in the mutation job, so a
// new one can't quietly go without it.
func (r Repo) checkKernelIsMutationTested() ([]string, error) {
	makefile, err := os.ReadFile(r.path("Makefile"))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.path("kernel"))
	if err != nil {
		return nil, err
	}
	var problems []string
	for _, e := range entries {
		if e.IsDir() && !regexp.MustCompile(`\./kernel/`+regexp.QuoteMeta(e.Name())+`\b`).Match(makefile) {
			problems = append(problems, "kernel/"+e.Name()+" isn't in the Makefile's mutation target")
		}
	}
	return problems, nil
}

// CoverageDoc renders the published table of what each service supports.
func (r Repo) CoverageDoc() (string, error) {
	services, err := r.services()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("# API Coverage\n\nGenerated by `nexus-dev coverage` from each service's `conformance.json`. Don't edit it by hand.\n\n")
	b.WriteString("| Level | Meaning |\n|---|---|\n| `full` | Behavior verified against the real cloud |\n| `partial` | Works, with the gaps listed |\n| `stub` | Accepts the call and stores data, without side effects |\n| `none` | Returns a clear \"not implemented\" error |\n")
	for _, s := range services {
		ops, err := r.apiOperations(s)
		if err != nil {
			return "", err
		}
		conf, err := r.readConformance(s)
		if err != nil {
			return "", err
		}
		supported := 0
		var rows strings.Builder
		for _, op := range ops {
			level, gaps := kernel.LevelNone, ""
			if e, ok := conf.Operations[op.name]; ok {
				level, gaps = e.Level, e.Gaps
				supported++
			}
			fmt.Fprintf(&rows, "| `%s` | `%s` | %s |\n", op.name, level, gaps)
		}
		fmt.Fprintf(&b, "\n## %s\n\n%d of %d operations supported.\n\n| Operation | Level | Gaps |\n|---|---|---|\n%s", strings.ToUpper(s), supported, len(ops), rows.String())
	}
	return b.String(), nil
}

// WriteCoverage regenerates the published coverage table.
func (r Repo) WriteCoverage() error {
	doc, err := r.CoverageDoc()
	if err != nil {
		return err
	}
	return os.WriteFile(r.path(coverageDoc), []byte(doc), 0o644)
}

func (r Repo) checkCoverageDoc() ([]string, error) {
	want, err := r.CoverageDoc()
	if err != nil {
		return nil, err
	}
	got, err := os.ReadFile(r.path(coverageDoc))
	if errors.Is(err, fs.ErrNotExist) || string(got) != want {
		return []string{coverageDoc + " is out of date: run nexus-dev coverage"}, nil
	}
	return nil, err
}

func snake(name string) string {
	var b strings.Builder
	for i, c := range name {
		if unicode.IsUpper(c) && i > 0 && !unicode.IsUpper(rune(name[i-1])) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(c))
	}
	return b.String()
}

func (r Repo) modulePath() (string, error) {
	data, err := os.ReadFile(r.path("go.mod"))
	if err != nil {
		return "", err
	}
	module, ok := strings.CutPrefix(strings.SplitN(string(data), "\n", 2)[0], "module ")
	if !ok {
		return "", errors.New("go.mod doesn't start with a module line")
	}
	return strings.TrimSpace(module), nil
}

// NewOperation creates a handler and test for an operation, and returns the files it made. The
// handler answers "not implemented", so the service's behavior doesn't change until someone
// fills it in and declares it.
func (r Repo) NewOperation(service, name string) ([]string, error) {
	ops, err := r.apiOperations(service)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(ops, func(o operation) bool { return o.name == name })
	if i < 0 {
		return nil, fmt.Errorf("%s isn't an operation in the %s API", name, service)
	}
	op := ops[i]
	dir := filepath.Join(r.servicesDir(), service)
	source, err := parseGo(dir, false)
	if err != nil {
		return nil, err
	}
	if _, exists := serviceMethods(source)[name]; exists {
		return nil, fmt.Errorf("%s already has a handler", name)
	}
	module, err := r.modulePath()
	if err != nil {
		return nil, err
	}
	base := filepath.Join(dir, "op_"+snake(name))
	files := map[string]string{
		base + ".go":      handlerTemplate(service, module, op),
		base + "_test.go": testTemplate(service, module, op),
	}
	created := sortedKeys(files)
	for _, path := range created {
		if _, err := os.Stat(path); err == nil {
			return nil, fmt.Errorf("%s already exists", path)
		}
	}
	for _, path := range created {
		src, err := format.Source([]byte(files[path]))
		if err != nil {
			return nil, fmt.Errorf("format %s: %w", path, err)
		}
		if err := os.WriteFile(path, src, 0o644); err != nil {
			return nil, err
		}
	}
	return created, nil
}

func handlerTemplate(service, module string, op operation) string {
	return fmt.Sprintf(`package %[1]s

import (
	"context"

	gen %[2]q
	%[3]q
)

// %[4]s isn't implemented yet. To add it, write its behavior here, add it to
// conformance.json with the tests that prove it, and run nexus-dev coverage.
func (s *Service) %[4]s(_ context.Context, _ *gen.%[5]s) (*gen.%[6]s, error) {
	return nil, awsjson.NotImplemented(gen.TargetPrefix, %[4]q)
}
`, service, module+"/providers/aws/generated/"+service, module+"/providers/aws/protocols/awsjson", op.name, op.input, op.output)
}

func testTemplate(service, module string, op operation) string {
	return fmt.Sprintf(`package %[1]s

import (
	"context"
	"errors"
	"net/http"
	"testing"

	gen %[2]q
	%[3]q
)

// Replace this test when %[4]s gets real behavior.
func Test%[4]sIsNotImplementedYet(t *testing.T) {
	_, err := New().%[4]s(context.Background(), &gen.%[5]s{})
	var e *awsjson.Error
	if !errors.As(err, &e) || e.Status != http.StatusNotImplemented {
		t.Fatalf("err = %%v", err)
	}
}
`, service, module+"/providers/aws/generated/"+service, module+"/providers/aws/protocols/awsjson", op.name, op.input)
}
