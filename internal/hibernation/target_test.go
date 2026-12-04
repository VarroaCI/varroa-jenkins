package hibernation

import "testing"

func TestSameOriginTarget(t *testing.T) {
	for _, tt := range []struct {
		in, want string
	}{
		{"/a", "/a"},
		{"/", "/"},
		{"//evil.example/x", "/evil.example/x"},
		{"///evil.example", "/evil.example"},
		{`/\evil.example`, "/evil.example"},
		{`//\evil.example`, "/evil.example"},
		{"/a//b", "/a//b"},
		{"//evil.example/x?y=1&z=//q", "/evil.example/x?y=1&z=//q"},
		{"", ""},
	} {
		if got := SameOriginTarget(tt.in); got != tt.want {
			t.Errorf("SameOriginTarget(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
