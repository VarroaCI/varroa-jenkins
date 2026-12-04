package mcp

import (
	"strings"
	"testing"
)

// get_controller_logs with a member cluster checks the member labels. A member
// controller that shares its name with a matching core controller is refused,
// and a matching member with no core twin is read.
func TestGetControllerLogs_MemberSelectorUsesTheMemberLabels(t *testing.T) {
	deps, b, sel := selectorDeps(t)

	denied := callToolAs(t, deps, sel, "get_controller_logs", map[string]interface{}{
		"cluster": "member-b", "namespace": "tenant", "name": "twin",
	})
	if !denied.IsError || !strings.Contains(toolText(denied), "access denied") {
		t.Fatalf("member-b/tenant/twin: want access denied, got %+v", denied)
	}
	for _, c := range b.calls {
		if strings.HasPrefix(c, "logs ") {
			t.Errorf("a refused call reached the member operator: calls = %v", b.calls)
		}
	}

	allowed := callToolAs(t, deps, sel, "get_controller_logs", map[string]interface{}{
		"cluster": "member-b", "namespace": "tenant", "name": "solo",
	})
	if allowed.IsError {
		t.Fatalf("member-b/tenant/solo: want success, got %+v", allowed)
	}
	if got := toolText(allowed); got != "member line\n" {
		t.Errorf("member-b/tenant/solo text = %q, want the member line", got)
	}
}
