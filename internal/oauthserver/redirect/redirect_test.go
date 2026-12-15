package redirect

import (
	"strings"
	"testing"
)

// TestRedirect covers each row of the D8 table. Every client kind calls the
// same Check and Match, so one row holds for a static, a dynamic, and a
// metadata document client.
func TestRedirect(t *testing.T) {
	extra := []string{"com.Example.App", "myapp"}
	checks := []struct {
		name string
		uri  string
		ok   bool
	}{
		{"https with a host", "https://client.example/cb", true},
		{"https with a port and a query", "https://client.example:8443/cb?x=1", true},
		{"https with no host", "https:///cb", false},
		{"loopback 127.0.0.1", "http://127.0.0.1/cb", true},
		{"loopback 127.0.0.1 with a port", "http://127.0.0.1:33418/cb", true},
		{"loopback ::1", "http://[::1]:8080/cb", true},
		{"loopback localhost", "http://localhost/cb", true},
		{"loopback LOCALHOST", "http://LOCALHOST:9/cb", true},
		{"http to another host", "http://client.example/cb", false},
		{"http to 127.0.0.2", "http://127.0.0.2/cb", false},
		{"http to a localhost suffix", "http://localhost.evil.example/cb", false},
		{"custom scheme in the list", "com.example.app:/oauth", true},
		{"custom scheme in another case", "COM.EXAMPLE.APP:/oauth", false},
		{"https in upper case", "HTTPS://example.com/cb", false},
		{"host with a soft hyphen", "https://%C2%ADexample.com/cb", false},
		{"host with a soft hyphen inside", "https://exa\u00admple.com/cb", false},
		{"host in Cyrillic", "https://пример.example/cb", false},
		{"custom scheme host with a soft hyphen", "myapp://c%C2%ADb/x", false},
		{"punycode host", "https://xn--e1afmkfd.example/cb", true},
		{"IPv6 literal host", "https://[2001:db8::1]/cb", true},
		{"IPv6 literal with a zone", "https://[fe80::1%25eth0]/cb", false},
		{"IPv6 literal with a zone that is not ASCII", "https://[fe80::1%25é]/cb", false},
		{"https with a port", "https://example.com:8443/cb", true},
		{"loopback IPv6 with a port", "http://[::1]:5000/cb", true},
		{"custom scheme with a host", "myapp://callback", true},
		{"custom scheme with a path only", "myapp:/cb", true},
		{"custom scheme with an upper-case letter", "MyApp://cb", false},
		{"custom scheme not in the list", "vscode://cb", false},
		{"javascript scheme", "javascript:alert(1)", false},
		{"no scheme", "/cb", false},
		{"fragment", "https://client.example/cb#x", false},
		{"empty fragment", "https://client.example/cb#", false},
		{"userinfo", "https://user@client.example/cb", false},
		{"loopback userinfo", "http://127.0.0.1@evil.example/cb", false},
		{"2048 bytes", "https://client.example/" + strings.Repeat("a", 2048-len("https://client.example/")), true},
		{"2049 bytes", "https://client.example/" + strings.Repeat("a", 2049-len("https://client.example/")), false},
		{"parse error", "https://client.example/%zz", false},
	}
	for _, tt := range checks {
		t.Run("check/"+tt.name, func(t *testing.T) {
			err := Check(tt.uri, extra)
			if (err == nil) != tt.ok {
				t.Fatalf("Check(%q) = %v, want ok %v", tt.uri, err, tt.ok)
			}
		})
	}

	registered := []string{
		"https://client.example/cb",
		"http://127.0.0.1/loop?x=1",
		"http://[::1]/v6",
		"http://localhost:3000/local",
		"com.example.app:/oauth",
		"myapp://cb",
		"http://127.0.0.1/cb",
	}
	matches := []struct {
		name      string
		requested string
		want      string
		ok        bool
	}{
		{"https exact", "https://client.example/cb", "https://client.example/cb", true},
		{"https final slash", "https://client.example/cb/", "", false},
		{"https other case", "https://CLIENT.example/cb", "", false},
		{"https added port", "https://client.example:443/cb", "", false},
		{"https added query", "https://client.example/cb?x=1", "", false},
		{"loopback any port", "http://127.0.0.1:51004/loop?x=1", "http://127.0.0.1:51004/loop?x=1", true},
		{"loopback no port", "http://127.0.0.1/loop?x=1", "http://127.0.0.1/loop?x=1", true},
		{"loopback other path", "http://127.0.0.1:51004/other?x=1", "", false},
		{"loopback other query", "http://127.0.0.1:51004/loop?x=2", "", false},
		{"loopback no query", "http://127.0.0.1:51004/loop", "", false},
		{"loopback other host", "http://localhost:51004/loop?x=1", "", false},
		{"loopback https", "https://127.0.0.1:51004/loop?x=1", "", false},
		{"loopback fragment", "http://127.0.0.1:51004/loop?x=1#f", "", false},
		{"loopback userinfo", "http://u@127.0.0.1:51004/loop?x=1", "", false},
		{"ipv6 loopback any port", "http://[::1]:9/v6", "http://[::1]:9/v6", true},
		{"localhost registered with a port, other port", "http://localhost:4000/local", "http://localhost:4000/local", true},
		{"custom scheme exact", "com.example.app:/oauth", "com.example.app:/oauth", true},
		{"loopback upper-case scheme", "HTTP://127.0.0.1:5000/cb", "", false},
		{"registered scheme in upper case", "MyApp://cb", "", false},
		{"registered scheme exact", "myapp://cb", "myapp://cb", true},
		{"custom scheme other path", "com.example.app:/other", "", false},
		{"unregistered", "https://evil.example/cb", "", false},
		{"empty", "", "", false},
	}
	for _, tt := range matches {
		t.Run("match/"+tt.name, func(t *testing.T) {
			got, ok := Match(tt.requested, registered)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("Match(%q) = %q, %v, want %q, %v", tt.requested, got, ok, tt.want, tt.ok)
			}
		})
	}
	t.Run("match/no registered URI", func(t *testing.T) {
		if got, ok := Match("https://client.example/cb", nil); ok || got != "" {
			t.Fatalf("Match = %q, %v", got, ok)
		}
	})

	loopbacks := map[string]bool{
		"http://127.0.0.1/cb":       true,
		"http://[::1]:1/cb":         true,
		"http://Localhost/cb":       true,
		"https://127.0.0.1/cb":      false,
		"http://client.example/cb":  false,
		"com.example.app:/oauth":    false,
		"http://127.0.0.1.nip.io/x": false,
	}
	for uri, want := range loopbacks {
		t.Run("loopback/"+uri, func(t *testing.T) {
			if got := Loopback(uri); got != want {
				t.Fatalf("Loopback(%q) = %v, want %v", uri, got, want)
			}
		})
	}
}

// TestRedirectReviewFaults holds the cases of the review of part 3. Each
// case is a redirect URI that the rule must refuse, or a requested URI that
// must not match.
func TestRedirectReviewFaults(t *testing.T) {
	t.Run("https with a port and no host is refused", func(t *testing.T) {
		if err := Check("https://:8443/cb", nil); err == nil {
			t.Fatal("Check accepted https with no host name")
		}
	})
	t.Run("a port above 65535 is refused", func(t *testing.T) {
		if err := Check("http://127.0.0.1:99999/cb", nil); err == nil {
			t.Fatal("Check accepted a port above 65535")
		}
	})
	t.Run("a requested port above 65535 does not match", func(t *testing.T) {
		if _, ok := Match("http://127.0.0.1:99999/cb", []string{"http://127.0.0.1/cb"}); ok {
			t.Fatal("Match accepted a port above 65535")
		}
	})
}
