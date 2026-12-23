package forgeapi

import "testing"

// TestPermissionReplyCanWrite checks that only a write permission of a good
// reply grants. A refusal never grants, also when it carries a permission.
func TestPermissionReplyCanWrite(t *testing.T) {
	for permission, want := range map[string]bool{
		"": false, "none": false, "read": false, "triage": false, "owner": false,
		"write": true, "maintain": true, "admin": true,
	} {
		if got := (PermissionReply{Status: Status{OK: true}, Permission: permission}).CanWrite(); got != want {
			t.Errorf("permission %q = %v, want %v", permission, got, want)
		}
		if (PermissionReply{Status: Status{Code: CodePermissionUnreadable}, Permission: permission}).CanWrite() {
			t.Errorf("a refusal with the permission %q grants", permission)
		}
	}
}
