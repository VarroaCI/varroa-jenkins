package secretstest

import (
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// formLineMin is the length from which one line of a value counts as a value. A
// shorter line, such as the empty one, can be in any text.
const formLineMin = 16

// Forms returns each form in which a part of Varroa can write one of values: the
// text, its JSON and XML form, UTF-16, and the Base64 text. A long line of a value
// counts as a value, because a log can hold one line of a key.
func Forms(t *testing.T, values ...string) []string {
	t.Helper()
	var forms []string
	for _, value := range values {
		if value == "" {
			t.Fatal("an empty value has no form")
		}
		texts := []string{value}
		for _, line := range strings.Split(value, "\n") {
			if len(line) >= formLineMin {
				texts = append(texts, line)
			}
		}
		for _, text := range texts {
			quoted, err := json.Marshal(text)
			if err != nil {
				t.Fatal(err)
			}
			var escaped strings.Builder
			if err := xml.EscapeText(&escaped, []byte(text)); err != nil {
				t.Fatal(err)
			}
			var wide []byte
			for _, unit := range utf16.Encode([]rune(text)) {
				wide = append(wide, byte(unit>>8), byte(unit))
			}
			forms = append(forms, text, strings.Trim(string(quoted), `"`), escaped.String(), string(wide),
				base64.RawStdEncoding.EncodeToString([]byte(text)), base64.RawURLEncoding.EncodeToString([]byte(text)))
		}
	}
	slices.Sort(forms)
	return slices.Compact(forms)
}

// Holds says whether output has one of forms.
func Holds(output string, forms []string) bool {
	return slices.ContainsFunc(forms, func(form string) bool { return strings.Contains(output, form) })
}
