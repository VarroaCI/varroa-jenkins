package openbao

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// engineAdmin is the administrator of a new engine of the test, with the signing
// keys of this run.
type engineAdmin struct {
	*secretstest.EngineAdmin
	address string
	keys    *secretstest.Keys
}

func newEngineAdmin(t *testing.T, address string) *engineAdmin {
	t.Helper()
	keys := secretstest.NewKeys(t)
	return &engineAdmin{EngineAdmin: secretstest.NewEngineAdmin(t, address, keys.Trusted()), address: address, keys: keys}
}

func (a *engineAdmin) fixture(t *testing.T) secretstest.Fixture {
	t.Helper()
	provider, err := New(v1alpha1.OpenBaoSpec{Address: a.address, KVMounts: []v1alpha1.KVMount{
		{Path: secretstest.MountV1, Version: 1}, {Path: secretstest.MountV2, Version: 2},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return secretstest.Fixture{
		Provider: provider,
		Write: func(t *testing.T, path string, data map[string]any) {
			api, v2 := dataPath(path)
			if v2 {
				data = map[string]any{"data": data}
			}
			a.Do(t, http.MethodPost, api, data, nil)
		},
		Delete: func(t *testing.T, path string) {
			api, _ := dataPath(path)
			a.Do(t, http.MethodDelete, api, nil, nil)
		},
		Allow:  a.allow,
		Lock:   func(t *testing.T) { a.Do(t, http.MethodPut, "sys/seal", nil, nil) },
		Unlock: a.Unseal,
		Sign:   a.keys.Sign,
		Has:    func(c secretstest.Capability) bool { return c == secretstest.CapabilityKVVersions },
	}
}

// dataPath returns the path of the API for a reference.
func dataPath(path string) (api string, v2 bool) {
	if rest, ok := strings.CutPrefix(path, secretstest.MountV2+"/"); ok {
		return secretstest.MountV2 + "/data/" + rest, true
	}
	return path, false
}

func (a *engineAdmin) allow(t *testing.T, r secretstest.Rule) {
	t.Helper()
	var policy strings.Builder
	for _, p := range r.Paths {
		api, _ := dataPath(p)
		fmt.Fprintf(&policy, "path %q { capabilities = [\"read\"] }\n", api)
	}
	a.Do(t, http.MethodPut, "sys/policies/acl/"+r.Role, map[string]any{"policy": policy.String()}, nil)
	a.Do(t, http.MethodPost, "auth/jwt/role/"+r.Role, map[string]any{
		"role_type": "jwt", "user_claim": "sub", "bound_audiences": []string{secretstest.Audience},
		"bound_claims": r.Claims, "token_policies": []string{r.Role}, "token_ttl": "60s",
	}, nil)
}
