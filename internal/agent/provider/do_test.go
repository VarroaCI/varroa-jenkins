package provider_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/agent/provider"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/anthropic"
	"github.com/varroaci/varroa-jenkins/internal/agent/provider/openaicompat"
)

// TestAdaptersRefuseRedirect gives each adapter a client that follows redirects. No
// request may arrive at the new address, on the same host or on another one. The
// error names the host and no other part of the address.
func TestAdaptersRefuseRedirect(t *testing.T) {
	t.Parallel()
	const key, gatewayToken = "canary-provider-key-7f3a", "gateway-token-51c0"
	for name, build := range map[string]func(string, *http.Client) provider.Provider{
		"openaicompat": func(u string, c *http.Client) provider.Provider { return openaicompat.New(u, c) },
		"anthropic":    func(u string, c *http.Client) provider.Provider { return anthropic.New(u, c) },
	} {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			for _, sameHost := range []bool{true, false} {
				arrived := make(chan struct{}, 8)
				target := func(http.ResponseWriter, *http.Request) { arrived <- struct{}{} }
				other := httptest.NewServer(http.HandlerFunc(target))
				t.Cleanup(other.Close)
				mux := http.NewServeMux()
				mux.HandleFunc("/moved/", target)
				ts := httptest.NewServer(mux)
				t.Cleanup(ts.Close)
				host := other.Listener.Addr().String()
				if sameHost {
					host = ts.Listener.Addr().String()
				}
				mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Location", "http://"+gatewayToken+"@"+host+"/moved/"+gatewayToken+"?t="+gatewayToken+"&k="+key)
					w.WriteHeader(status)
				})

				client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
				_, err := build(ts.URL, client).Stream(t.Context(), provider.NewKey([]byte(key)), provider.Request{Model: "m"})
				if err == nil {
					t.Fatalf("%s %d: the adapter followed the redirect", name, status)
				}
				if text := err.Error(); !strings.Contains(text, `the redirect to host "`+host+`" is refused`) ||
					strings.Contains(text, gatewayToken) || strings.Contains(text, key) {
					t.Errorf("%s %d: err = %v, want the host alone", name, status, err)
				}
				if len(arrived) != 0 {
					t.Errorf("%s %d: a request arrived at the new address", name, status)
				}
			}
		}
	}
}
