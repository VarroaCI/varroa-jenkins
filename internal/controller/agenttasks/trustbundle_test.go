package agenttasks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// bundleServer is an API server with one trust bundle. It answers over HTTP,
// because client-go builds the error of a version that is not served from the
// HTTP answer, and a fake client does not.
type bundleServer struct {
	served []string
	// statusBody selects a Status body for a path that is not served. The other
	// form is plain text.
	statusBody bool
	fail       int
	stored     map[string]any
	writes     []string
}

func (s *bundleServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	rest, _ := strings.CutPrefix(r.URL.Path, "/apis/certificates.k8s.io/")
	version, path, _ := strings.Cut(rest, "/")
	if !slices.Contains(s.served, version) {
		if s.statusBody {
			reply(http.StatusNotFound, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure,
				Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound, Message: "the server could not find the requested resource"})
			return
		}
		http.NotFound(w, r)
		return
	}
	if s.fail != 0 {
		reply(s.fail, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure,
			Reason: metav1.StatusReasonForbidden, Code: int32(s.fail), Message: "no access"})
		return
	}
	const object = "clustertrustbundles/atenet-token-exchange-ca"
	switch {
	case r.Method == http.MethodGet && path == object && s.stored == nil:
		status := apierrors.NewNotFound(schema.GroupResource{Group: "certificates.k8s.io", Resource: "clustertrustbundles"}, "atenet-token-exchange-ca").Status()
		status.TypeMeta = metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}
		reply(http.StatusNotFound, status)
		return
	case r.Method == http.MethodGet && path == object:
		s.stored["apiVersion"] = "certificates.k8s.io/" + version
	case r.Method == http.MethodPost && path == "clustertrustbundles", r.Method == http.MethodPut && path == object:
		s.writes = append(s.writes, r.Method+" "+version)
		s.stored = nil
		if err := json.NewDecoder(r.Body).Decode(&s.stored); err != nil || s.stored["apiVersion"] != "certificates.k8s.io/"+version {
			reply(http.StatusBadRequest, map[string]any{})
			return
		}
	default:
		http.Error(w, "unexpected request", http.StatusMethodNotAllowed)
		return
	}
	reply(http.StatusOK, s.stored)
}

func (s *bundleServer) apply(t *testing.T, pem string) (bool, error) {
	t.Helper()
	srv := httptest.NewServer(s)
	defer srv.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return ApplyTrustBundle(context.Background(), client, []byte(pem))
}

func (s *bundleServer) text() any {
	spec, _ := s.stored["spec"].(map[string]any)
	return spec["trustBundle"]
}

func storedBundle(pem string) map[string]any {
	return map[string]any{
		"kind":     "ClusterTrustBundle",
		"metadata": map[string]any{"name": "atenet-token-exchange-ca", "resourceVersion": "7", "labels": map[string]any{"owner": "administrator"}},
		"spec":     map[string]any{"trustBundle": pem},
	}
}

// TestApplyTrustBundleVersions proves that the writer uses the version that the
// API server serves, and v1 when it serves both.
func TestApplyTrustBundleVersions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		served []string
		use    string
	}{
		{"only v1", []string{"v1"}, "v1"},
		{"only v1beta1", []string{"v1beta1"}, "v1beta1"},
		{"both", []string{"v1", "v1beta1"}, "v1"},
	} {
		for _, statusBody := range []bool{false, true} {
			s := &bundleServer{served: tc.served, statusBody: statusBody}
			for _, step := range []struct {
				pem    string
				wrote  bool
				writes []string
			}{
				{"first", true, []string{"POST " + tc.use}},
				{"first", false, []string{"POST " + tc.use}},
				{"second", true, []string{"POST " + tc.use, "PUT " + tc.use}},
			} {
				wrote, err := s.apply(t, step.pem)
				if err != nil || wrote != step.wrote || s.text() != step.pem || !slices.Equal(s.writes, step.writes) {
					t.Errorf("%s, text %s: wrote %v, %v; writes %v; stored %v", tc.name, step.pem, wrote, err, s.writes, s.stored)
				}
			}
		}
	}
}

// TestApplyTrustBundleReplacesAnExistingObject proves that an object of another
// writer gets the CA and keeps its metadata.
func TestApplyTrustBundleReplacesAnExistingObject(t *testing.T) {
	for _, version := range []string{"v1", "v1beta1"} {
		s := &bundleServer{served: []string{version}, stored: storedBundle("other")}
		wrote, err := s.apply(t, "ca")
		if err != nil || !wrote || s.text() != "ca" || !slices.Equal(s.writes, []string{"PUT " + version}) {
			t.Errorf("%s: wrote %v, %v; writes %v", version, wrote, err, s.writes)
		}
		meta, _ := s.stored["metadata"].(map[string]any)
		if meta["resourceVersion"] != "7" || meta["labels"] == nil {
			t.Errorf("%s: metadata = %v", version, meta)
		}
	}
}

// TestApplyTrustBundleErrors proves that no error causes a write, and that an
// error of a served version does not select the next version.
func TestApplyTrustBundleErrors(t *testing.T) {
	for _, statusBody := range []bool{false, true} {
		s := &bundleServer{statusBody: statusBody}
		if wrote, err := s.apply(t, "ca"); err == nil || wrote || !strings.Contains(err.Error(), "serves no known version of ClusterTrustBundle in certificates.k8s.io: [v1 v1beta1]") {
			t.Errorf("no version: %v, %v", wrote, err)
		}
	}
	s := &bundleServer{served: []string{"v1", "v1beta1"}, fail: http.StatusForbidden}
	if wrote, err := s.apply(t, "ca"); !apierrors.IsForbidden(err) || wrote || !strings.Contains(err.Error(), "certificates.k8s.io/v1: read") || len(s.writes) != 0 {
		t.Errorf("forbidden: %v, %v", wrote, err)
	}
}
