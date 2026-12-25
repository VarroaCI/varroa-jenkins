package bundle

import (
	"context"
	"maps"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/metric/noop"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// TestVariables_RoundTripOrRefused pins that a variable set reads back as it
// was written, except the outer space, or that the compose refuses it.
func TestVariables_RoundTripOrRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		vars    Variables
		want    Variables
		refused string
		hidden  bool // refused, with no text of the name in the error
	}{
		"plain":               {vars: Variables{"a": "one", "b": "two"}, want: Variables{"a": "one", "b": "two"}},
		"colon and hash":      {vars: Variables{"a": "x: y #z", "b": "#336699"}, want: Variables{"a": "x: y #z", "b": "#336699"}},
		"quotes":              {vars: Variables{"a": `"q"`}, want: Variables{"a": `"q"`}},
		"empty value":         {vars: Variables{"a": ""}, want: Variables{"a": ""}},
		"outer space":         {vars: Variables{"a": " x "}, want: Variables{"a": "x"}},
		"trailing line break": {vars: Variables{"a": "x\n", "b": "y\r\n"}, want: Variables{"a": "x", "b": "y"}},
		"two lines":           {vars: Variables{"a": "sec\nret"}, refused: "a"},
		"second variable":     {vars: Variables{"a": "sec\nb: ret", "b": "1"}, refused: "a"},
		"carriage return":     {vars: Variables{"a": "sec\rret"}, refused: "a"},
		"line separator":      {vars: Variables{"a": "sec\u2028ret"}, refused: "a"},
		"name with colon":     {vars: Variables{"a:b": "secret", "a": "1"}, hidden: true},
		"name with hash":      {vars: Variables{"#a": "secret"}, refused: "#a"},
		"name with space":     {vars: Variables{" a": "secret"}, refused: " a"},
		"name with break":     {vars: Variables{"sec\nret": "secret"}, hidden: true},
		"name with return":    {vars: Variables{"sec\rret": "sec\nret"}, hidden: true},
		"value in a name":     {vars: Variables{"password:secret": ""}, hidden: true},
	} {
		t.Run(name, func(t *testing.T) {
			res := ValidateContent("", "", "", "", tt.vars)
			if tt.refused != "" || tt.hidden {
				want := `variable "` + tt.refused + `"`
				if tt.hidden {
					want = "a variable name of the bundle or of a catalog item has a colon or a line break"
				}
				if res.Valid || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], want) {
					t.Fatalf("valid = %t, errors = %q, want one error with %q", res.Valid, res.Errors, want)
				}
				if strings.Contains(res.Errors[0], "sec") || strings.Contains(res.Errors[0], "ret") {
					t.Errorf("error %q quotes the value", res.Errors[0])
				}
				return
			}
			if !res.Valid {
				t.Fatalf("errors = %q, want none", res.Errors)
			}
			if got := ParseVariables(FormatVariables(tt.vars)); !maps.Equal(got, tt.want) {
				t.Errorf("read back %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatVariables_SortedByName(t *testing.T) {
	if got := FormatVariables(Variables{"c": "3", "a": "1", "b": "2"}); got != "a: 1\nb: 2\nc: 3" {
		t.Errorf("FormatVariables = %q", got)
	}
}

// TestCompose_ItemDefaultCannotChangeASpecVariable pins that no form of a
// catalog default replaces a variable that the bundle sets.
func TestCompose_ItemDefaultCannotChangeASpecVariable(t *testing.T) {
	for name, tt := range map[string]struct {
		variable v1alpha1.CatalogVariable
		refused  bool
	}{
		"same name":            {v1alpha1.CatalogVariable{Name: "color", Default: "item"}, false},
		"value with two lines": {v1alpha1.CatalogVariable{Name: "size", Default: "1\ncolor: item"}, true},
		"name with a colon":    {v1alpha1.CatalogVariable{Name: "color:x", Default: "item"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeItemLookup{items: map[string]*v1alpha1.CatalogItem{"ns/theme": {
				Spec:   v1alpha1.CatalogItemSpec{Type: v1alpha1.CatalogItemJCasC, Variables: []v1alpha1.CatalogVariable{tt.variable}},
				Status: v1alpha1.CatalogItemStatus{Content: "jenkins:\n  systemMessage: \"${color}\"\n", Valid: true},
			}}}
			result, err := NewComposer(f, nil, "", "").Compose(context.Background(), "ns", &v1alpha1.ComposedBundleSpec{
				Inputs:    []v1alpha1.ComposedInput{itemRef("theme")},
				Variables: map[string]string{"color": "bundle"},
			}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if refused := len(result.Errors) > 0; refused != tt.refused {
				t.Fatalf("errors = %q, want refused = %t", result.Errors, tt.refused)
			}
			if tt.refused {
				return
			}
			vars := ParseVariables(FormatVariables(result.Materialized.Variables))
			if got := ResolveVars(result.Materialized.JenkinsYAML, vars); !strings.Contains(got, "systemMessage: bundle") {
				t.Errorf("resolved = %q, want the value of the bundle", got)
			}
		})
	}
}

// TestMaterializeDir_VariablesFile pins the format of a variable file.
func TestMaterializeDir_VariablesFile(t *testing.T) {
	for name, tt := range map[string]struct {
		file string
		want Variables
		line string
	}{
		"lines":               {file: "---\n# note\na: one\n  # note\nb: x: y\r\n", want: Variables{"a": "one", "b": "x: y"}},
		"nested below a key":  {file: "vars: # note\n  a: one\n  b: two\n", want: Variables{"vars": "# note", "a": "one", "b": "two"}},
		"block":               {file: "a: |\n  secret\n  b: 2\nb: 1\n", line: "line 2 "},
		"block of pairs":      {file: "b: 1\na: |\n  b: secret\n", line: "line 3 "},
		"folded value":        {file: "a: one\n  secret\n", line: "line 2 "},
		"no indent":           {file: "a: one\nsecret\n", line: "line 2 "},
		"comment with CRLF":   {file: "# note\r\na: one\r\n", want: Variables{"a": "one"}},
		"return in a comment": {file: "a: one\n# secret\rcolor: blue\n", line: "line 2 "},
		"return in a name":    {file: "a: one\nsecret\rprivate: last\n", line: "line 2 "},
		"return in a value":   {file: "secret: one\rprivate\n", line: "line 1 "},
		"list":                {file: "a:\n  - secret\n", line: "line 2 "},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "bundle.yaml", "id: t\nversion: \"1\"\napiVersion: \"1\"\njcasc:\n  - jenkins.yaml\nvariables:\n  - vars.yaml\n")
			writeFile(t, dir, "jenkins.yaml", "jenkins: {}\n")
			writeFile(t, dir, "vars.yaml", tt.file)
			mat, err := NewResolver(noop.NewMeterProvider(), t.TempDir()).materializeDir(dir)
			if tt.line != "" {
				if err == nil || !strings.Contains(err.Error(), "variables file vars.yaml: "+tt.line) || strings.Contains(err.Error(), "secret") {
					t.Fatalf("error = %v, want one that names %q and quotes no text", err, tt.line)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(mat.Variables, tt.want) {
				t.Errorf("variables = %q, want %q", mat.Variables, tt.want)
			}
		})
	}
}
