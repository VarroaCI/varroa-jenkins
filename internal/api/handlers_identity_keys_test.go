package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

const (
	discoveryRoute = "/api/v1/identity/.well-known/openid-configuration"
	jwksRoute      = "/api/v1/identity/jwks.json"
)

// publishedEngine returns an object with the status that the operator writes for
// new keys, and the key files.
func publishedEngine(t testing.TB, issuer string) (*v1alpha1.SecretsEngine, map[string][]byte) {
	t.Helper()
	files, err := identity.MintKeys(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	engine := &v1alpha1.SecretsEngine{ObjectMeta: metav1.ObjectMeta{Name: "main"}}
	engine.Status.Identity = identityStatus(t, issuer, files)
	return engine, files
}

func identityStatus(t testing.TB, issuer string, files map[string][]byte) *v1alpha1.SecretsEngineIdentity {
	t.Helper()
	keys, err := identity.PublicKeysOf(files)
	if err != nil {
		t.Fatal(err)
	}
	out := &v1alpha1.SecretsEngineIdentity{Issuer: issuer}
	for _, k := range keys {
		out.Keys = append(out.Keys, v1alpha1.IdentityKey{KID: k.KID, State: k.State, PublicKeyPEM: k.PEM})
	}
	return out
}

// identityServer serves the routes behind the authentication middleware.
func identityServer(t *testing.T, deps *Dependencies) *httptest.Server {
	t.Helper()
	deps.Logger = slog.New(slog.DiscardHandler)
	deps.Authorizer = adminTestAuthorizer()
	srv := httptest.NewServer(auth.AuthMiddlewareWith(auth.MiddlewareConfig{Provider: denyAllProvider{}}, NewRouter(deps), deps.Logger))
	t.Cleanup(srv.Close)
	return srv
}

func getPublic(t *testing.T, address string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// TestJWKSFromIssuer gives a client only the issuer address, as an administrator
// does for an engine. The client finds the keys and accepts an identity.
func TestJWKSFromIssuer(t *testing.T) {
	var engine *v1alpha1.SecretsEngine
	srv := identityServer(t, &Dependencies{SecretsEngine: true, SecretsEngines: func() []*v1alpha1.SecretsEngine {
		return []*v1alpha1.SecretsEngine{engine}
	}})
	issuer := srv.URL + "/api/v1/identity"
	engine, files := publishedEngine(t, issuer)

	provider, err := oidc.NewProvider(t.Context(), issuer)
	if err != nil {
		t.Fatal(err)
	}
	set := secretstest.KeySet(t, files)
	exp := time.Now().Add(identity.Life)
	token, err := set.Sign(map[string]any{"iss": issuer, "aud": "varroa", "sub": "x", "exp": exp.Unix()}, exp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Verifier(&oidc.Config{ClientID: "varroa"}).Verify(t.Context(), token.Raw()); err != nil {
		t.Errorf("a client with only the issuer refuses an identity: %v", err)
	}
	for _, route := range []string{discoveryRoute, jwksRoute} {
		resp, _ := getPublic(t, srv.URL+route)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "max-age=300" || resp.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s: %d with %v", route, resp.StatusCode, resp.Header)
		}
	}
}

func TestNextKeyIsPublic(t *testing.T) {
	const issuer = "https://varroa.example.test/api/v1/identity"
	engine, files := publishedEngine(t, issuer)
	srv := identityServer(t, &Dependencies{SecretsEngine: true, SecretsEngines: func() []*v1alpha1.SecretsEngine {
		return []*v1alpha1.SecretsEngine{engine}
	}})
	published := func() map[string]bool {
		t.Helper()
		_, body := getPublic(t, srv.URL+jwksRoute)
		// A JSON Web Key holds the private numbers in these fields.
		for _, private := range []string{`"d"`, `"p"`, `"q"`, `"dp"`, `"dq"`, `"qi"`} {
			if strings.Contains(body, private) {
				t.Errorf("the key set holds the field %s", private)
			}
		}
		var set struct {
			Keys []struct {
				KID string `json:"kid"`
			} `json:"keys"`
		}
		if err := json.Unmarshal([]byte(body), &set); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, k := range set.Keys {
			out[k.KID] = true
		}
		return out
	}
	before := published()
	rotated, err := identity.RotateKeys(files, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	keys, err := identity.PublicKeysOf(rotated)
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 2 || !before[keys[0].KID] {
		t.Errorf("the key set before the rotation holds %v, want the key %s that signs after it", before, keys[0].KID)
	}
	engine.Status.Identity = identityStatus(t, issuer, rotated)
	if after := published(); len(after) != 3 || !after[keys[1].KID] || !after[keys[2].KID] {
		t.Errorf("the key set after the rotation holds %v", after)
	}
}

func TestIdentityRoutesWithNoKey(t *testing.T) {
	const issuer = "https://varroa.example.test/api/v1/identity"
	good, _ := publishedEngine(t, issuer)
	noIssuer := good.DeepCopy()
	noIssuer.Status.Identity.Issuer = ""
	broken := good.DeepCopy()
	broken.Status.Identity.Keys[0].PublicKeyPEM = "no key"
	empty := &v1alpha1.SecretsEngine{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	onlyIssuer := empty.DeepCopy()
	onlyIssuer.Status.Identity = &v1alpha1.SecretsEngineIdentity{Issuer: issuer}
	list := func(e ...*v1alpha1.SecretsEngine) func() []*v1alpha1.SecretsEngine {
		return func() []*v1alpha1.SecretsEngine { return e }
	}
	for name, c := range map[string]struct {
		engines         func() []*v1alpha1.SecretsEngine
		discovery, jwks int
	}{
		"no cache":                {nil, 503, 503},
		"no object":               {list(), 503, 503},
		"no identity block":       {list(empty), 503, 503},
		"an issuer and no key":    {list(onlyIssuer), 503, 503},
		"no usable issuer":        {list(noIssuer), 503, 200},
		"a broken public key":     {list(broken), 200, 503},
		"a second object has one": {list(empty, good), 200, 200},
	} {
		srv := identityServer(t, &Dependencies{SecretsEngine: true, SecretsEngines: c.engines})
		for route, want := range map[string]int{discoveryRoute: c.discovery, jwksRoute: c.jwks} {
			resp, body := getPublic(t, srv.URL+route)
			if resp.StatusCode != want {
				t.Errorf("%s: %s answers %d, want %d", name, route, resp.StatusCode, want)
			}
			if want != http.StatusOK && (resp.Header.Get("Cache-Control") != "" || !strings.Contains(body, "not published")) {
				t.Errorf("%s: %s answers %v %s", name, route, resp.Header, body)
			}
		}
	}
}

// TestIdentityRoutesAbsentWithFeatureOff reads the routes with no session. The
// signal of another feature does not register them.
func TestIdentityRoutesAbsentWithFeatureOff(t *testing.T) {
	engine, _ := publishedEngine(t, "https://varroa.example.test/api/v1/identity")
	engines := func() []*v1alpha1.SecretsEngine { return []*v1alpha1.SecretsEngine{engine} }
	off := identityServer(t, &Dependencies{AgentTasks: true, SecretsEngines: engines})
	on := identityServer(t, &Dependencies{SecretsEngine: true, SecretsEngines: engines})
	for _, route := range []string{discoveryRoute, jwksRoute} {
		if resp, body := getPublic(t, off.URL+route); resp.StatusCode != http.StatusNotFound || body != muxNotFound {
			t.Errorf("%s answers %d %q with the feature off, want 404 of the router", route, resp.StatusCode, body)
		}
		if resp, _ := getPublic(t, on.URL+route); resp.StatusCode != http.StatusOK {
			t.Errorf("%s answers %d with the feature on", route, resp.StatusCode)
		}
	}
}
