package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
