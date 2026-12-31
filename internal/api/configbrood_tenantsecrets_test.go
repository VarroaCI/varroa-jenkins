package api

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// TestTenantSecretsNoAnswer covers the scenario "A member cluster does not
// answer". It also tells an operator without the feature from one that is down:
// both have no responder, but only the first one answers the probe.
func TestTenantSecretsNoAnswer(t *testing.T) {
	const secretsSubject, doorSubject = "operator.member-b.tenants.secrets", "operator.member-b.tenants.door"
	reply := func(r bus.TenantSecretsResponse) func(string) ([]byte, error) {
		return func(string) ([]byte, error) { return json.Marshal(r) }
	}
	for name, c := range map[string]struct {
		reply    func(subject string) ([]byte, error)
		engine   string
		notFound bool
		subjects []string
	}{
		"operator is down": {func(string) ([]byte, error) { return nil, nats.ErrNoResponders },
			bus.TenantEngineNoAnswer, false, []string{secretsSubject, doorSubject}},
		"feature is off": {func(subject string) ([]byte, error) {
			if subject == doorSubject {
				return json.Marshal(bus.TenantDoorResponse{Code: bus.CodeInvalid})
			}
			return nil, nats.ErrNoResponders
		}, bus.TenantEngineOff, false, []string{secretsSubject, doorSubject}},
		"timeout": {func(string) ([]byte, error) { return nil, nats.ErrTimeout },
			bus.TenantEngineNoAnswer, false, []string{secretsSubject}},
		"operator fault": {reply(bus.TenantSecretsResponse{Code: bus.CodeInternal, Error: "read tenant failed"}),
			bus.TenantEngineNoAnswer, false, []string{secretsSubject}},
		"unknown tenant": {reply(bus.TenantSecretsResponse{Code: bus.CodeNotFound, Error: "tenant not found"}),
			"", true, []string{secretsSubject}},
		"ready": {reply(bus.TenantSecretsResponse{Engine: bus.TenantEngineReady}),
			bus.TenantEngineReady, false, []string{secretsSubject}},
	} {
		t.Run(name, func(t *testing.T) {
			f, calls := cellPoolConfigBrood(func(subject string, _ []byte) ([]byte, error) { return c.reply(subject) })
			resp, err := f.TenantSecrets(context.Background(), "member-b", "payments")
			var be *BroodError
			if notFound := errors.As(err, &be) && be.Code == bus.CodeNotFound; notFound != c.notFound || (err != nil && !notFound) {
				t.Fatalf("error = %v, want not found %t", err, c.notFound)
			}
			if resp.Engine != c.engine {
				t.Errorf("engine = %q, want %q", resp.Engine, c.engine)
			}
			if len(*calls) != len(c.subjects) {
				t.Fatalf("calls = %+v, want %v", *calls, c.subjects)
			}
			for i, call := range *calls {
				if call.subject != c.subjects[i] || call.timeout > 2*time.Second {
					t.Errorf("call %d = %s in %s, want %s in at most 2s", i, call.subject, call.timeout, c.subjects[i])
				}
			}
		})
	}
}

// TestTenantSecretsRefusesTheLocalCluster asserts no request leaves for the
// cluster of the BFF, and that a cancelled caller gets its own error.
func TestTenantSecretsRefusesTheLocalCluster(t *testing.T) {
	f, calls := cellPoolConfigBrood(func(string, []byte) ([]byte, error) { return nil, nats.ErrTimeout })
	if _, err := f.TenantSecrets(context.Background(), "core", "payments"); err == nil || len(*calls) != 0 {
		t.Errorf("local cluster: error %v, calls %d, want an error and no call", err, len(*calls))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.TenantSecrets(ctx, "member-b", "payments"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled caller: error = %v, want context.Canceled", err)
	}
}
