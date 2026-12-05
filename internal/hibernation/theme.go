package hibernation

import (
	"net/http"
	"strings"
)

// Cookie names written by the dashboard. They hold only a theme name and an
// accent name, so a wake page can read them on any host in the cookie domain.
const (
	ThemeCookie  = "varroa-theme"
	AccentCookie = "varroa-accent"
)

// Preference is the dashboard theme and accent that a wake page applies.
// An empty field means the page follows the browser setting.
type Preference struct {
	Theme  string
	Accent string
}

// PreferenceFromRequest reads the theme cookies. It accepts only the known
// values, because the page writes them into HTML attributes.
func PreferenceFromRequest(r *http.Request) Preference {
	var p Preference
	if c, err := r.Cookie(ThemeCookie); err == nil && (c.Value == "light" || c.Value == "dark") {
		p.Theme = c.Value
	}
	if c, err := r.Cookie(AccentCookie); err == nil {
		for _, a := range accentTokens {
			if a.Name == c.Value {
				p.Accent = a.Name
			}
		}
	}
	return p
}

type token struct{ Name, Value string }

type accentSet struct {
	Name  string
	Light []token
	Dark  []token
}

// The values below are copied from frontend/src/styles/tokens.css. The test
// TestThemeTokensMatchFrontend compares them with that file.
var lightTokens = []token{
	{"--bg", "#FAF6EC"}, {"--surface", "#FFFFFF"}, {"--surface-2", "#FCF9F1"}, {"--surface-3", "#F2EAD9"},
	{"--border", "#EADFC9"}, {"--border-strong", "#D8C9AC"},
	{"--text", "#2A1B0E"}, {"--text-2", "#6E5A44"},
	{"--accent", "#C2611C"}, {"--accent-soft", "#FAE7D1"}, {"--accent-strong", "#9C4413"},
	{"--accent-fill", "var(--accent-strong)"}, {"--accent-fill-hover", "#883B10"}, {"--on-accent", "#FFFFFF"},
	{"--ok", "#2F8F4E"}, {"--warn", "#C77F0E"}, {"--warn-soft", "#FBEBCB"}, {"--warn-text", "#8A5A06"},
	{"--radius", "14px"}, {"--radius-sm", "9px"},
	{"--shadow-lg", "0 18px 48px rgba(20, 22, 29, .16)"},
	{"--mono", `ui-monospace, "SF Mono", "JetBrains Mono", "Cascadia Code", Menlo, Consolas, monospace`},
	{"--sans", `-apple-system, BlinkMacSystemFont, "Inter", "Segoe UI", Roboto, sans-serif`},
	{"--wake-comb-opacity", ".5"},
}

var darkTokens = []token{
	{"--bg", "#14100A"}, {"--surface", "#1E1710"}, {"--surface-2", "#241C12"}, {"--surface-3", "#2E2316"},
	{"--border", "#332817"}, {"--border-strong", "#473720"},
	{"--text", "#F3E8D6"}, {"--text-2", "#BCA98C"},
	{"--accent-soft", "#3A230F"}, {"--warn-soft", "#2C2310"}, {"--warn-text", "#E5A93A"},
	{"--shadow-lg", "0 18px 48px rgba(0, 0, 0, .6)"},
	{"--accent", "#DB7A30"}, {"--accent-strong", "#E88F4A"},
	{"--accent-fill", "#D9762A"}, {"--accent-fill-hover", "#E88F4A"}, {"--on-accent", "#2A1B0E"},
	{"--wake-comb-opacity", ".38"},
}

// accentTokens lists the accents in tokens.css order. Honey has no dark entry:
// the dark base token sets its accent.
var accentTokens = []accentSet{
	{"honey",
		[]token{{"--accent", "#C2611C"}, {"--accent-soft", "#FAE7D1"}, {"--accent-strong", "#9C4413"}, {"--accent-fill-hover", "#883B10"}},
		nil},
	{"rust",
		[]token{{"--accent", "#A23B1E"}, {"--accent-soft", "#F6E0D6"}, {"--accent-strong", "#7C2A12"}, {"--accent-fill-hover", "#6B240F"}},
		[]token{{"--accent", "#D97A55"}, {"--accent-strong", "#E08060"}, {"--accent-fill", "#D6704C"}, {"--accent-fill-hover", "#E08060"}}},
	{"pollen",
		[]token{{"--accent", "#D69214"}, {"--accent-soft", "#FBEDC9"}, {"--accent-strong", "#8F5808"}, {"--accent-fill-hover", "#7A4B06"}},
		[]token{{"--accent", "#D69214"}, {"--accent-strong", "#EDB53C"}, {"--accent-fill", "#E0A21A"}, {"--accent-fill-hover", "#EDB53C"}}},
	{"propolis",
		[]token{{"--accent", "#7A4A1F"}, {"--accent-soft", "#EEE1CE"}, {"--accent-strong", "#583214"}, {"--accent-fill-hover", "#4A2A11"}},
		[]token{{"--accent", "#BE8E58"}, {"--accent-strong", "#C69963"}, {"--accent-fill", "#B08048"}, {"--accent-fill-hover", "#C69963"}}},
}

func declarations(tokens []token) string {
	var b strings.Builder
	for _, t := range tokens {
		b.WriteString(t.Name + ": " + t.Value + "; ")
	}
	return strings.TrimSpace(b.String())
}

// themeCSS holds the colour rules. The order of the rules sets the cascade:
// the dark rules come after the light accents, and the media rule comes last.
var themeCSS = buildThemeCSS()

// ThemeCSS returns the colour rules of the dashboard palette. A page that
// uses them sets data-theme and data-accent on its html element from a
// Preference. With no theme, the page follows the browser setting.
func ThemeCSS() string {
	return themeCSS
}

func buildThemeCSS() string {
	var b strings.Builder
	b.WriteString(":root{color-scheme: light; " + declarations(lightTokens) + "}\n")
	for _, a := range accentTokens {
		b.WriteString(`html[data-accent="` + a.Name + `"]{` + declarations(a.Light) + "}\n")
	}
	b.WriteString(`html[data-theme="dark"]{color-scheme: dark; ` + declarations(darkTokens) + "}\n")
	for _, a := range accentTokens {
		if a.Dark != nil {
			b.WriteString(`html[data-theme="dark"][data-accent="` + a.Name + `"]{` + declarations(a.Dark) + "}\n")
		}
	}
	b.WriteString("@media (prefers-color-scheme: dark){\n")
	b.WriteString(`html:not([data-theme="light"]){color-scheme: dark; ` + declarations(darkTokens) + "}\n")
	for _, a := range accentTokens {
		if a.Dark != nil {
			b.WriteString(`html:not([data-theme="light"])[data-accent="` + a.Name + `"]{` + declarations(a.Dark) + "}\n")
		}
	}
	b.WriteString("}\n")
	return b.String()
}
