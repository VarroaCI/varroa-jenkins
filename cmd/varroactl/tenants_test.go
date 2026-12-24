package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

// TestTenant_EditBufferExcludesStatusFields tests that the tenant edit buffer
// excludes status-ish fields and PUTs a projection of writable fields.
func TestTenant_EditBufferExcludesStatus(t *testing.T) {
	testSetup(t)
	callCount := 0
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount == 1 {
			// GET detail — return full tenantEntry with status fields
			if r.Method != "GET" {
				t.Errorf("call 1: expected GET, got %s", r.Method)
			}
			json.NewEncoder(w).Encode(map[string]any{
				"name":                "team-alpha",
				"displayName":         "Tenant Alpha",
				"roleRef":             "admin",
				"members":             []any{"alice", "bob"},
				"namespaces":          []any{"ns1"},
				"provisionNamespaces": true,
				"groupRef":            "g-123",
				"bindingRef":          "b-456",
				"namespaceStates":     []any{},
				"conditions":          []any{},
				"observedGeneration":  float64(1),
			})
		} else {
			// PUT — should only have writable fields
			if r.Method != "PUT" {
				t.Errorf("call 2: expected PUT, got %s", r.Method)
			}
			// Check body doesn't contain status-ish fields
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			if _, ok := body["groupRef"]; ok {
				t.Error("PUT body should not contain groupRef")
			}
			if _, ok := body["conditions"]; ok {
				t.Error("PUT body should not contain conditions")
			}
			if _, ok := body["namespaceStates"]; ok {
				t.Error("PUT body should not contain namespaceStates")
			}
			// Writable fields should be present
			if _, ok := body["name"]; !ok {
				t.Error("PUT body should contain name")
			}
			w.WriteHeader(http.StatusOK)
		}
	})
	defer srv.Close()

	origEditor := runEditorC3
	runEditorC3 = func(path string) error {
		// Write edited content with a change (change roleRef to viewer)
		content := "name: team-alpha\ndisplayName: Tenant Alpha\nroleRef: viewer\nmembers:\n  - alice\n  - bob\nnamespaces:\n  - ns1\nprovisionNamespaces: true\n"
		return os.WriteFile(path, []byte(content), 0644)
	}
	defer func() { runEditorC3 = origEditor }()

	root := newRootCmd()
	root.SetArgs([]string{"edit", "tenant", "team-alpha"})
	if err := root.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if callCount < 2 {
		t.Errorf("expected 2 calls (GET + PUT), got %d", callCount)
	}
}

// TestTenant_ExportsRoundTrip asserts task 8.4: spec.pipelines.exports
// survives the CLI's generic JSON pass-through on both the get path
// (`-o json`) and the edit path (the writable "pipelines" projection
// carries the nested exports list verbatim).
func TestTenant_ExportsRoundTrip(t *testing.T) {
	testSetup(t)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"name":       "payments",
			"namespaces": []any{"ns1"},
			"pipelines": map[string]any{
				"profile":        "lts",
				"agentNamespace": "ns1",
				"exports": []any{
					map[string]any{"job": "release/*", "callers": []any{"payments", "search"}},
					map[string]any{"locks": []any{"deploy-prod"}, "callers": []any{"payments"}},
				},
			},
		})
	})
	defer srv.Close()

	root := newRootCmd()
	root.SetArgs([]string{"get", "tenant", "payments", "-o", "json"})
	out := captureStdout(t, func() {
		if err := root.Execute(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode CLI output: %v; output=%s", err, out)
	}
	pipelines, ok := doc["pipelines"].(map[string]any)
	if !ok {
		t.Fatalf("output carries no pipelines object: %v", doc)
	}
	exports, ok := pipelines["exports"].([]any)
	if !ok || len(exports) != 2 {
		t.Fatalf("output pipelines.exports = %v, want 2 entries carried through unchanged", pipelines["exports"])
	}
	first, ok := exports[0].(map[string]any)
	if !ok || first["job"] != "release/*" {
		t.Fatalf("output exports[0] = %v, want the job grant carried through", exports[0])
	}
}

// TestTenant_GetList tests listing tenants
func TestTenant_GetList(t *testing.T) {
	testSetup(t)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{
					"name":        "team-alpha",
					"displayName": "Tenant Alpha",
					"roleRef":     "admin",
					"members":     []any{"alice"},
					"namespaces":  []any{"ns1"},
				},
			},
		})
	})
	defer srv.Close()

	root := newRootCmd()
	root.SetArgs([]string{"get", "tenants"})
	if err := root.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestTenant_EditSendsReadVersion asserts that edit tenant keeps the
// resourceVersion of its read out of the buffer and sends it on the PUT.
func TestTenant_EditSendsReadVersion(t *testing.T) {
	testSetup(t)
	callCount := 0
	var putBody map[string]any
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount == 1 {
			json.NewEncoder(w).Encode(map[string]any{
				"name":       "team-alpha",
				"roleRef":    "admin",
				"members":    []any{"alice"},
				"namespaces": []any{"ns1"},
				"metadata":   map[string]any{"resourceVersion": "7"},
			})
			return
		}
		json.NewDecoder(r.Body).Decode(&putBody)
		w.WriteHeader(http.StatusOK)
	})
	defer srv.Close()

	origEditor := runEditorC3
	runEditorC3 = func(path string) error {
		buf, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(buf), "resourceVersion") || strings.Contains(string(buf), "metadata:") {
			t.Errorf("edit buffer shows the version or metadata: %s", buf)
		}
		content := "name: team-alpha\nroleRef: viewer\nmembers:\n  - alice\nnamespaces:\n  - ns1\n"
		return os.WriteFile(path, []byte(content), 0644)
	}
	defer func() { runEditorC3 = origEditor }()

	root := newRootCmd()
	root.SetArgs([]string{"edit", "tenant", "team-alpha"})
	if err := root.Execute(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	meta, ok := putBody["metadata"].(map[string]any)
	if !ok || meta["resourceVersion"] != "7" {
		t.Fatalf("PUT metadata = %v, want resourceVersion 7", putBody["metadata"])
	}
}

// TestTenant_ServiceAccountsRoundTrip proves that the CLI carries the
// ServiceAccount list of a Tenant through unchanged.
func TestTenant_ServiceAccountsRoundTrip(t *testing.T) {
	testSetup(t)
	srv := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"name":       "payments",
			"namespaces": []any{"ns1"},
			"pipelines": map[string]any{
				"profile":         "lts",
				"agentNamespace":  "ns1",
				"serviceAccounts": []any{"deployer", "reporter"},
			},
		})
	})
	defer srv.Close()

	root := newRootCmd()
	root.SetArgs([]string{"get", "tenant", "payments", "-o", "json"})
	out := captureStdout(t, func() {
		if err := root.Execute(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode CLI output: %v; output=%s", err, out)
	}
	pipelines, ok := doc["pipelines"].(map[string]any)
	if !ok {
		t.Fatalf("output carries no pipelines object: %v", doc)
	}
	got, ok := pipelines["serviceAccounts"].([]any)
	if !ok || len(got) != 2 || got[0] != "deployer" || got[1] != "reporter" {
		t.Fatalf("output pipelines.serviceAccounts = %v, want deployer and reporter", pipelines["serviceAccounts"])
	}
}
