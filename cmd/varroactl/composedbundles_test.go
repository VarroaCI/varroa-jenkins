package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// ---------------------------------------------------------------------------
// Bundle validation and action tests (6.4)
// ---------------------------------------------------------------------------

func TestBundle_ValidateBareSpec(t *testing.T) {
	testSetup(t)
	var body map[string]any
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = fmt.Fprint(w, `{"valid":true}`)
	})
	defer srv.Close()

	tmp := tempFile(t, "spec.yaml", "replicas: 3\nitems:\n  - item1\n")
	root := newRootCmd()
	root.SetArgs([]string{"validate", "bundle", "-f", tmp})
	if err := root.Execute(); err != nil {
		t.Fatalf("validate bundle failed: %v", err)
	}
	if body == nil || body["replicas"] != float64(3) {
		t.Errorf("expected bare spec passthrough, got %v", body)
	}
}

func TestBundle_ValidateCRUnwrap(t *testing.T) {
	testSetup(t)
	var body map[string]any
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = fmt.Fprint(w, `{"valid":true}`)
	})
	defer srv.Close()

	tmp := tempFile(t, "cr.yaml", "apiVersion: v1\nkind: ComposedBundle\nmetadata:\n  name: test\nspec:\n  replicas: 3\n")
	root := newRootCmd()
	root.SetArgs([]string{"validate", "bundle", "-f", tmp})
	if err := root.Execute(); err != nil {
		t.Fatalf("validate bundle CR failed: %v", err)
	}
	if body == nil || body["replicas"] != float64(3) {
		t.Errorf("expected spec extraction, got %v", body)
	}
}

func TestBundle_ValidateCRWithoutSpec(t *testing.T) {
	testSetup(t)
	tmp := tempFile(t, "cr.yaml", "apiVersion: v1\nkind: ComposedBundle\nmetadata:\n  name: test\n")
	root := newRootCmd()
	root.SetArgs([]string{"validate", "bundle", "-f", tmp})
	err := root.Execute()
	if err == nil {
		t.Fatal("expected error for CR without spec")
	}
	if !strings.Contains(err.Error(), "file is a CR but has no spec") {
		t.Errorf("expected 'no spec' error, got %v", err)
	}
}

