package auth

import "testing"

// TestNormalizeOrigin checks the accepted and refused forms of the configured
// origin and the received Origin header.
func TestNormalizeOrigin(t *testing.T) {
	accepted := []struct{ in, want string }{
		{"https://a.example", "https://a.example"},
		{"HTTPS://A.Example", "https://a.example"},
		{"http://localhost:5173", "http://localhost:5173"},
		{"https://a.example:443", "https://a.example:443"},
		{"https://a.example/", "https://a.example"},
	}
	for _, tc := range accepted {
		got, ok := NormalizeOrigin(tc.in)
		if !ok || got != tc.want {
			t.Errorf("NormalizeOrigin(%q) = %q, %v; want %q, true", tc.in, got, ok, tc.want)
		}
	}
	refused := []string{
		"", "ftp://a.example", "https://", "https://u@a.example", "https://a.example?",
		"https://a.example?q=1", "https://a.example#", "https://a.example#frag",
		"https://a.example/path", ":::bad",
	}
	for _, in := range refused {
		if got, ok := NormalizeOrigin(in); ok {
			t.Errorf("NormalizeOrigin(%q) = %q, true; want refused", in, got)
		}
	}

	headerAccepted := []struct{ in, want string }{
		{"https://a.example", "https://a.example"},
		{"HTTPS://A.EXAMPLE:8443", "https://a.example:8443"},
	}
	for _, tc := range headerAccepted {
		got, ok := OriginHeader(tc.in)
		if !ok || got != tc.want {
			t.Errorf("OriginHeader(%q) = %q, %v; want %q, true", tc.in, got, ok, tc.want)
		}
	}
	headerRefused := []string{"https://a.example/", "null", "https://a.example/x", "://bad", "https://a.example?", "https://a.example#"}
	for _, in := range headerRefused {
		if got, ok := OriginHeader(in); ok {
			t.Errorf("OriginHeader(%q) = %q, true; want refused", in, got)
		}
	}
}
