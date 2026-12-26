package forge

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// appNow is the injected clock of the App tests.
var appNow = time.Unix(1_750_000_000, 0)

// stubInstallationToken is the token of the stub. No forge gives a token of this
// form.
const stubInstallationToken = "ghs_stub-installation-token-4be1"

// rewriteTo sends each request to the test server, and keeps the path. So a test
// needs no address of a real forge. asked holds the host of each request.
type rewriteTo struct {
	server *httptest.Server
	asked  []string
}

func (r *rewriteTo) RoundTrip(req *http.Request) (*http.Response, error) {
	r.asked = append(r.asked, req.URL.Host)
	out := req.Clone(req.Context())
	out.URL.Host = strings.TrimPrefix(r.server.URL, "https://")
	return r.server.Client().Transport.RoundTrip(out)
}

// testAppKey makes a key in both PEM forms.
func testAppKey(t *testing.T) (key *rsa.PrivateKey, pkcs1, pkcs8 string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// appClaims checks the signature of the App token and returns its claims.
func appClaims(t *testing.T, public *rsa.PublicKey, header string) map[string]any {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(header, "Bearer "), ".")
	if len(parts) != 3 {
		t.Fatalf("the App token has %d parts, want 3", len(parts))
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal("the signature is not Base64 text")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(public, crypto.SHA256, sum[:], signature); err != nil {
		t.Fatal("the signature is not from the key of the App")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal("the claims are not Base64 text")
	}
	claims := map[string]any{}
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatal("the claims are not JSON")
	}
	return claims
}

func TestInstallationToken(t *testing.T) {
	key, pkcs1, pkcs8 := testAppKey(t)
	var claims map[string]any
	var asked []byte
	srv := serveRoutes(t, map[string]http.HandlerFunc{
		"GET /repos/o/r/installation": func(w http.ResponseWriter, r *http.Request) {
			claims = appClaims(t, &key.PublicKey, r.Header.Get("Authorization"))
			_, _ = io.WriteString(w, `{"id":77}`)
		},
		"POST /app/installations/77/access_tokens": func(w http.ResponseWriter, r *http.Request) {
			appClaims(t, &key.PublicKey, r.Header.Get("Authorization"))
			asked, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"token":"`+stubInstallationToken+`","expires_at":"2030-01-01T00:00:00Z"}`)
		},
		"GET /repos/o/other/installation": textReply(http.StatusNotFound, `{"message":"Not Found"}`),
	})
	to := &rewriteTo{server: srv}
	h := &http.Client{Transport: to}

	for name, app := range map[string]AppKey{
		"PKCS#1":                {AppID: "4711", PrivateKey: NewToken([]byte(pkcs1))},
		"PKCS#8":                {AppID: "4711", PrivateKey: NewToken([]byte(pkcs8))},
		"the owner and address": {AppID: "4711", PrivateKey: NewToken([]byte(pkcs8)), Owner: "O", APIBase: "https://api.github.com/"},
	} {
		claims, asked = nil, nil
		got, err := InstallationToken(t.Context(), h, "github.com", app, testRepo, appNow)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != NewToken([]byte(stubInstallationToken)) {
			t.Errorf("%s: the token is not the one of the installation", name)
		}
		iat, _ := claims["iat"].(float64)
		exp, _ := claims["exp"].(float64)
		if claims["iss"] != "4711" || len(claims) != 3 {
			t.Errorf("%s: claims %v, want iss, iat, and exp", name, claims)
		}
		if life := time.Duration(exp-iat) * time.Second; life <= 0 || life > 10*time.Minute {
			t.Errorf("%s: the App token lives for %s, want ten minutes at most", name, life)
		}
		if now := float64(appNow.Unix()); iat > now || exp <= now || exp > now+600 {
			t.Errorf("%s: iat %v and exp %v do not fit the time %v", name, iat, exp, now)
		}
		if string(asked) != `{"repositories":["r"]}` {
			t.Errorf("%s: the request %s is not for the one repository", name, asked)
		}
	}
	for _, host := range to.asked {
		if host != "api.github.com" {
			t.Errorf("a request goes to %s", host)
		}
	}

	app := AppKey{AppID: "4711", PrivateKey: NewToken([]byte(pkcs8))}
	_, err := InstallationToken(t.Context(), h, "github.com", app, Repo{Owner: "o", Name: "other"}, appNow)
	if !errors.Is(err, ErrNoInstallation) || !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing installation gives %v", err)
	}
}

// TestInstallationTokenEnterprise pins the API address of another host.
func TestInstallationTokenEnterprise(t *testing.T) {
	_, _, pkcs8 := testAppKey(t)
	srv := serveRoutes(t, map[string]http.HandlerFunc{
		"GET /api/v3/repos/o/r/installation":             jsonReply(`{"id":5}`),
		"POST /api/v3/app/installations/5/access_tokens": jsonReply(`{"token":"` + stubInstallationToken + `"}`),
	})
	to := &rewriteTo{server: srv}
	app := AppKey{AppID: "4711", PrivateKey: NewToken([]byte(pkcs8)), APIBase: "https://git.example.org/api/v3"}
	if _, err := InstallationToken(t.Context(), &http.Client{Transport: to}, "git.example.org", app, testRepo, appNow); err != nil {
		t.Fatal(err)
	}
	if to.asked[0] != "git.example.org" {
		t.Errorf("the request goes to %s", to.asked[0])
	}
}

// echoForge answers with a text that holds the App token, as a bad proxy can. It
// notes each App token.
func echoForge(status int, tokens *[]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		app := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		*tokens = append(*tokens, app)
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"message":%q,"token":[%q]}`, app, stubInstallationToken)
	}
}

