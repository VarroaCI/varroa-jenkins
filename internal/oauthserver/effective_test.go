package oauthserver

import (
	"os"
	"strings"
	"testing"
)

// effectiveCases reads testdata/effective_cases.txt: one value<TAB>on|off
// line for each case of the D2 table. The first case value can be empty.
func effectiveCases(t *testing.T) [][2]string {
	t.Helper()
	b, err := os.ReadFile("testdata/effective_cases.txt")
	if err != nil {
		t.Fatalf("read cases: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	out := make([][2]string, 0, len(lines))
	for _, line := range lines {
		value, want, ok := strings.Cut(line, "\t")
		if !ok || (want != "on" && want != "off") {
			t.Fatalf("bad case line %q", line)
		}
		out = append(out, [2]string{value, want})
	}
	return out
}

func TestEffectiveState(t *testing.T) {
	cases := effectiveCases(t)
	if len(cases) != 23 {
		t.Fatalf("cases = %d, want the 23 cases of D2", len(cases))
	}
	for _, c := range cases {
		value, want := c[0], c[1]
		t.Run(value, func(t *testing.T) {
			on, issuer, reason := Effective(true, value)
			if (want == "on") != on {
				t.Fatalf("Effective(true, %q) on = %v, want %s", value, on, want)
			}
			if on {
				if issuer != strings.TrimSuffix(value, "/") || reason != "" {
					t.Fatalf("issuer %q reason %q", issuer, reason)
				}
				return
			}
			if issuer != "" || !strings.Contains(reason, "auth.dashboardUrl") {
				t.Fatalf("issuer %q reason %q", issuer, reason)
			}
		})
	}
	t.Run("disabled", func(t *testing.T) {
		on, issuer, reason := Effective(false, "https://app.example.com")
		if on || issuer != "" || !strings.Contains(reason, "auth.mcp.oauth.enabled") {
			t.Fatalf("Effective(false) = %v %q %q", on, issuer, reason)
		}
	})
}

func TestCanonicalResource(t *testing.T) {
	const canonical = "https://app.example.com/api/v1/mcp"
	const upper = "https://APP.example.com:8443/api/v1/mcp"
	tests := []struct {
		name, v, canonical string
		ok                 bool
	}{
		{"exact", canonical, canonical, true},
		{"upper-case host", "https://APP.EXAMPLE.COM/api/v1/mcp", canonical, true},
		{"final slash", canonical + "/", canonical, true},
		{"upper-case scheme", "HTTPS://app.example.com/api/v1/mcp", canonical, true},
		{"configured spelling, lower case", "https://app.example.com:8443/api/v1/mcp", upper, true},
		{"configured spelling, upper case and slash", "https://APP.EXAMPLE.COM:8443/api/v1/mcp/", upper, true},
		{"other path", "https://app.example.com/api/v1/mcp/x", canonical, false},
		{"two final slashes", canonical + "//", canonical, false},
		{"upper-case path", "https://app.example.com/API/v1/mcp", canonical, false},
		{"other host", "https://other.example.com/api/v1/mcp", canonical, false},
		{"other port", "https://app.example.com:8444/api/v1/mcp", upper, false},
		{"default port written", "https://app.example.com:443/api/v1/mcp", canonical, false},
		{"query", canonical + "?x=1", canonical, false},
		{"empty query", canonical + "?", canonical, false},
		{"fragment", canonical + "#f", canonical, false},
		{"userinfo", "https://u@app.example.com/api/v1/mcp", canonical, false},
		{"http", "http://app.example.com/api/v1/mcp", canonical, false},
		{"empty", "", canonical, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := CanonicalResource(tt.v, tt.canonical)
			if ok != tt.ok {
				t.Fatalf("CanonicalResource(%q) ok = %v, want %v", tt.v, ok, tt.ok)
			}
			want := tt.v
			if tt.ok {
				want = tt.canonical
			}
			if got != want {
				t.Fatalf("CanonicalResource(%q) = %q, want %q", tt.v, got, want)
			}
		})
	}
}

func TestEffectiveExpressionsMatchChart(t *testing.T) {
	b, err := os.ReadFile("../../charts/varroa/templates/_helpers.tpl")
	if err != nil {
		t.Fatalf("read _helpers.tpl: %v", err)
	}
	helpers := string(b)
	for name, expr := range map[string]string{"HTTPSOriginExpr": HTTPSOriginExpr, "LoopbackOriginExpr": LoopbackOriginExpr} {
		if !strings.Contains(helpers, "regexMatch `"+expr+"` $u") {
			t.Errorf("_helpers.tpl does not hold %s byte for byte", name)
		}
	}
}
