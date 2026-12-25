package openbao

import (
	"os"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/secrets/secretstest"
)

// enginesEnv lists new engines as name=address, with a comma between two
// entries. hack/test-secrets-engine.sh sets it.
const enginesEnv = "VARROA_TEST_ENGINES"

// TestEngineConformance needs a new engine for each run, because it makes the
// unlock key itself.
func TestEngineConformance(t *testing.T) {
	list := os.Getenv(enginesEnv)
	if list == "" {
		t.Skip(enginesEnv + " is empty; run make test-secrets-engine")
	}
	for _, entry := range strings.Split(list, ",") {
		name, address, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("%s holds an entry with no address: %q", enginesEnv, entry)
		}
		t.Run(name, func(t *testing.T) {
			secretstest.RunConformance(t, newEngineAdmin(t, address).fixture(t))
		})
	}
}
