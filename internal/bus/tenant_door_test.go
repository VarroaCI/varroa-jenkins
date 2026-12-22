package bus

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// TestTenantDoorTypesRedactInLogs pins that every log and format path of the
// tenants.door request and reply hides the credential.
func TestTenantDoorTypesRedactInLogs(t *testing.T) {
	const probe = "door-redact-probe-7d2e"
	req := TenantDoorRequest{Tenant: "payments", Token: probe}
	resp := TenantDoorResponse{WebhookSecret: probe, Cell: "cell-a", CellNamespace: "ns1"}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	logger.Info("door", "req", req, "reqPtr", &req, "resp", resp, "respPtr", &resp)

	for i, out := range []string{
		buf.String(),
		fmt.Sprintf("%v %+v %#v %v", req, req, req, &req),
		fmt.Sprintf("%v %+v %#v %v", resp, resp, resp, &resp),
	} {
		if strings.Contains(out, probe) {
			t.Fatalf("output %d holds the credential: %s", i, out)
		}
	}
	if !strings.Contains(buf.String(), "payments") || !strings.Contains(buf.String(), "cell-a") {
		t.Fatalf("redacted form drops the names: %s", buf.String())
	}
}
