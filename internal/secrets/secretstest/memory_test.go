package secretstest

import (
	"context"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

func TestMemoryConformance(t *testing.T) {
	RunConformance(t, NewMemory(time.Now).Fixture())
}

// consumer has the shape of each process that reads a secret: it knows only the
// reader and neutral words.
func consumer(ctx context.Context, r secrets.Reader) (string, error) {
	out, err := r.Read(ctx, secrets.Subject{Purpose: identity.PurposeForge, Tenant: "payments"},
		[]secrets.Ref{{Engine: "main", Role: "forge", Path: MountV2 + "/payments/forge", Fields: []string{"token"}}})
	if err != nil {
		return "", err
	}
	return string(out[0].Fields["token"].Reveal()), nil
}

func TestConsumerWithMemoryProvider(t *testing.T) {
	engine := NewMemory(time.Now)
	engine.Write(MountV2+"/payments/forge", map[string]any{"token": "forge-token"})
	engine.Allow(Rule{Role: "forge", Claims: map[string]string{"purpose": "forge"}, Paths: []string{MountV2 + "/payments/forge"}})
	reader := secrets.NewReader(map[string]secrets.Provider{"main": engine},
		TokenFunc(func(_ context.Context, by secrets.Subject, _ string) (secrets.Token, error) {
			return engine.Sign(KeyCurrent, Claims(time.Now(), map[string]any{"purpose": string(by.Purpose)})), nil
		}))
	got, err := consumer(context.Background(), reader)
	if err != nil || got != "forge-token" {
		t.Fatalf("got %q, %v", got, err)
	}
	engine.SetLocked(true)
	if _, err := consumer(context.Background(), reader); err == nil {
		t.Fatal("a locked engine gives a value")
	} else if reason, _ := secrets.ReasonOf(err); reason != secrets.ReasonEngineLocked {
		t.Fatalf("got %v", err)
	}
}
