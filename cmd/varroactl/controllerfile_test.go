package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const (
	bundleDoc = "apiVersion: varroa.dev/v1alpha1\nkind: ComposedBundle\nmetadata:\n  name: ci-bundle\n  namespace: team-a\nspec:\n  inputs:\n  - itemRef:\n      name: theme\nstatus: {}\n"
	ctrlDoc   = "apiVersion: varroa.dev/v1alpha1\nkind: Controller\nmetadata:\n  name: ci\n  namespace: team-a\nspec:\n  composedBundleRef:\n    name: ci-bundle\n  version: 2.555.1\nstatus: {}\n"
)

// controllerFileCommands lists each command that sends a controller file.
var controllerFileCommands = [][]string{
	{"create", "controller", "-n", "team-a", "-f"},
	{"preflight", "-n", "team-a", "-f"},
	{"render", "-n", "team-a", "-f"},
}

// runControllerFile runs one command on a file with content. It returns the
// request body, or "" when the command sent no request.
func runControllerFile(t *testing.T, args []string, content string) (string, error) {
	t.Helper()
	testSetup(t)
	f := filepath.Join(t.TempDir(), "ci.yaml")
	if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var sent string
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	})
	defer srv.Close()
	root := newRootCmd()
	root.SetArgs(append(append([]string{}, args...), f))
	err := root.Execute()
	return sent, err
}

// A file that is not one Controller sends no request. The Download YAML file
// of the wizard with a new bundle is the first case.
func TestControllerFile_RefusesAnythingButOneController(t *testing.T) {
	cases := []struct{ name, content, want string }{
		{"bundle, then controller", bundleDoc + "---\n" + ctrlDoc, "kubectl apply -f"},
		{"controller, then bundle", ctrlDoc + "\n---\n" + bundleDoc, "kubectl apply -f"},
		{"separator with a comment", ctrlDoc + "--- # bundle\n" + bundleDoc, "kubectl apply -f"},
		{"one bundle", bundleDoc, "ComposedBundle"},
		{"kind in lower case", strings.Replace(ctrlDoc, "kind: Controller", "kind: controller", 1), `kind "controller", not "Controller"`},
		{"two objects with an end marker", ctrlDoc + "...\n---\n" + bundleDoc, "kubectl apply -f"},
		{"list document", "- a\n", "failed to parse YAML"},
		{"list after the controller", ctrlDoc + "---\n- a\n", "kubectl apply -f"},
		{"no object", "# only a comment\n---\n", "no Controller"},
		{"broken second document", ctrlDoc + "---\na: [\n", "failed to parse YAML"},
	}
	for _, args := range controllerFileCommands {
		for _, tc := range cases {
			t.Run(args[0]+"/"+tc.name, func(t *testing.T) {
				sent, err := runControllerFile(t, args, tc.content)
				if sent != "" {
					t.Errorf("sent a request with the body %s", sent)
				}
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("error = %v, want text %q", err, tc.want)
				}
			})
		}
	}
}

// stringForms holds values that a YAML round trip can change: a literal block
// that starts with a blank line, a folded block with a more-indented line, a
// long line, an anchor, a merge key, a quoted separator, and scalars of YAML 1.1.
var stringForms = `metadata:
  name: ci
  namespace: team-a
  annotations:
    literal: |

      a
    literalStrip: |-

      a
    literalKeep: |+
      a

    folded: >
      a
        b
      c
    long: "` + strings.Repeat("word ", 60) + `"
    plainLong: ` + strings.Repeat("word ", 60) + `end
    separator: "---"
    separatorInBlock: |
      a
      ---
      b
    separatorInQuotes: "a\n---\nb"
    escaped: "tab\there \u2028 \U0001F600"
    unicode: "h\u00e9"
spec:
  base: &base
    script: |

      echo one
  copy: *base
  merged:
    <<: *base
    extra: yes
  version: "2.10"
  octal: 010
  float: 2.10
  big: 12345678901234567890
  date: 2026-12-25
  flow: {a: [1, 'two', "three"], b: ~}
  1: number key
`

// The request body is byte for byte what yaml.Unmarshal of the Controller
// document gives, so no string of the file changes on its way.
func TestControllerFile_SendsOneController(t *testing.T) {
	cases := []struct {
		name, content string
		// document is the Controller document of content. Empty means content.
		document string
	}{
		{name: "plain", content: ctrlDoc},
		{name: "string forms", content: "apiVersion: varroa.dev/v1alpha1\nkind: Controller\n" + stringForms},
		{name: "string forms, CRLF", content: strings.ReplaceAll("kind: Controller\n"+stringForms, "\n", "\r\n")},
		{name: "string forms after empty documents", content: "# a\n---\n# b\n---\n{}\n--- # c\nkind: Controller\n" + stringForms, document: "kind: Controller\n" + stringForms},
		{name: "empty documents around it", content: "---\n# header\n---\n" + ctrlDoc + "---\n", document: ctrlDoc},
		{name: "end marker", content: "---\n" + ctrlDoc + "...\n"},
		{name: "duplicate key", content: ctrlDoc + "status: {phase: Running}\n"},
		{name: "no kind", content: strings.Replace(ctrlDoc, "kind: Controller\n", "", 1)},
		{name: "null kind", content: strings.Replace(ctrlDoc, "kind: Controller\n", "kind:\n", 1)},
		{name: "empty kind", content: strings.Replace(ctrlDoc, "kind: Controller\n", "kind: \"\"\n", 1)},
		{name: "json", content: `{"kind":"Controller","metadata":{"name":"ci","namespace":"team-a"},"spec":{"version":"2.555.1"}}`},
	}
	for _, args := range controllerFileCommands {
		for _, tc := range cases {
			t.Run(args[0]+"/"+tc.name, func(t *testing.T) {
				document := tc.document
				if document == "" {
					document = tc.content
				}
				var direct map[string]any
				if err := yaml.Unmarshal([]byte(document), &direct); err != nil {
					t.Fatal(err)
				}
				want, err := json.Marshal(direct)
				if err != nil {
					t.Fatal(err)
				}
				sent, err := runControllerFile(t, args, tc.content)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(sent, `"name":"ci"`) || sent != string(want) {
					t.Errorf("body = %s\nwant   %s", sent, want)
				}
			})
		}
	}
}

// A refused file is a usage error, so the exit code is 2.
func TestControllerFile_RefusalExitCode(t *testing.T) {
	testSetup(t)
	srv := testServer(t, func(http.ResponseWriter, *http.Request) {
		t.Error("a refused file sent a request")
	})
	defer srv.Close()
	for name, content := range map[string]string{
		"two objects":  bundleDoc + "---\n" + ctrlDoc,
		"another kind": bundleDoc,
		"no object":    "# only a comment\n",
	} {
		f := filepath.Join(t.TempDir(), "ci.yaml")
		if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range controllerFileCommands {
			full := append(append([]string{}, args...), f)
			if code := run(full); code != 2 {
				t.Errorf("%s, %s: exit code = %d, want 2", args[0], name, code)
			}
		}
	}
}