func TestAppErrorsHoldNoKey(t *testing.T) {
	_, pkcs1, pkcs8 := testAppKey(t)
	good := AppKey{AppID: "4711", PrivateKey: NewToken([]byte(pkcs8))}
	with := func(edit func(*AppKey)) AppKey { k := good; edit(&k); return k }
	found := jsonReply(`{"id":77}`)
	var tokens []string
	echo := func(status int) http.HandlerFunc { return echoForge(status, &tokens) }

	for _, tc := range []struct {
		name          string
		key           AppKey
		lookup, token http.HandlerFunc
		want          error
	}{
		{"no App ID", with(func(k *AppKey) { k.AppID = "" }), nil, nil, ErrAppKey},
		{"an App ID with a line break", with(func(k *AppKey) { k.AppID = "4711\n" }), nil, nil, ErrAppKey},
		{"no PEM text", with(func(k *AppKey) { k.PrivateKey = NewToken([]byte(pkcs8[40:])) }), nil, nil, ErrAppKey},
		{"a cut key", with(func(k *AppKey) {
			block, _ := pem.Decode([]byte(pkcs1))
			k.PrivateKey = NewToken(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: block.Bytes[:len(block.Bytes)-9]}))
		}), nil, nil, ErrAppKey},
		{"another API address", with(func(k *AppKey) { k.APIBase = "https://api.example.org" }), nil, nil, ErrAppAPIBase},
		{"another owner", with(func(k *AppKey) { k.Owner = "acme" }), nil, nil, ErrNoInstallation},
		{"a refused App token", good, echo(http.StatusUnauthorized), nil, ErrAuth},
		{"no installation", good, echo(http.StatusNotFound), nil, ErrNoInstallation},
		{"a lookup with no JSON", good, textReply(http.StatusOK, stubInstallationToken), nil, nil},
		{"a lookup with no id", good, jsonReply(`{}`), nil, errAppAnswer},
		{"a suspended installation", good, found, echo(http.StatusForbidden), ErrForbidden},
		{"a repository that is not selected", good, found, echo(http.StatusUnprocessableEntity), ErrNoInstallation},
		{"a broken forge", good, found, echo(http.StatusBadGateway), nil},
		{"a token that is no text", good, found, echo(http.StatusCreated), errAppAnswer},
		{"no token", good, found, jsonReply(`{}`), errAppAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := map[string]http.HandlerFunc{}
			if tc.lookup != nil {
				routes["GET /repos/o/r/installation"] = tc.lookup
			}
			if tc.token != nil {
				routes["POST /app/installations/77/access_tokens"] = tc.token
			}
			h := &http.Client{Transport: &rewriteTo{server: serveRoutes(t, routes)}}
			got, err := InstallationToken(t.Context(), h, "github.com", tc.key, testRepo, appNow)
			if err == nil || !got.Empty() {
				t.Fatal("the call gives a token")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("error %v, want %v", err, tc.want)
			}
			var log bytes.Buffer
			slog.New(slog.NewJSONHandler(&log, nil)).Warn("the App failed", "error", err, "key", tc.key, "token", got)
			output := log.String() + fmt.Sprintf("%v %+v %#v %v %+v %#v", err, err, err, tc.key, tc.key, tc.key)

			hidden := append([]string{pkcs1, pkcs8, stubInstallationToken}, tokens...)
			forms := secretstest.Forms(t, hidden...)
			if secretstest.Holds(output, forms) {
				t.Error("the error or the log holds the key or a token")
			}
			if !secretstest.Holds(output+strings.Split(pkcs8, "\n")[3], forms) {
				t.Error("the search does not find one line of the key")
			}
		})
	}
	if len(tokens) == 0 {
		t.Error("no request had an App token")
	}

	// A connection that fails gives the address alone.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := InstallationToken(ctx, &http.Client{Transport: &rewriteTo{server: serveRoutes(t, nil)}}, "github.com", good, testRepo, appNow); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled call gives %v", err)
	}
}
