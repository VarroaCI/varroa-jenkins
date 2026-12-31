package recordstore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// runsReadPattern matches a SQL statement that reads the runs table.
var runsReadPattern = regexp.MustCompile(`(?i)\b(from|join)\s+varroa\.runs\b`)

// historyRuleIdents names the SQL fragments that hold the history rule or
// an explicit status filter. A declaration that uses one of them is safe.
var historyRuleIdents = map[string]bool{
	"historyRunSQL":             true,
	"historyRunRunSQL":          true,
	"notDuplicateRunSQL":        true,
	"newestCountedRunSQL":       true,
	"newestCountedRunBeforeSQL": true,
	"overviewScopedCTE":         true,
}

// runsReadsKeepingDuplicates lists each reader declaration that reads
// varroa.runs without the history rule, on purpose. The key is
// "<file>:<declaration>". The value is the reason.
var runsReadsKeepingDuplicates = map[string]string{
	"reader.go:GetRun":                        "one run by id; a DUPLICATE run stays visible to its own read",
	"reader.go:getRunWithoutIntent":           "one run by id; a DUPLICATE run stays visible to its own read",
	"reader.go:readRunRow":                    "one run by id; a DUPLICATE run stays visible to its own read",
	"reader.go:ListRuns":                      "a run list keeps every row, including DUPLICATE runs",
	"reader_runs_across.go:ListRunsAcross":    "a run list keeps every row, including DUPLICATE runs",
	"reader_search.go:searchRuns":             "a search keeps every row, including DUPLICATE runs",
	"reader_downstream.go:ListDownstreamRuns": "a run list keeps every row, including DUPLICATE runs",
	"reader_testcases.go:ListTestCaseHistory": "an outcome list with one row per run; the spec sets no rate",
	"reader_notes.go:ListJobNotes":            "a primary-key join that reads the build number of a noted run",
	"reader_run_groups.go:RunGroups":          "reads by id the runs that the window CTE chose",
	"reader_secretuses.go:secretUsesSQL":      "a primary-key join that names the run of one event; it counts no run",
}

// runsReadVerdict reports whether node reads varroa.runs in a SQL string
// and whether it uses a history rule identifier.
func runsReadVerdict(node ast.Node) (reads, history bool) {
	ast.Inspect(node, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.BasicLit:
			if v.Kind == token.STRING {
				text, err := strconv.Unquote(v.Value)
				if err != nil {
					text = v.Value
				}
				if runsReadPattern.MatchString(text) {
					reads = true
				}
			}
		case *ast.Ident:
			if historyRuleIdents[v.Name] {
				history = true
			}
		}
		return true
	})
	return reads, history
}

// isPgReaderMethod reports whether fn has the receiver *pgReader.
func isPgReaderMethod(fn *ast.FuncDecl) bool {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return false
	}
	star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	ident, ok := star.X.(*ast.Ident)
	return ok && ident.Name == "pgReader"
}

// TestRunsReadersApplyTheHistoryRule holds the history rule for every
// reader of varroa.runs in the BFF read path. A declaration that reads the
// table names a history predicate, or it is listed with a reason.
func TestRunsReadersApplyTheHistoryRule(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	fset := token.NewFileSet()
	seen := make(map[string]bool, len(runsReadsKeepingDuplicates))
	scanned := 0

	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		readerFile := strings.HasPrefix(name, "reader") || strings.HasPrefix(name, "dependencies")

		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if isPgReaderMethod(d) && !readerFile {
					t.Errorf("%s: *pgReader method %s lives outside the reader files", name, d.Name.Name)
				}
				if !readerFile {
					continue
				}
				scanned++
				checkRunsReadDecl(t, name, d.Name.Name, d, seen)
			case *ast.GenDecl:
				if !readerFile {
					continue
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, id := range vs.Names {
						scanned++
						checkRunsReadDecl(t, name, id.Name, vs, seen)
					}
				}
			}
		}
	}

	if scanned == 0 {
		t.Fatal("the scan found no reader declaration")
	}
	for key := range runsReadsKeepingDuplicates {
		if !seen[key] {
			t.Errorf("stale entry %q in runsReadsKeepingDuplicates: no such reader reads varroa.runs", key)
		}
	}
}

// checkRunsReadDecl applies the rule to one declaration of a reader file.
func checkRunsReadDecl(t *testing.T, file, name string, node ast.Node, seen map[string]bool) {
	t.Helper()
	key := file + ":" + name
	reads, history := runsReadVerdict(node)
	_, listed := runsReadsKeepingDuplicates[key]
	switch {
	case !reads:
		return
	case history && listed:
		t.Errorf("%s uses the history rule; remove the entry", key)
	case history:
		return
	case listed:
		seen[key] = true
	default:
		t.Errorf("%s reads varroa.runs without the history rule; add historyRunSQL, or name it in runsReadsKeepingDuplicates with the reason", key)
	}
}

// TestRunsReadVerdict checks the scanner on three small declarations.
func TestRunsReadVerdict(t *testing.T) {
	t.Parallel()

	const src = `package recordstore

const plainRead = "SELECT 1 FROM varroa.runs WHERE x"
const historyRead = "SELECT 1 FROM varroa.runs WHERE x AND " + historyRunSQL
const otherTable = "SELECT 1 FROM varroa.run_intents WHERE x"
`
	file, err := parser.ParseFile(token.NewFileSet(), "verdict.go", src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := map[string][2]bool{
		"plainRead":   {true, false},
		"historyRead": {true, true},
		"otherTable":  {false, false},
	}
	found := 0
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				t.Fatalf("unexpected spec %T", spec)
			}
			name := vs.Names[0].Name
			exp, ok := want[name]
			if !ok {
				t.Fatalf("unexpected declaration %s", name)
			}
			reads, history := runsReadVerdict(vs)
			if reads != exp[0] || history != exp[1] {
				t.Errorf("%s: got reads=%v history=%v, want reads=%v history=%v", name, reads, history, exp[0], exp[1])
			}
			found++
		}
	}
	if found != len(want) {
		t.Fatalf("checked %d declarations, want %d", found, len(want))
	}
}
