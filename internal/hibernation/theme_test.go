package hibernation

import (
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
)

// cssBlocks parses the top-level and media-nested rule blocks of a stylesheet
// into selector to declaration map. It keeps only the last block of a selector.
func cssBlocks(t *testing.T, path string) map[string]map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	src := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(raw), "")
	blocks := map[string]map[string]string{}
	for {
		open := strings.Index(src, "{")
		if open < 0 {
			break
		}
		closing := strings.Index(src[open:], "}")
		if closing < 0 {
			break
		}
		closing += open
		selector := src[:open]
		if i := strings.LastIndexAny(selector, "{};"); i >= 0 {
			selector = selector[i+1:]
		}
		selector = strings.Join(strings.Fields(selector), " ")
		decls := map[string]string{}
		for _, d := range strings.Split(src[open+1:closing], ";") {
			name, value, ok := strings.Cut(d, ":")
			if !ok {
				continue
			}
			decls[strings.TrimSpace(name)] = strings.Join(strings.Fields(value), " ")
		}
		if blocks[selector] == nil {
			blocks[selector] = map[string]string{}
		}
		for k, v := range decls {
			blocks[selector][k] = v
		}
		src = src[closing+1:]
	}
	return blocks
}

func checkTokens(t *testing.T, label string, want []token, got map[string]string) {
	t.Helper()
	for _, tok := range want {
		if strings.HasPrefix(tok.Name, "--wake-") {
			continue
		}
		if !strings.EqualFold(got[tok.Name], tok.Value) {
			t.Errorf("%s %s = %q, want %q (tokens.css)", label, tok.Name, got[tok.Name], tok.Value)
		}
	}
}

func TestThemeTokensMatchFrontend(t *testing.T) {
	blocks := cssBlocks(t, "../../frontend/src/styles/tokens.css")
	checkTokens(t, ":root", lightTokens, blocks[":root"])
	checkTokens(t, `html[data-theme="dark"]`, darkTokens, blocks[`html[data-theme="dark"]`])
	for _, a := range accentTokens {
		checkTokens(t, `html[data-accent="`+a.Name+`"]`, a.Light, blocks[`html[data-accent="`+a.Name+`"]`])
		if a.Dark != nil {
			sel := `html[data-theme="dark"][data-accent="` + a.Name + `"]`
			checkTokens(t, sel, a.Dark, blocks[sel])
		}
	}
	// The accent set must match tokens.css for both themes.
	var frontendAccents []string
	for sel := range blocks {
		if strings.HasPrefix(sel, `html[data-accent="`) {
			frontendAccents = append(frontendAccents, sel)
		}
	}
	if len(frontendAccents) != len(accentTokens) {
		t.Errorf("tokens.css has %d light accents, page has %d", len(frontendAccents), len(accentTokens))
	}
	for _, a := range accentTokens {
		if _, ok := blocks[`html[data-accent="`+a.Name+`"]`]; !ok {
			t.Errorf("accent %q missing from tokens.css", a.Name)
		}
	}
}

func TestThemeCSSOrder(t *testing.T) {
	darkBase := strings.Index(themeCSS, `html[data-theme="dark"]{`)
	if darkBase < 0 {
		t.Fatal("dark base rule missing")
	}
	lastLightAccent := strings.LastIndex(themeCSS, `html[data-accent="`)
	if lastLightAccent > darkBase {
		t.Errorf("a light accent rule comes after the dark base rule")
	}
	if !strings.Contains(themeCSS, "@media (prefers-color-scheme: dark){") {
		t.Errorf("media block missing")
	}
	if strings.Index(themeCSS, "@media") < darkBase {
		t.Errorf("media block comes before the dark base rule")
	}
}

func TestPreferenceFromRequest(t *testing.T) {
	for _, tt := range []struct {
		name    string
		cookies []*http.Cookie
		want    Preference
	}{
		{name: "no cookie"},
		{name: "dark", cookies: []*http.Cookie{{Name: ThemeCookie, Value: "dark"}}, want: Preference{Theme: "dark"}},
		{name: "light", cookies: []*http.Cookie{{Name: ThemeCookie, Value: "light"}}, want: Preference{Theme: "light"}},
		{name: "injection", cookies: []*http.Cookie{{Name: ThemeCookie, Value: `dark"><x`}}},
		{name: "rust", cookies: []*http.Cookie{{Name: AccentCookie, Value: "rust"}}, want: Preference{Accent: "rust"}},
		{name: "unknown accent", cookies: []*http.Cookie{{Name: AccentCookie, Value: "teal"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := http.NewRequest(http.MethodGet, "http://ci.example.com/", nil)
			for _, c := range tt.cookies {
				r.AddCookie(c)
			}
			if got := PreferenceFromRequest(r); got != tt.want {
				t.Fatalf("PreferenceFromRequest = %+v, want %+v", got, tt.want)
			}
		})
	}
}
