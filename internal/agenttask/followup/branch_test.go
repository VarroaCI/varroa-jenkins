package followup

import "testing"

func TestIsTaskBranch(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"varroa/a/4d2a6c8e0f17", true},
		{"varroa%2Fa%2F4d2a6c8e0f17", true},
		{"varroa%2fa%2f4d2a6c8e0f17", true},
		{"origin/varroa/a/4d2a6c8e0f17", true},
		{"refs/heads/varroa/a/4d2a6c8e0f17", true},
		{"refs/remotes/upstream/varroa/a/4d2a6c8e0f17", true},
		{"feature/varroa/a", false},
		{"varroa-a", false},
		{"PR-58", false},
		{"main", false},
		{"", false},
		{"refs/remotes/varroa", false},
	}
	for _, tc := range cases {
		if got := IsTaskBranch(tc.name); got != tc.want {
			t.Errorf("IsTaskBranch(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
