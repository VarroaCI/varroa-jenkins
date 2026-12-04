package wakeserver

import (
	"net/http"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// TestServerTargetIsSameOriginPath checks that a protocol-relative request
// path renders a target with exactly one leading slash.
func TestServerTargetIsSameOriginPath(t *testing.T) {
	cr := wakeController("ci", "team-a", v1alpha1.ControllerPhaseProvisioning, "Running", false)
	srv := &Server{Lister: stubLister{[]*v1alpha1.Controller{cr}}, Waker: &stubWaker{}, RootDomain: func() string { return "example.com" }}

	rec := serve(t, srv, "http://ci.example.com//evil.example/x", "text/html")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `var targetURL = "/evil.example/x";`) {
		t.Errorf("target not collapsed to one slash in body")
	}
	if strings.Contains(body, `var targetURL = "//`) {
		t.Errorf("protocol-relative target rendered")
	}
}
