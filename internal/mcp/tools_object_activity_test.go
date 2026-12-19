package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/api"
)

// TestObjectWriteToolsWriteTheRouteEvent pins that each version profile and
// provisioning defaults write tool publishes the type and the message of
// api.ObjectActivityEvent, the builder that the REST routes call. It also pins
// the MCP source and the cluster that the call resolves to.
func TestObjectWriteToolsWriteTheRouteEvent(t *testing.T) {
	cases := map[string]struct {
		kind   api.ObjectKind
		change api.AccessChange
	}{
		"update_provisioning_defaults":   {api.ObjectProvisioningDefaults, api.AccessUpdated},
		"create_jenkins_version_profile": {api.ObjectVersionProfile, api.AccessCreated},
		"update_jenkins_version_profile": {api.ObjectVersionProfile, api.AccessUpdated},
		"delete_jenkins_version_profile": {api.ObjectVersionProfile, api.AccessDeleted},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sink := &recordingSink{}
			deps := guardEmitDeps(t, sink)
			handler := NewHandler(deps)
			args := guardArgsFor(name)

			resp := mcpRequest(t, handler, "tools/call", map[string]interface{}{
				"name":      name,
				"arguments": args,
			}, guardClaims)

			b, err := json.Marshal(resp.Result)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			if strings.Contains(string(b), `"isError":true`) {
				t.Fatalf("tool returned an error: %s", b)
			}
			if len(sink.events) != 1 {
				t.Fatalf("published %d events, want exactly 1", len(sink.events))
			}
			want := api.ObjectActivityEvent(tc.kind, tc.change, args["name"].(string))
			got := sink.events[0]
			if got.Type != want.Type || got.Message != want.Message {
				t.Errorf("event = %q/%q, want %q/%q", got.Type, got.Message, want.Type, want.Message)
			}
			if got.Source != mcpSource {
				t.Errorf("Source = %q, want %q", got.Source, mcpSource)
			}
			if wantCluster := localCluster(deps); got.Cluster != wantCluster {
				t.Errorf("Cluster = %q, want %q", got.Cluster, wantCluster)
			}
		})
	}
}