func TestBundle_ValidateValidFalse(t *testing.T) {
	testSetup(t)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"valid":false,"errors":["item ref missing"]}`)
	})
	defer srv.Close()

	tmp := tempFile(t, "spec.yaml", "replicas: 3\n")
	root := newRootCmd()
	root.SetArgs([]string{"validate", "bundle", "-f", tmp})
	err := root.Execute()
	if err == nil {
		t.Fatal("expected error for valid:false")
	}
}

func TestBundle_PreviewRequiresN(t *testing.T) {
	testSetup(t)
	root := newRootCmd()
	root.SetArgs([]string{"preview", "bundle", "-f", "/dev/null"})
	err := root.Execute()
	if err == nil {
		t.Fatal("expected usage error for missing -n")
	}
}

// previewBundleBody is a preview answer that fills each list once. A value
// under the wrong heading, or printed two times, changes the output. The text
// form does not decode pipelineTemplates, so a structured output that prints
// the decoded struct loses that field.
const previewBundleBody = `{"jenkinsYaml":"jenkins: {}","missing":["gone"],"drifted":["moved"],` +
	`"warnings":["warn-1"],"unresolvedVariables":["VAR_1"],"errors":["err-1"],` +
	`"pinPreflight":{"conflicts":[{"artifactId":"git","bundleVersion":"5.0.0","setVersion":"5.7.0"}],` +
	`"missing":[{"artifactId":"extra","bundleVersion":"1.2"}]},` +
	`"pipelineTemplates":[{"name":"build","version":"1.0.0"}]}`

// runPreviewBundleCLI runs `preview bundle` against a server that answers body.
// It returns the standard output, the standard error, and the exit code.
func runPreviewBundleCLI(t *testing.T, body string, extra ...string) (string, string, int) {
	t.Helper()
	testSetup(t)
	srv := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, body)
	})
	defer srv.Close()

	args := append([]string{"preview", "bundle", "-n", "ns1", "-f", tempFile(t, "spec.yaml", "inputs: []\n")}, extra...)
	var code int
	var stdout string
	stderr := captureStderrOf(t, func() {
		stdout = captureStdout(t, func() { code = run(args) })
	})
	return stdout, stderr, code
}

func TestBundle_PreviewSections(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		want     string
		wantCode int
	}{
		{
			name: "each list has its own heading",
			body: previewBundleBody,
			want: "--- jenkins.yaml ---\njenkins: {}\n" +
				"Missing:\n  - gone\nDrifted:\n  - moved\n" +
				"Plugin Pin Conflicts:\n  - git 5.0.0 (plugin set: 5.7.0)\n" +
				"Plugins Not in the Plugin Set:\n  - extra 1.2\n" +
				"Errors:\n  - err-1\nWarnings:\n  - warn-1\nUnresolved Variables:\n  - VAR_1\n",
			wantCode: 1,
		},
		{
			name:     "a compose error without content",
			body:     `{"jenkinsYaml":"","missing":[],"drifted":[],"warnings":[],"unresolvedVariables":[],"errors":["compose error: x"]}`,
			want:     "Errors:\n  - compose error: x\n",
			wantCode: 1,
		},
		{
			name: "warnings and unresolved variables are not errors",
			body: `{"warnings":["warn-1"],"unresolvedVariables":["VAR_1"]}`,
			want: "Warnings:\n  - warn-1\nUnresolved Variables:\n  - VAR_1\n",
		},
		{
			name: "a pin conflict is not an error",
			body: `{"errors":[],"pinPreflight":{"conflicts":[{"artifactId":"git","bundleVersion":"","setVersion":"5.7.0"}],"missing":[]}}`,
			want: "Plugin Pin Conflicts:\n  - git (plugin set: 5.7.0)\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, code := runPreviewBundleCLI(t, tt.body)
			if stdout != tt.want {
				t.Errorf("stdout:\n%s\nwant:\n%s", stdout, tt.want)
			}
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			wantStderr := ""
			if tt.wantCode != 0 {
				wantStderr = "Error: preview failed\n"
			}
			if stderr != wantStderr {
				t.Errorf("stderr = %q, want %q", stderr, wantStderr)
			}
		})
	}
}

// TestBundle_PreviewStructuredOutput checks that json and yaml carry the whole
// answer, and that they give the same exit code as the text form.
func TestBundle_PreviewStructuredOutput(t *testing.T) {
	var want map[string]any
	if err := json.Unmarshal([]byte(previewBundleBody), &want); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			stdout, _, code := runPreviewBundleCLI(t, previewBundleBody, "-o", format)
			if isJSON := json.Valid([]byte(stdout)); isJSON != (format == "json") {
				t.Errorf("stdout is JSON = %t for -o %s:\n%s", isJSON, format, stdout)
			}
			var got map[string]any
			if err := yaml.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("parse stdout: %v\n%s", err, stdout)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("payload = %v, want %v", got, want)
			}
			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}

			if _, _, code := runPreviewBundleCLI(t, `{"warnings":["warn-1"]}`, "-o", format); code != 0 {
				t.Errorf("exit code without errors = %d, want 0", code)
			}
		})
	}
}

func TestBundle_Pause(t *testing.T) {
	testSetup(t)
	var (
		path   string
		method string
	)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		path, method = r.URL.Path, r.Method
		_, _ = fmt.Fprint(w, `{"status":"paused"}`)
	})
	defer srv.Close()

	root := newRootCmd()
	root.SetArgs([]string{"pause", "bundle", "ns1/b1"})
	if err := root.Execute(); err != nil {
		t.Fatalf("pause bundle failed: %v", err)
	}
	if !strings.HasSuffix(path, "/api/v1/clusters/core/composedbundles/ns1/b1/pause") {
		t.Errorf("expected /api/v1/clusters/core/composedbundles/ns1/b1/pause, got %s", path)
	}
	if method != "POST" {
		t.Errorf("expected POST, got %s", method)
	}
}

func TestBundle_Resume(t *testing.T) {
	testSetup(t)
	var path string
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = fmt.Fprint(w, `{"status":"resumed"}`)
	})
	defer srv.Close()

	root := newRootCmd()
	root.SetArgs([]string{"resume", "bundle", "ns1/b1"})
	if err := root.Execute(); err != nil {
		t.Fatalf("resume bundle failed: %v", err)
	}
	if !strings.HasSuffix(path, "/api/v1/clusters/core/composedbundles/ns1/b1/resume") {
		t.Errorf("expected /api/v1/clusters/core/composedbundles/ns1/b1/resume, got %s", path)
	}
}

func TestBundle_PausedColumn(t *testing.T) {
	// Paused=true
	item := map[string]any{
		"metadata": map[string]any{
			"name":      "b1",
			"namespace": "ns1",
			"annotations": map[string]any{
				"varroa.dev/rollout-paused": "true",
			},
		},
		"status": map[string]any{
			"phase":     "Ready",
			"itemCount": float64(3),
		},
	}
	cols := bundleColumns(item)
	if len(cols) < 5 || cols[4] != "true" {
		t.Errorf("expected PAUSED=true, got %v", cols)
	}

	// Paused=false (no annotation)
	item2 := map[string]any{
		"metadata": map[string]any{
			"name": "b2",
		},
		"status": map[string]any{
			"phase":     "Pending",
			"itemCount": float64(0),
		},
	}
	cols2 := bundleColumns(item2)
	if len(cols2) >= 5 && cols2[4] != "" {
		t.Errorf("expected PAUSED=\"\", got %q", cols2[4])
	}
}
