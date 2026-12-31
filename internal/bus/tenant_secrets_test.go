package bus

import (
	"encoding/json"
	"testing"
)

// TestTenantSecretsWireShape pins the subject and the complete reply, so a
// reference cannot enter it without a change here.
func TestTenantSecretsWireShape(t *testing.T) {
	if got, want := OperatorTenantsSubject("member-b", "secrets"), "operator.member-b.tenants.secrets"; got != want {
		t.Errorf("subject = %q, want %q", got, want)
	}
	raw, err := json.Marshal(TenantSecretsResponse{
		Engine:       TenantEngineReady,
		Declarations: []TenantDeclaration{{ID: "deploy-key", Kind: "sshPrivateKey", Use: "pipeline"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"engine":"ready","declarations":[{"id":"deploy-key","kind":"sshPrivateKey","use":"pipeline","referenceValid":false}]}`
	if string(raw) != want {
		t.Errorf("reply = %s, want %s", raw, want)
	}
}
