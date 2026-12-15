package cimd

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// docURL is the client ID URL of the fetch tests. The certificate of
// httptest names example.com.
const docURL = "https://example.com/meta.json"

// docBody gives a valid document for the client ID id. extra, when not
// empty, adds fields: a JSON text that starts with a comma.
func docBody(id, extra string) string {
	return `{"client_id":"` + id + `","client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"]` + extra + `}`
}

// docServer starts a TLS test server and gives a transport that sends each
// request to it. The guard of the fetcher refuses the loopback address of
// the server, so the tests replace the transport (WithTransport).
func docServer(t *testing.T, h http.Handler) http.RoundTripper {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	base := srv.Client().Transport.(*http.Transport)
	return &http.Transport{
		TLSClientConfig: base.TLSClientConfig.Clone(),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
		DisableKeepAlives: true,
	}
}

// jsonDoc answers each request with body as application/json.
func jsonDoc(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func TestCIMD(t *testing.T) {
	t.Run("rules", cimdRules)
	t.Run("fetch", cimdFetch)
	t.Run("rate", cimdFetchRate)
	t.Run("cache", cimdCache)
}

// cimdRules covers the URL rules and the document rules of D14 (R23, R26).
func cimdRules(t *testing.T) {
	f := New(nil, nil, nil)

	t.Run("each URL refusal", func(t *testing.T) {
		long := "https://client.example/" + strings.Repeat("a", 2049-len("https://client.example/"))
		for _, u := range []string{
			"http://client.example/meta.json",
			"HTTPS://client.example/meta.json",
			"https://203.0.113.5/meta.json",
			"https://[2001:db8::1]/meta.json",
			"https://127.1/meta.json",
			"https://2130706433/meta.json",
			"https://0x7f.1/meta.json",
			"https://client.example:8443/meta.json",
			"https://client.example:0443/meta.json",
			"https://client.example:/meta.json",
			"https://client.example",
			"https://client.example/",
			"https://client.example?x=1",
			"https://client.example/meta.json#f",
			"https://client.example/meta.json#",
			"https://user@client.example/meta.json",
			"https://user:pw@client.example/meta.json",
			"https://client.example/./meta.json",
			"https://client.example/a/../meta.json",
			"https://client.example/%2e%2e/meta.json",
			"https://client.example/a/.",
			"https://client_x.example/meta.json",
			"https://-client.example/meta.json",
			"https://client..example/meta.json",
			"https://exa%6dple.com/meta.json",
			"https://bücher.example/meta.json",
			"https://client.example./meta.json",
			long,
		} {
			if _, err := f.validURL(u); err == nil {
				t.Errorf("%q passed, want a refusal", u)
			}
		}
	})

	t.Run("valid URLs pass and give the host in lower case", func(t *testing.T) {
		exact := "https://client.example/" + strings.Repeat("a", 2048-len("https://client.example/"))
		for u, want := range map[string]string{
			"https://client.example/meta.json":     "client.example",
			"https://client.example:443/meta.json": "client.example",
			"https://Client.Example/meta.json":     "client.example",
			"https://client.example/meta.json?v=1": "client.example",
			"https://a-b.c1.example/x":             "a-b.c1.example",
			exact:                                  "client.example",
		} {
			host, err := f.validURL(u)
			if err != nil || host != want {
				t.Errorf("%q: host %q, err %v; want %q", u, host, err, want)
			}
		}
	})

	t.Run("an allowed host list", func(t *testing.T) {
		g := New([]string{"Tools.example"}, nil, nil)
		for u, ok := range map[string]bool{
			"https://tools.example/m":   true,
			"https://TOOLS.example/m":   true,
			"https://other.example/m":   false,
			"https://a.tools.example/m": false,
		} {
			if _, err := g.validURL(u); (err == nil) != ok {
				t.Errorf("%q: err %v, want pass %v", u, err, ok)
			}
		}
	})

	t.Run("each document refusal", func(t *testing.T) {
		eleven := make([]string, 11)
		for i := range eleven {
			eleven[i] = `"https://a.example/cb` + string(rune('a'+i)) + `"`
		}
		for name, body := range map[string]string{
			"a JSON array":                `[]`,
			"JSON null":                   `null`,
			"a JSON string":               `"x"`,
			"an empty body":               ``,
			"not JSON":                    `client_id=x`,
			"no client_id":                `{"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"]}`,
			"another client_id":           docBody("https://client.example/other.json", ""),
			"a client_id with a /":        docBody(docURL+"/", ""),
			"a client_id of a case":       docBody("https://EXAMPLE.com/meta.json", ""),
			"no name":                     `{"client_id":"` + docURL + `","redirect_uris":["http://127.0.0.1/cb"]}`,
			"an empty name":               `{"client_id":"` + docURL + `","client_name":"","redirect_uris":["http://127.0.0.1/cb"]}`,
			"a name of 101":               `{"client_id":"` + docURL + `","client_name":"` + strings.Repeat("a", 101) + `","redirect_uris":["http://127.0.0.1/cb"]}`,
			"a control in the name":       `{"client_id":"` + docURL + `","client_name":"a\u0007b","redirect_uris":["http://127.0.0.1/cb"]}`,
			"a bidi override in the name": `{"client_id":"` + docURL + `","client_name":"a\u202eb","redirect_uris":["http://127.0.0.1/cb"]}`,
			"a zero-width joiner":         `{"client_id":"` + docURL + `","client_name":"a\u200db","redirect_uris":["http://127.0.0.1/cb"]}`,
			"a token response type":       docBody(docURL, `,"response_types":["token"]`),
			"an empty response list":      docBody(docURL, `,"response_types":[]`),
			"an implicit grant":           docBody(docURL, `,"grant_types":["implicit"]`),
			"no redirect URI":             `{"client_id":"` + docURL + `","client_name":"Tool"}`,
			"an empty redirect list":      `{"client_id":"` + docURL + `","client_name":"Tool","redirect_uris":[]}`,
			"eleven redirect URIs":        `{"client_id":"` + docURL + `","client_name":"Tool","redirect_uris":[` + strings.Join(eleven, ",") + `]}`,
			"http to another host":        `{"client_id":"` + docURL + `","client_name":"Tool","redirect_uris":["http://app.example/cb"]}`,
			"an upper-case scheme":        `{"client_id":"` + docURL + `","client_name":"Tool","redirect_uris":["HTTPS://a.example/cb"]}`,
			"an unlisted scheme":          `{"client_id":"` + docURL + `","client_name":"Tool","redirect_uris":["myapp://cb"]}`,
			"a host that is not ASCII":    `{"client_id":"` + docURL + `","client_name":"Tool","redirect_uris":["https://bücher.example/cb"]}`,
			"a fragment":                  `{"client_id":"` + docURL + `","client_name":"Tool","redirect_uris":["https://a.example/cb#f"]}`,
			"a refresh-only grant":        docBody(docURL, `,"grant_types":["refresh_token"]`),
			"a private_key_jwt":           docBody(docURL, `,"token_endpoint_auth_method":"private_key_jwt"`),
			"a client_secret_basic":       docBody(docURL, `,"token_endpoint_auth_method":"client_secret_basic"`),
			"an empty auth method":        docBody(docURL, `,"token_endpoint_auth_method":""`),
			"text after the object":       docBody(docURL, "") + ` x`,
			"a client_id of the type":     `{"client_id":7,"client_name":"Tool","redirect_uris":["http://127.0.0.1/cb"]}`,
		} {
			if info, err := validDocument(docURL, "example.com", []byte(body), nil); err == nil {
				t.Errorf("%s: client %+v, want a refusal", name, info)
			}
		}
	})

	t.Run("a valid document gives its client and ignores other fields", func(t *testing.T) {
		info, err := validDocument(docURL, "example.com",
			[]byte(docBody(docURL, `,"logo_uri":"https://evil.example/l.png","jwks_uri":"https://evil.example/k","scope":"admin","token_endpoint_auth_method":"none","response_types":["code"]`)), nil)
		if err != nil {
			t.Fatalf("validDocument: %v", err)
		}
		want := store.ClientInfo{ID: docURL, Name: "Tool", Kind: "metadataDocument", Verified: true, IDHost: "example.com",
			RedirectURIs: []string{"http://127.0.0.1/cb"}, GrantTypes: []string{"authorization_code"}}
		if info.ID != want.ID || info.Name != want.Name || info.Kind != want.Kind || !info.Verified || info.IDHost != want.IDHost ||
			!slices.Equal(info.RedirectURIs, want.RedirectURIs) || !slices.Equal(info.GrantTypes, want.GrantTypes) {
			t.Fatalf("client %+v, want %+v", info, want)
		}
	})

	t.Run("declared grant types are kept", func(t *testing.T) {
		for extra, want := range map[string][]string{
			``:                  {"authorization_code"},
			`,"grant_types":[]`: {"authorization_code"},
			`,"grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:device_code"]`: {"authorization_code", "refresh_token"},
			`,"grant_types":["implicit","authorization_code"]`:                                                     {"authorization_code"},
			`,"grant_types":["refresh_token","authorization_code"]`:                                                {"refresh_token", "authorization_code"},
			`,"grant_types":["authorization_code","refresh_token","refresh_token"]`:                                {"authorization_code", "refresh_token"},
		} {
			info, err := validDocument(docURL, "example.com", []byte(docBody(docURL, extra)), nil)
			if err != nil || !slices.Equal(info.GrantTypes, want) {
				t.Errorf("%q: grant types %v, err %v; want %v", extra, info, err, want)
			}
		}
	})

	t.Run("a listed custom scheme passes", func(t *testing.T) {
		body := `{"client_id":"` + docURL + `","client_name":"Tool","redirect_uris":["myapp://cb"]}`
		if _, err := validDocument(docURL, "example.com", []byte(body), []string{"myapp"}); err != nil {
			t.Fatalf("validDocument: %v", err)
		}
	})
}
