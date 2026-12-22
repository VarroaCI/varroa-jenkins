package ateapi

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
)

// TestCopiedFilesMatchTheRelease pins the content of each file that comes from
// the upstream release. hack/update-substrate-client.sh prints new values.
func TestCopiedFilesMatchTheRelease(t *testing.T) {
	t.Parallel()

	want := map[string]string{
		"LICENSE":           "cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30",
		"ateapi.pb.go":      "117dcd5237e191f39952094c933e0c7496b70d0c668ed6dc91afa58b94181bb7",
		"ateapi_grpc.pb.go": "fecb7c2a1f1c81473480e8050be74f48c68cd74543d26d2e72cdf7593cac7a1d",
	}
	for name, sum := range want {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got := sha256.Sum256(data)
		if hex.EncodeToString(got[:]) != sum {
			t.Errorf("%s differs from the upstream release: SHA-256 is %x, want %s", name, got, sum)
		}
	}
}
