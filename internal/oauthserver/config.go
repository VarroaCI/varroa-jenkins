// Package oauthserver is the OAuth authorization server of the MCP endpoint.
// It is the only importer of go-oidc beside its store. The BFF builds it only
// when OAuth is effective (Effective).
package oauthserver

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// StaticClient is one entry of auth.mcp.oauth.staticClients. An empty
// GrantTypes means authorization_code and refresh_token.
type StaticClient struct {
	ClientID     string   `json:"clientId"`
	ClientName   string   `json:"clientName"`
	RedirectURIs []string `json:"redirectUris"`
	GrantTypes   []string `json:"grantTypes,omitempty"`
}

// Config holds the OAuth settings of the BFF, read from the environment.
type Config struct {
	Enabled          bool
	AllowedOrigins   []string
	CIMDEnabled      bool
	CIMDAllowedHosts []string
	CIMDDeniedCIDRs  []netip.Prefix
	DCREnabled       bool
	DCRRate          int
	DCRMaxPending    int
	StaticClients    []StaticClient
	RedirectSchemes  []string
	AccessTTL        time.Duration
	RefreshIdleTTL   time.Duration
	RefreshMaxTTL    time.Duration
}

// The environment variables of Config.
const (
	envEnabled         = "VARROA_MCP_OAUTH_ENABLED"
	envAllowedOrigins  = "VARROA_MCP_ALLOWED_ORIGINS"
	envCIMDEnabled     = "VARROA_MCP_OAUTH_CIMD_ENABLED"
	envCIMDHosts       = "VARROA_MCP_OAUTH_CIMD_ALLOWED_HOSTS"
	envCIMDDeniedCIDRs = "VARROA_MCP_OAUTH_CIMD_DENIED_CIDRS"
	envDCREnabled      = "VARROA_MCP_OAUTH_DCR_ENABLED"
	envDCRRate         = "VARROA_MCP_OAUTH_DCR_RATE"
	envDCRMaxPending   = "VARROA_MCP_OAUTH_DCR_MAX_PENDING"
	envStaticClients   = "VARROA_MCP_OAUTH_STATIC_CLIENTS"
	envRedirectSchemes = "VARROA_MCP_OAUTH_REDIRECT_SCHEMES"
	envAccessTTL       = "VARROA_MCP_OAUTH_ACCESS_TTL"
	envRefreshIdleTTL  = "VARROA_MCP_OAUTH_REFRESH_IDLE_TTL"
	envRefreshMaxTTL   = "VARROA_MCP_OAUTH_REFRESH_MAX_TTL"
)

// LoadConfig reads Config from the environment. An unset variable takes its
// default; an unset VARROA_MCP_OAUTH_ENABLED is off. A value that does not
// parse gives an error that names its variable.
func LoadConfig() (Config, error) {
	return loadConfig(os.Getenv)
}

func loadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		AllowedOrigins:   commaList(getenv(envAllowedOrigins)),
		CIMDAllowedHosts: commaList(getenv(envCIMDHosts)),
		RedirectSchemes:  commaList(getenv(envRedirectSchemes)),
	}
	var err error
	if cfg.Enabled, err = envBool(getenv, envEnabled, false); err != nil {
		return Config{}, err
	}
	if cfg.CIMDEnabled, err = envBool(getenv, envCIMDEnabled, true); err != nil {
		return Config{}, err
	}
	if cfg.DCREnabled, err = envBool(getenv, envDCREnabled, true); err != nil {
		return Config{}, err
	}
	if cfg.DCRRate, err = envInt(getenv, envDCRRate, 30); err != nil {
		return Config{}, err
	}
	if cfg.DCRMaxPending, err = envInt(getenv, envDCRMaxPending, 500); err != nil {
		return Config{}, err
	}
	if cfg.AccessTTL, err = envDuration(getenv, envAccessTTL, time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.RefreshIdleTTL, err = envDuration(getenv, envRefreshIdleTTL, 720*time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.RefreshMaxTTL, err = envDuration(getenv, envRefreshMaxTTL, 2160*time.Hour); err != nil {
		return Config{}, err
	}
	for _, c := range commaList(getenv(envCIMDDeniedCIDRs)) {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", envCIMDDeniedCIDRs, err)
		}
		cfg.CIMDDeniedCIDRs = append(cfg.CIMDDeniedCIDRs, p)
	}
	if v := strings.TrimSpace(getenv(envStaticClients)); v != "" {
		if err := json.Unmarshal([]byte(v), &cfg.StaticClients); err != nil {
			return Config{}, fmt.Errorf("%s: %w", envStaticClients, err)
		}
	}
	return cfg, nil
}

// commaList splits a comma list and drops the empty entries.
func commaList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func envBool(getenv func(string) string, name string, def bool) (bool, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %w", name, err)
	}
	return b, nil
}

func envInt(getenv func(string) string, name string, def int) (int, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s: %d is not a positive number", name, n)
	}
	return n, nil
}

func envDuration(getenv func(string) string, name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s: %s is not a positive duration", name, v)
	}
	return d, nil
}
