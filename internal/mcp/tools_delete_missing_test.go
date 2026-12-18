package mcp

import (
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/api"
)

// TestStoreDeleteToolsMissingNameAnswerErrorAndNoEvent checks that a store
// delete of a name that does not exist answers a tool error and publishes no
// event.
func TestStoreDeleteToolsMissingNameAnswerErrorAndNoEvent(t *testing.T) {
	rows := []struct {
		tool string
		want string
	}{
		{"delete_group", "group nope not found"},
		{"delete_varroa_role", "role nope not found"},
		{"delete_varroa_role_binding", "role binding nope not found"},
	}
	for _, row := range rows {
		t.Run(row.tool, func(t *testing.T) {
			deps := adminDeps()
			deps.IdentityConfig = api.IdentityConfig{Mode: "local"}
			sink := &recordingSink{}
			deps.ActivityPublisher = sink
			res := callToolAs(t, deps, mcpAdminClaims, row.tool, map[string]interface{}{"name": "nope"})
			if !res.IsError || contentText(res) != row.want {
				t.Errorf("result = %q (error %v), want %q", contentText(res), res.IsError, row.want)
			}
			if len(sink.events) != 0 {
				t.Errorf("events = %+v, want none", sink.events)
			}
		})
	}
}

// TestDeleteControllerMissingNameAnswersErrorAndNoEvent checks that a
// controller delete of a missing name answers a tool error and publishes no
// event, on the local cluster and on a member.
func TestDeleteControllerMissingNameAnswersErrorAndNoEvent(t *testing.T) {
	for _, args := range []map[string]interface{}{
		{"namespace": "ns", "name": "nope"},
		{"namespace": "ns", "name": "nope", "cluster": "member-b"},
	} {
		deps := adminDeps()
		withControllerBrood(deps)
		sink := &recordingSink{}
		deps.ActivityPublisher = sink
		res := callToolAs(t, deps, mcpAdminClaims, "delete_controller", args)
		if !res.IsError || contentText(res) != "failed to delete controller: controller not found" {
			t.Errorf("args %v: result = %q (error %v), want the not found error", args, contentText(res), res.IsError)
		}
		if len(sink.events) != 0 {
			t.Errorf("args %v: events = %+v, want none", args, sink.events)
		}
	}
}
