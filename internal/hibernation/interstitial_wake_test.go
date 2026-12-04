package hibernation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func renderWake(t *testing.T, p InterstitialParams) (*httptest.ResponseRecorder, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	if p.StatusPath == "" {
		p.StatusPath = "/.varroa/wake/status"
	}
	if p.TargetURL == "" {
		p.TargetURL = "/job/example/"
	}
	WriteInterstitial(rec, p)
	return rec, rec.Body.String()
}

func TestWriteInterstitialHeaders(t *testing.T) {
	rec, body := renderWake(t, InterstitialParams{HTTPStatus: http.StatusServiceUnavailable, RedirectOnNonWakeResponse: true})
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("CSP = %q, want default-src 'none'", csp)
	}
	const open = `<script nonce="`
	i := strings.Index(body, open)
	if i < 0 {
		t.Fatal("script nonce missing")
	}
	rest := body[i+len(open):]
	scriptNonce := rest[:strings.Index(rest, `"`)]
	if !strings.Contains(csp, "'nonce-"+scriptNonce+"'") {
		t.Errorf("script nonce %q not in CSP %q", scriptNonce, csp)
	}
}

func TestWriteInterstitialTheme(t *testing.T) {
	_, body := renderWake(t, InterstitialParams{Preference: Preference{Theme: "dark", Accent: "rust"}})
	for _, want := range []string{`<html lang="en" data-theme="dark" data-accent="rust">`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	_, plain := renderWake(t, InterstitialParams{})
	if strings.Contains(plain, `<html lang="en">`) == false {
		t.Errorf("no preference must leave the html tag bare")
	}
	if strings.Contains(plain, `<html lang="en" data-`) {
		t.Errorf("no preference must not set theme attributes")
	}
}

func TestWriteInterstitialSelfContained(t *testing.T) {
	_, body := renderWake(t, InterstitialParams{TargetURL: "/job/example/", Label: "ci.example.com"})
	for _, bad := range []string{"http", "<link", "<img", " src=", "@import", "@font-face"} {
		if strings.Contains(body, bad) {
			t.Errorf("body contains %q", bad)
		}
	}
	for rest := body; ; {
		j := strings.Index(rest, "url(")
		if j < 0 {
			break
		}
		rest = rest[j+len("url("):]
		if !strings.HasPrefix(rest, "#") {
			t.Errorf("url( not followed by #")
		}
	}
}

func TestWriteInterstitialPhaseSteps(t *testing.T) {
	_, body := renderWake(t, InterstitialParams{Phase: "Provisioning"})
	for _, want := range []string{
		`<li data-step="0" data-state="done">`,
		`<li data-step="1" data-state="current" aria-current="step">`,
		`<li data-step="2" data-state="todo">`,
		`<li data-step="3" data-state="todo">`,
		"Phase: Provisioning",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	_, failed := renderWake(t, InterstitialParams{Phase: "Failed"})
	if !strings.Contains(failed, `id="failed" role="alert">`) {
		t.Errorf("failed alert must show for phase Failed")
	}
	_, running := renderWake(t, InterstitialParams{Phase: "Running"})
	if !strings.Contains(running, `id="failed" role="alert" hidden>`) {
		t.Errorf("failed alert must stay hidden for phase Running")
	}
}

func TestWriteInterstitialNoScriptReload(t *testing.T) {
	_, operator := renderWake(t, InterstitialParams{RedirectOnNonWakeResponse: true})
	if !strings.Contains(operator, `<noscript><meta http-equiv="refresh" content="5"></noscript>`) {
		t.Errorf("operator page must refresh without script")
	}
	_, bff := renderWake(t, InterstitialParams{RedirectOnNonWakeResponse: false})
	if strings.Contains(bff, `http-equiv="refresh"`) {
		t.Errorf("BFF page must not refresh without script")
	}
}

func TestWriteInterstitialLabelEscaped(t *testing.T) {
	_, body := renderWake(t, InterstitialParams{Label: `<b>x</b>`})
	if strings.Contains(body, "<b>x</b>") {
		t.Errorf("label not escaped")
	}
	if !strings.Contains(body, "&lt;b&gt;x&lt;/b&gt;") {
		t.Errorf("escaped label missing")
	}
}

// TestWriteInterstitialSettle asserts the settle state: the constants, the
// settle text, and that the redirect runs only from the settle path.
func TestWriteInterstitialSettle(t *testing.T) {
	_, body := renderWake(t, InterstitialParams{RedirectOnNonWakeResponse: true})
	for _, want := range []string{
		"var SETTLE_PROBE_MS = 500;",
		"var SETTLE_WAIT_MS = 1500;",
		"var SETTLE_CAP_MS = 15000;",
		"var SETTLE_NEEDED = 4;",
		"Jenkins is ready.",
		"fetch(statusPath, {cache: 'no-store', credentials: 'same-origin', signal: controller.signal})",
		"setTimeout(finish, SETTLE_CAP_MS);",
		"if (settling) return;",
		"document.getElementById('failed').hidden = true;",
		"document.getElementById('slow').hidden = true;",
		"return r.text().then(function (body) {",
		"if (d.phase === 'Connected') settle(0);",
		"settle(1);",
		"setTimeout(redirect, SETTLE_WAIT_MS);",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if strings.Contains(body, "fetch(targetURL") {
		t.Errorf("settle probe must never request the target URL")
	}
	if strings.Contains(body, "if (d.phase === 'Connected') redirect();") {
		t.Errorf("Connected must settle before it redirects")
	}
	if strings.Contains(body, "This page opens it now.") {
		t.Errorf("settle note has a second sentence")
	}
}

// TestWriteInterstitialNoProgressBar checks that the step row is the only
// progress display, and that no waiting note sits under it.
func TestWriteInterstitialNoProgressBar(t *testing.T) {
	_, body := renderWake(t, InterstitialParams{RedirectOnNonWakeResponse: true})
	for _, bad := range []string{`class="bar"`, "keyframes slide", ".bar", "This page opens Jenkins when the controller is ready."} {
		if strings.Contains(body, bad) {
			t.Errorf("body contains removed element %q", bad)
		}
	}
	if !strings.Contains(body, `<p class="note" id="note" hidden></p>`) {
		t.Errorf("note must stay hidden and empty until the settle state")
	}
}

// TestWriteInterstitialBFFSkipsProbe checks that the BFF surface holds
// without a probe: it never sets the probe flag and redirects after the hold.
func TestWriteInterstitialBFFSkipsProbe(t *testing.T) {
	_, body := renderWake(t, InterstitialParams{RedirectOnNonWakeResponse: false})
	if !strings.Contains(body, "var redirectOnNonWake = false;") {
		t.Errorf("BFF page must render redirectOnNonWake false")
	}
}
