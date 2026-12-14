package local

import (
	"os"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestMain(m *testing.M) {
	// A cost-12 hash takes seconds under the race detector.
	bcryptCost = bcrypt.MinCost
	os.Exit(m.Run())
}
