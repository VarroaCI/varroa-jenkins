package startreq

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestCutText_KeepsEachCharacterWhole checks that the 4 KiB cut of a text of a person
// never splits a UTF-8 character.
func TestCutText_KeepsEachCharacterWhole(t *testing.T) {
	for _, c := range []struct {
		name string
		in   string
		want int
	}{
		{"short text", "text", 4},
		{"exact limit with a two-byte character", strings.Repeat("a", 4094) + "é", 4096},
		{"limit inside a two-byte character", strings.Repeat("a", 4095) + "é" + "b", 4095},
		{"limit inside a four-byte character", strings.Repeat("a", 4093) + "😀" + "b", 4093},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := CutText(c.in)
			if len(got) != c.want || !utf8.ValidString(got) {
				t.Errorf("%d bytes, valid %t; want %d bytes", len(got), utf8.ValidString(got), c.want)
			}
		})
	}
}
