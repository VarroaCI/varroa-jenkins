package oauthserver

import (
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// envOf gives a getenv function over a fixed map.
func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg, err := loadConfig(envOf(nil))
		if err != nil {
			t.Fatal(err)
		}
		want := Config{
			CIMDEnabled:    true,
			DCREnabled:     true,
			DCRRate:        30,
			DCRMaxPending:  500,
			AccessTTL:      time.Hour,
			RefreshIdleTTL: 720 * time.Hour,
			RefreshMaxTTL:  2160 * time.Hour,
		}
		if !reflect.DeepEqual(cfg, want) {
			t.Fatalf("defaults = %+v, want %+v", cfg, want)
		}
	})

	t.Run("each variable set", func(t *testing.T) {
		cfg, err := loadConfig(envOf(map[string]string{
			"VARROA_MCP_OAUTH_ENABLED":            "true",
			"VARROA_MCP_ALLOWED_ORIGINS":          "https://a.example, https://b.example",
			"VARROA_MCP_OAUTH_CIMD_ENABLED":       "false",
			"VARROA_MCP_OAUTH_CIMD_ALLOWED_HOSTS": "client.example,tools.example",
			"VARROA_MCP_OAUTH_CIMD_DENIED_CIDRS":  "203.0.114.0/24,2001:db9::/32",
			"VARROA_MCP_OAUTH_DCR_ENABLED":        "false",
			"VARROA_MCP_OAUTH_DCR_RATE":           "5",
			"VARROA_MCP_OAUTH_DCR_MAX_PENDING":    "50",
			"VARROA_MCP_OAUTH_STATIC_CLIENTS":     `[{"clientId":"cli","clientName":"CLI","redirectUris":["http://127.0.0.1/cb"],"grantTypes":["authorization_code"]}]`,
			"VARROA_MCP_OAUTH_REDIRECT_SCHEMES":   "com.example.app",
			"VARROA_MCP_OAUTH_ACCESS_TTL":         "30m",
			"VARROA_MCP_OAUTH_REFRESH_IDLE_TTL":   "240h",
			"VARROA_MCP_OAUTH_REFRESH_MAX_TTL":    "720h",
		}))
		if err != nil {
			t.Fatal(err)
		}
		want := Config{
			Enabled:          true,
			AllowedOrigins:   []string{"https://a.example", "https://b.example"},
			CIMDEnabled:      false,
			CIMDAllowedHosts: []string{"client.example", "tools.example"},
			CIMDDeniedCIDRs:  []netip.Prefix{netip.MustParsePrefix("203.0.114.0/24"), netip.MustParsePrefix("2001:db9::/32")},
			DCREnabled:       false,
			DCRRate:          5,
			DCRMaxPending:    50,
			StaticClients: []StaticClient{{
				ClientID: "cli", ClientName: "CLI",
				RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"},
			}},
			RedirectSchemes: []string{"com.example.app"},
			AccessTTL:       30 * time.Minute,
			RefreshIdleTTL:  240 * time.Hour,
			RefreshMaxTTL:   720 * time.Hour,
		}
		if !reflect.DeepEqual(cfg, want) {
			t.Fatalf("config = %+v, want %+v", cfg, want)
		}
	})

	bad := map[string]string{
		"VARROA_MCP_OAUTH_ENABLED":           "yes please",
		"VARROA_MCP_OAUTH_CIMD_ENABLED":      "maybe",
		"VARROA_MCP_OAUTH_DCR_ENABLED":       "2",
		"VARROA_MCP_OAUTH_DCR_RATE":          "fast",
		"VARROA_MCP_OAUTH_DCR_MAX_PENDING":   "0",
		"VARROA_MCP_OAUTH_CIMD_DENIED_CIDRS": "10.0.0.0/33",
		"VARROA_MCP_OAUTH_STATIC_CLIENTS":    `[{"clientId":`,
		"VARROA_MCP_OAUTH_ACCESS_TTL":        "1 hour",
		"VARROA_MCP_OAUTH_REFRESH_IDLE_TTL":  "0s",
		"VARROA_MCP_OAUTH_REFRESH_MAX_TTL":   "-1h",
	}
	t.Run("reserved client ID prefixes", func(t *testing.T) {
		for _, id := range []string{"dcr_static", "https://client.example/meta.json"} {
			t.Run(id, func(t *testing.T) {
				cfg, err := loadConfig(envOf(map[string]string{
					"VARROA_MCP_OAUTH_STATIC_CLIENTS": `[{"clientId":"` + id + `","redirectUris":["http://127.0.0.1/cb"]}]`,
				}))
				if err != nil {
					t.Fatalf("loadConfig: %v", err)
				}
				_, err = parseStatic(cfg.StaticClients, cfg.RedirectSchemes)
				if err == nil || !strings.Contains(err.Error(), strconv.Quote(id)) {
					t.Fatalf("parseStatic = %v, want an error that names the client", err)
				}
			})
		}
	})

	for name, value := range bad {
		t.Run("bad "+name, func(t *testing.T) {
			_, err := loadConfig(envOf(map[string]string{name: value}))
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("loadConfig(%s=%q) error = %v, want an error that names the variable", name, value, err)
			}
		})
	}
}
