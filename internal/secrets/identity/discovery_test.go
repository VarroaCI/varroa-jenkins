package identity

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-jose/go-jose/v4"
)

const testIssuer = "https://varroa.example.test/api/v1/identity"

func TestValidateIssuer(t *testing.T) {
	for _, good := range []string{testIssuer, "http://localhost:8080/api/v1/identity", "https://identity.example.test/varroa/api/v1/identity"} {
		if err := ValidateIssuer(good); err != nil {
			t.Errorf("%s: %v", good, err)
		}
	}
	for bad, text := range map[string]string{
		"":                            "absolute",
		"/api/v1/identity":            "absolute",
		"varroa.example.test/x":       "absolute",
		"ftp://varroa.example.test/x": "absolute",
		"https:///x":                  "absolute",
		"https://:8443/x":             "absolute",
		"https://a:b@example.test/x":  "user part",
		testIssuer + "?":              "query",
		testIssuer + "?a=b":           "query",
		testIssuer + "#":              "fragment",
		testIssuer + "#a":             "fragment",
		testIssuer + "/":              "slash",
		// The issuers of the other sign-ins are an origin or the BFF root.
		"https://varroa.example.test":                   "/api/v1/identity",
		"https://varroa.example.test/x":                 "/api/v1/identity",
		"https://varroa.example.test/x/v1/identity":     "/api/v1/identity",
		"https://varroa.example.test/api/v1%2Fidentity": "/api/v1/identity",
		"https://api/v1/identity":                       "/api/v1/identity",
	} {
		if err := ValidateIssuer(bad); err == nil || !strings.Contains(err.Error(), text) {
			t.Errorf("%q: %v, want an error about %q", bad, err, text)
		}
		if _, err := Discovery(bad); err == nil {
			t.Errorf("%q has a discovery document", bad)
		}
	}
}

func TestDiscovery(t *testing.T) {
	got, err := Discovery(testIssuer)
	want := `{"issuer":"` + testIssuer + `","jwks_uri":"` + testIssuer + `/jwks.json","response_types_supported":["id_token"],"subject_types_supported":["public"],"id_token_signing_alg_values_supported":["RS256"]}`
	if err != nil || string(got) != want {
		t.Errorf("got %s, %v", got, err)
	}
}

func TestJWKS(t *testing.T) {
	keys := publicKeys(t, rotateKeys(t, mintKeys(t), testNow))
	body, err := JWKS(keys)
	if err != nil {
		t.Fatal(err)
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(body, &set); err != nil || len(set.Keys) != 3 {
		t.Fatalf("%d keys, %v", len(set.Keys), err)
	}
	for i, k := range set.Keys {
		if kid, err := Thumbprint(k.Key); err != nil || kid != keys[i].KID || k.KeyID != kid || !k.IsPublic() || k.Use != "sig" || k.Algorithm != "RS256" {
			t.Errorf("key %d: %q, want %q", i, k.KeyID, keys[i].KID)
		}
	}
	if body, err := JWKS(nil); err != nil || string(body) != `{"keys":[]}` {
		t.Errorf("no keys give %s, %v", body, err)
	}
	if _, err := JWKS([]PublicKey{{KID: "a", PEM: "no key"}}); err == nil {
		t.Error("a broken public key is in the set")
	}
}
