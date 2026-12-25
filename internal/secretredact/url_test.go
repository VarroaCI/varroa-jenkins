package secretredact

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"testing"

	"oras.land/oras-go/v2/registry/remote/errcode"
)

func TestURLs(t *testing.T) {
	for _, tt := range []struct{ name, text, want string }{
		{"plain text", "no URL here: 401 for git@example.com:o/r.git", "no URL here: 401 for git@example.com:o/r.git"},
		{"clean URL", "get https://example.com:5000/v2/r/blobs/sha256:ab: EOF", "get https://example.com:5000/v2/r/blobs/sha256:ab: EOF"},
		{"user info", "fatal: no password for 'https://s3cret@example.com': off", "fatal: no password for 'https://***@example.com': off"},
		{"password", "https://u:s3cret@example.com/r.git", "https://***@example.com/r.git"},
		{"raw at sign in the password", "https://u:s3cret@s3cret@example.com/r", "https://***@example.com/r"},
		{"raw slash in the password", "https://u:s3/cret@example.com/r", "https://***"},
		{"raw question mark in the password", "https://u:s3?cret@example.com/r", "https://***"},
		{"query", `GET "https://b.example.com/x?sig=s3cret&se=1": 403`, `GET "https://b.example.com/x?***": 403`},
		{"escaped quote in the query", `GET "https://b.example.com/x?n=\"a\"&sig=s3cret": 403`, `GET "https://b.example.com/x?***": 403`},
		{"single quote in the query", `GET "https://b.example.com/x?n=UTF-8''a&sig=s3cret": 403`, `GET "https://b.example.com/x?***": 403`},
		{"comma", "https://a:s3cret@one.example/x,https://b:s3cret@two.example/y", "https://***@one.example/x,https://***@two.example/y"},
		{"comma after a host", "https://a:s3cret@one.example,https://b:s3cret@two.example", "https://***@one.example,https://***@two.example"},
		{"markup", "<a>https://a:s3cret@one.example/x><https://b:s3cret@two.example></a>", "<a>https://***@one.example/x><https://***@two.example></a>"},
		{"quotes", "'https://a:s3cret@one.example':\"https://b:s3cret@two.example\",`https://c:s3cret@three.example`", "'https://***@one.example':\"https://***@two.example\",`https://***@three.example`"},
		{"parentheses", "(https://a:s3cret@one.example)(https://b:s3cret@two.example/y)", "(https://***@one.example)(https://***@two.example/y)"},
		{"no space", "https://a:s3cret@one.example/xhttps://b:s3cret@two.example/y", "https://***@one.example/xhttps://***@two.example/y"},
		{"end of a sentence", "No access to https://a:s3cret@one.example. Try https://two.example/x?t=s3cret.", "No access to https://***@one.example. Try https://two.example/x?***."},
		{"URL after a query", "'https://one.example/x?t=s3cret,https://b:s3cret@two.example/'", "'https://one.example/x?***'"},
		{"raw quote and comma in the query", `https://one.example/x?n="a",b;c&sig=s3cret`, "https://one.example/x?***"},
		{"port that does not parse", "https://u:s3cret/r.git", "https://***"},
		{"raw slash in a token", "https://s3/cret@example.com/r", "https://***"},
		{"digest", "https://example.com/r@sha256:ab", "https://example.com/r@sha256:ab"},
		{"git user", "ssh://git@example.com:22/r", "ssh://git@example.com:22/r"},
		{"IPv6 host", "https://u@[::1]:5000/r", "https://***@[::1]:5000/r"},
		{"two URLs", "https://a@one.example/ to https://two.example/?t=s3cret", "https://***@one.example/ to https://two.example/?***"},
	} {
		if got := URLs(tt.text); got != tt.want {
			t.Errorf("%s: URLs = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestValues(t *testing.T) {
	for _, tt := range []struct {
		text   string
		values []string
		want   string
	}{
		{"deployer@example.com: Permission denied", []string{"deployer"}, "***@example.com: Permission denied"},
		{"token abcdef refused", []string{"abcd", "abcdef"}, "token *** refused"},
		{"ci@example.com: ci failed", []string{"ci"}, "***@example.com: ci failed"},
		{"git@example.com: git failed", []string{"git", ""}, "git@example.com: git failed"},
	} {
		if got := Values(tt.text, tt.values...); got != tt.want {
			t.Errorf("Values(%q, %q) = %q, want %q", tt.text, tt.values, got, tt.want)
		}
	}
}

// TestURLError pins that each error type loses the signature of a URL, and
// that the error keeps its identity.
func TestURLError(t *testing.T) {
	const signed = "https://blobs.example.com/x?se=1&sig=s3cret"
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"registry answer": &errcode.ErrorResponse{Method: "GET", URL: u, StatusCode: 403},
		"HTTP client":     &url.Error{Op: "Get", URL: signed, Err: io.ErrUnexpectedEOF},
		"plain text":      errors.New("redirect to " + signed + " refused"),
	} {
		got := URLError(fmt.Errorf("fetch blob: %w", err))
		if strings.Contains(got.Error(), "s3cret") || !strings.Contains(got.Error(), "blobs.example.com/x") {
			t.Errorf("%s: text = %q", name, got)
		}
		if !errors.Is(got, err) {
			t.Errorf("%s: the error lost its identity", name)
		}
	}
	if URLError(nil) != nil || URLError(io.EOF) != io.EOF {
		t.Error("URLError changed an error with no URL")
	}
}
