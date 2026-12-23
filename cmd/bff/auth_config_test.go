package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/varroaci/varroa-jenkins/internal/api"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

func TestCheckAuthConfig(t *testing.T) {
	const issuer, bff, ldap = "https://login.example.com", "https://bff.example.com", "ldaps://ldap.example.com"
	cases := []struct {
		name                string
		mode, iss, bff, ldp string
		localAccounts       bool
		want                []string // each substring must be in the error; nil means no error
	}{
		{name: "oidc with issuer", mode: "oidc", iss: issuer},
		{name: "oidc without issuer", mode: "oidc", want: []string{"--oidc-issuer", "VARROA_OIDC_ISSUER", "auth.oidc.issuer"}},
		{name: "oidc with blank issuer", mode: "oidc", iss: "  ", want: []string{"--oidc-issuer"}},
		{name: "oidc local accounts without bff url", mode: "oidc", iss: issuer, localAccounts: true, want: []string{"--local-accounts", "--bff-url", "auth.bffUrl"}},
		{name: "oidc local accounts with bff url", mode: "oidc", iss: issuer, bff: bff, localAccounts: true},
		{name: "oidc local accounts without issuer", mode: "oidc", bff: bff, localAccounts: true, want: []string{"--oidc-issuer"}},
		{name: "local with bff url", mode: "local", bff: bff},
		{name: "local without bff url", mode: "local", want: []string{"auth-mode local", "--bff-url", "auth.bffUrl"}},
		{name: "ldap with both urls", mode: "ldap", bff: bff, ldp: ldap},
		{name: "ldap without bff url", mode: "ldap", ldp: ldap, want: []string{"auth-mode ldap", "--bff-url"}},
		{name: "ldap without ldap url", mode: "ldap", bff: bff, want: []string{"--ldap-url", "VARROA_LDAP_URL"}},
		{name: "empty mode", mode: "", iss: issuer, want: []string{"not supported"}},
		{name: "upper case mode", mode: "OIDC", iss: issuer, want: []string{`"OIDC"`, "not supported"}},
		{name: "unknown mode", mode: "none", want: []string{`"none"`, "not supported"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkAuthConfig(tc.mode, tc.iss, tc.bff, tc.ldp, tc.localAccounts)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("checkAuthConfig = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("checkAuthConfig = nil, want an error")
			}
			for _, s := range tc.want {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not name %q", err, s)
				}
			}
		})
	}
}

// refuseProvider refuses each token.
type refuseProvider struct{}

func (refuseProvider) Mode() auth.AuthMode { return auth.AuthModeOIDC }
func (refuseProvider) Verify(context.Context, string) (*auth.Claims, error) {
	return nil, errors.New("refused")
}
func (refuseProvider) CookieDomain() string              { return "" }
func (refuseProvider) Discovery() ([]byte, []byte, bool) { return nil, nil, false }

// acceptProvider accepts each token as the same user.
type acceptProvider struct{ refuseProvider }

func (acceptProvider) Verify(context.Context, string) (*auth.Claims, error) {
	return &auth.Claims{Subject: "dev-user"}, nil
}

func TestAPIHandlerRefusesNoProvider(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, telemetryOn := range []bool{false, true} {
		h, err := apiHandler(http.NewServeMux(), auth.MiddlewareConfig{}, telemetryOn, logger)
		if !errors.Is(err, errNoAuthProvider) || h != nil {
			t.Fatalf("telemetry %v: apiHandler = %v, %v, want nil, errNoAuthProvider", telemetryOn, h, err)
		}
	}
}

func TestAPIHandlerNeedsCredential(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	mux.HandleFunc("/api/v1/", ok)
	mux.HandleFunc("/healthz", ok)
	for _, telemetryOn := range []bool{false, true} {
		h, err := apiHandler(mux, auth.MiddlewareConfig{Provider: refuseProvider{}}, telemetryOn, logger)
		if err != nil {
			t.Fatalf("telemetry %v: apiHandler: %v", telemetryOn, err)
		}
		for path, want := range map[string]int{
			"/api/v1/clusters": http.StatusUnauthorized,
			"/api/v1/clusters/core/provisioningdefaults/varroa-defaults": http.StatusUnauthorized,
			"/api/v1/updatecenter": http.StatusUnauthorized,
			"/healthz":             http.StatusOK,
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != want {
				t.Errorf("telemetry %v: GET %s = %d, want %d", telemetryOn, path, rec.Code, want)
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("telemetry %v: POST /api/v1/mcp = %d, want 401", telemetryOn, rec.Code)
		}
	}
}

func TestAPIHandlerMakesNoSpanForADoor(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	for _, pattern := range []string{hibernationDoorPattern, runnerDoorPattern, api.JobBadgePattern} {
		mux.HandleFunc(pattern, ok)
	}
	mux.HandleFunc("/healthz", ok)
	mux.HandleFunc("/api/v1/", ok)
	h, err := apiHandler(mux, auth.MiddlewareConfig{Provider: acceptProvider{}}, true, logger)
	if err != nil {
		t.Fatalf("apiHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()

	// get sends the path as raw text, because the Go client cleans a path.
	get := func(path string) {
		t.Helper()
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer x\r\nConnection: close\r\n\r\n", path)
		if _, err := io.ReadAll(conn); err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
	}

	const token = "probe-token"
	for _, path := range []string{
		"/hibernation/" + token + "/tenants/tenant-a/queue/github-webhook/",
		"/hibernation/" + token + "/clusters/core/ns/tenant-a/catalogsources/src",
		"//hibernation/" + token + "/x",
		"/%68ibernation/" + token + "/x",
		"/hibernation/" + token + "/%2e%2e/%2e%2e/x",
		"/runners/" + token + "/login",
		"/runners/" + token + "/wsagents/",
		"//runners/" + token + "/login",
		"/runners/" + token,
		"/badges/tenant-a/" + token + "/folder%2Fjob.svg?branch=main",
		"/badges//tenant-a/" + token + "/job.svg",
		"/badges/tenant-a/" + token + "/folder/job.svg",
		"/badges/tenant-a/" + token,
	} {
		get(path)
	}
	if n := len(rec.Ended()); n != 0 {
		t.Fatalf("door requests made %d spans, want 0", n)
	}

	get("/healthz")
	if n := len(rec.Ended()); n != 1 {
		t.Fatalf("GET /healthz made %d spans in total, want 1", n)
	}
	get("/api/v1/clusters/core/catalogsources/hibernation/src")
	if n := len(rec.Ended()); n != 2 {
		t.Fatalf("GET /api/v1 made %d spans in total, want 2", n)
	}
	get("/api/v1/runners/lin-1")
	if n := len(rec.Ended()); n != 3 {
		t.Fatalf("GET /api/v1/runners made %d spans in total, want 3", n)
	}
	for _, span := range rec.Ended() {
		if text := fmt.Sprint(span.Name(), span.Attributes()); strings.Contains(text, token) {
			t.Errorf("span holds the door token: %s", text)
		}
	}
}
