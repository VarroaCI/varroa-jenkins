package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// twinLogBrood serves the member labels of member-b through Get, and answers
// the log reads with one line. A member object that a test does not list is
// not found.
type twinLogBrood struct {
	*selectorBrood
	logCalls int
}

func (b *twinLogBrood) ControllerLog(_ context.Context, _ string, _ bus.ControllersLogsRequest) (*bus.ControllersLogsResponse, error) {
	b.logCalls++
	return &bus.ControllersLogsResponse{Log: []byte("2026-12-04T05:00:00Z member line\n")}, nil
}

// selectorLogFixture returns a server for the caller sel-user. The core cluster
// has tenant/twin with tenant=a. The member controllers come from the test.
func selectorLogFixture(t *testing.T, member map[string]*v1alpha1.Controller) (*Server, *twinLogBrood) {
	t.Helper()
	core := &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant", Name: "twin", Labels: map[string]string{"tenant": "a"},
	}}
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "a"}}
	brood := &twinLogBrood{selectorBrood: &selectorBrood{replies: member}}
	srv := NewServer(&Dependencies{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Authorizer:   selectorAuthorizer(sel, core),
		Brood:        brood,
		TicketIssuer: newTicketIssuerForTest(t),
	})
	return srv, brood
}

// memberTwin is member-b/tenant/twin with the member's own labels, which do not
// match the selector. The core twin with the same name matches it.
var memberTwin = &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{
	Namespace: "tenant", Name: "twin", Labels: map[string]string{"tenant": "b"},
}}

// memberSolo is member-b/tenant/solo with labels that match the selector. The
// core cluster has no controller of that name.
var memberSolo = &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{
	Namespace: "tenant", Name: "solo", Labels: map[string]string{"tenant": "a"},
}}

var selectorMemberReplies = map[string]*v1alpha1.Controller{
	"member-b/tenant/twin": memberTwin,
	"member-b/tenant/solo": memberSolo,
}

// readLogs sends one log read of member-b/tenant/name, with the query, as the
// sel-user caller.
func readLogs(t *testing.T, srv *Server, name, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/clusters/member-b/controllers/tenant/"+name+"/logs"+query, nil).
		WithContext(authContext(&auth.Claims{Subject: "sel-user"}))
	w := httptest.NewRecorder()
	srv.handleControllerLogs(w, req, "member-b", "tenant", name)
	return w
}

// A member controller that shares its name with a matching core controller is
// refused on every log route. The member labels decide the check.
func TestControllerLogs_MemberSelectorUsesTheMemberLabels(t *testing.T) {
	srv, brood := selectorLogFixture(t, selectorMemberReplies)
	for _, query := range []string{"", "?previous=true", "?follow=true"} {
		w := readLogs(t, srv, "twin", query)
		if w.Code != http.StatusForbidden {
			t.Errorf("twin %q: status = %d, want 403: %s", query, w.Code, w.Body.String())
		}
	}
	if brood.logCalls != 0 {
		t.Errorf("a refused caller reached the member operator %d times", brood.logCalls)
	}
}

// A member controller with no core twin whose labels match is allowed on every
// log route.
func TestControllerLogs_MemberSelectorAllowsAMatchingMember(t *testing.T) {
	srv, brood := selectorLogFixture(t, selectorMemberReplies)
	if w := readLogs(t, srv, "solo", ""); w.Code != http.StatusOK {
		t.Errorf("solo one-shot: status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if brood.logCalls == 0 {
		t.Error("the matching member was not read")
	}
	if w := readLogs(t, srv, "solo", "?previous=true"); w.Code == http.StatusForbidden {
		t.Errorf("solo previous: refused: %s", w.Body.String())
	}
}

// The log stream ticket for a member scope uses the member labels too.
func TestStreamTicket_MemberLogScopeUsesTheMemberLabels(t *testing.T) {
	srv, _ := selectorLogFixture(t, selectorMemberReplies)
	mint := func(scope string) int {
		req := httptest.NewRequest(http.MethodPost, "/stream/ticket?scope="+scope, nil)
		req = req.WithContext(auth.ContextWithClaims(req.Context(), &auth.Claims{Subject: "sel-user"}))
		w := httptest.NewRecorder()
		srv.handleStreamTicket(w, req)
		return w.Code
	}
	if got := mint("controller:member-b/tenant/twin"); got != http.StatusForbidden {
		t.Errorf("twin ticket = %d, want 403", got)
	}
	if got := mint("controller:member-b/tenant/solo"); got != http.StatusOK {
		t.Errorf("solo ticket = %d, want 200", got)
	}
}
