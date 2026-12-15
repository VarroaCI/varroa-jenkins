package main

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestValidateDashboardURL(t *testing.T) {
	pass := map[string]string{
		"https://a.example":        "https://a.example",
		"https://a.example/":       "https://a.example",
		"https://A.example:8443":   "https://A.example:8443",
		"http://localhost:8080":    "http://localhost:8080",
		"http://LOCALHOST:8080":    "http://LOCALHOST:8080",
		"http://127.0.0.1:3000/":   "http://127.0.0.1:3000",
		"http://[::1]:3000":        "http://[::1]:3000",
		"http://x.localtest.me":    "http://x.localtest.me",
		"http://X.LocalTest.Me/":   "http://X.LocalTest.Me",
		"http://localhost":         "http://localhost",
		"https://app.example.com/": "https://app.example.com",
	}
	for raw, want := range pass {
		t.Run("pass "+raw, func(t *testing.T) {
			got, err := validateDashboardURL(raw)
			if err != nil || got != want {
				t.Fatalf("validateDashboardURL(%q) = %q, %v, want %q", raw, got, err, want)
			}
		})
	}
	refuse := map[string]error{
		"https://a.example/path":    errInvalidDashboardURL,
		"https://a.example?x=1":     errInvalidDashboardURL,
		"https://a.example?":        errInvalidDashboardURL,
		"https://a.example#f":       errInvalidDashboardURL,
		"https://u@a.example":       errInvalidDashboardURL,
		"ftp://a.example":           errInvalidDashboardURL,
		"a.example":                 errInvalidDashboardURL,
		"https://":                  errInvalidDashboardURL,
		"http://example.com":        errInsecureDashboardURL,
		"http://127.0.0.2":          errInsecureDashboardURL,
		"http://[::2]:3000":         errInsecureDashboardURL,
		"http://localtest.me.evil/": errInsecureDashboardURL,
	}
	for raw, want := range refuse {
		t.Run("refuse "+raw, func(t *testing.T) {
			got, err := validateDashboardURL(raw)
			if !errors.Is(err, want) || got != "" {
				t.Fatalf("validateDashboardURL(%q) = %q, %v, want %v", raw, got, err, want)
			}
		})
	}
}

// TestDashboardURLAcceptsEffective proves that the BFF starts for each
// dashboard URL that makes MCP OAuth effective.
func TestDashboardURLAcceptsEffective(t *testing.T) {
	b, err := os.ReadFile("../../internal/oauthserver/testdata/effective_cases.txt")
	if err != nil {
		t.Fatalf("read cases: %v", err)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		value, want, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("bad case line %q", line)
		}
		if want != "on" {
			continue
		}
		n++
		if _, err := validateDashboardURL(value); err != nil {
			t.Errorf("validateDashboardURL(%q) = %v, want accepted", value, err)
		}
	}
	if n == 0 {
		t.Fatal("no on case read")
	}
}
