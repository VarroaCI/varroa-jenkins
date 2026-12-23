package main

import (
	"os/exec"
	"strings"
	"testing"
)

// TestBFFDoesNotImportForgeClient checks that no BFF package imports the forge
// client. The BFF reaches the forge only through the operator relay, which
// uses the wire types of forgeapi.
func TestBFFDoesNotImportForgeClient(t *testing.T) {
	// A main package gets a VCS stamp, and git refuses a checkout of another user.
	// Without the stamp, the test also runs in such a checkout.
	out, err := exec.Command("go", "list", "-buildvcs=false", "-deps", "github.com/varroaci/varroa-jenkins/cmd/bff").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v: %s", err, out)
	}
	for _, dep := range strings.Fields(string(out)) {
		if dep == "github.com/varroaci/varroa-jenkins/internal/forge" {
			t.Fatal("the BFF depends on internal/forge, which only the operator may import")
		}
	}
}
