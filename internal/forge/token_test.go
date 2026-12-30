package forge

import "testing"

func TestNewTokenDropsLineEnds(t *testing.T) {
	for in, want := range map[string]string{
		"tok": "tok", "tok\n": "tok", "tok\r\n": "tok", "tok\n\n": "tok",
		" tok \n": " tok ", "a\nb\n": "a\nb", "\r\n": "", "": "",
	} {
		got := NewToken([]byte(in))
		if got.Reveal() != want || got.Empty() != (want == "") {
			t.Errorf("NewToken(%q) holds %q, want %q", in, got.Reveal(), want)
		}
	}
}
