package bus

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// TestCatalogDoorTypesRedactInLogs pins that every log and format path of the
// catalog.sourcedoor request and reply hides the credential.
func TestCatalogDoorTypesRedactInLogs(t *testing.T) {
	const probe = "door-redact-probe-7d2e"
	req := CatalogDoorRequest{Namespace: "tenant-a", Name: "git-src", Token: probe}
	resp := CatalogDoorResponse{
		Secret:   probe,
		RepoURL:  "https://user:door-redact-probe-7d2e@forge.example.com/org/catalog",
		Revision: "main",
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	logger.Info("door", "req", req, "reqPtr", &req, "resp", resp, "respPtr", &resp)

	for i, out := range []string{
		buf.String(),
		fmt.Sprintf("%v %+v %#v %v", req, req, req, &req),
		fmt.Sprintf("%v %+v %#v %v", resp, resp, resp, &resp),
	} {
		if strings.Contains(out, probe) || strings.Contains(out, "forge.example.com") {
			t.Fatalf("output %d holds a credential or the repository host: %s", i, out)
		}
	}
	if !strings.Contains(buf.String(), "tenant-a") || !strings.Contains(buf.String(), "git-src") {
		t.Fatalf("redacted form drops the names: %s", buf.String())
	}
}
