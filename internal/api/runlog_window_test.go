package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// windowTestLines returns count synthetic lines of text, numbered from one.
func windowTestLines(count int, text func(n int) string) []runLogLine {
	lines := make([]runLogLine, 0, count)
	for n := 1; n <= count; n++ {
		lines = append(lines, runLogLine{N: int64(n), Text: text(n)})
	}
	return lines
}

func plainWindowLine(n int) string { return fmt.Sprintf("line %d", n) }

func TestBuildRunLogWindowTail(t *testing.T) {
	lines := windowTestLines(600, plainWindowLine)
	w := buildRunLogWindow(lines, 0, 100, RunLogTextMaxBytes)
	if w.TotalLines != 600 || w.StartLine != 501 || w.EndLine != 600 {
		t.Fatalf("window = total %d start %d end %d, want 600/501/600", w.TotalLines, w.StartLine, w.EndLine)
	}
	got := strings.Split(w.Text, "\n")
	if len(got) != 100 || got[0] != "line 501" || got[99] != "line 600" {
		t.Fatalf("text holds %d lines from %q, want 100 from line 501", len(got), got[0])
	}
	if w.Truncated {
		t.Error("Truncated = true, want false for a window within budget")
	}
}

func TestBuildRunLogWindowFromLine(t *testing.T) {
	lines := windowTestLines(600, plainWindowLine)
	w := buildRunLogWindow(lines, 250, 20, RunLogTextMaxBytes)
	if w.StartLine != 250 || w.EndLine != 269 {
		t.Fatalf("start %d end %d, want 250 and 269", w.StartLine, w.EndLine)
	}
	got := strings.Split(w.Text, "\n")
	if len(got) != 20 || got[0] != "line 250" || got[19] != "line 269" {
		t.Fatalf("text = %q, want lines 250 to 269", w.Text)
	}
}

func TestBuildRunLogWindowFromLinePastEnd(t *testing.T) {
	lines := windowTestLines(600, plainWindowLine)
	w := buildRunLogWindow(lines, 601, 100, RunLogTextMaxBytes)
	if w.Text != "" || w.StartLine != 0 || w.EndLine != 0 {
		t.Fatalf("window = %+v, want an empty text and zero lines", w)
	}
	if w.TotalLines != 600 {
		t.Errorf("TotalLines = %d, want 600", w.TotalLines)
	}
}

func TestBuildRunLogWindowEmptyLog(t *testing.T) {
	w := buildRunLogWindow(nil, 0, 100, RunLogTextMaxBytes)
	if w != (RunLogWindow{}) {
		t.Fatalf("window = %+v, want all fields zero", w)
	}
}

func TestBuildRunLogWindowStripsANSIAndNamesFirstError(t *testing.T) {
	lines := windowTestLines(800, func(n int) string {
		if n == 700 {
			return "\x1b[31mERROR: boom\x1b[0m"
		}
		return plainWindowLine(n)
	})
	w := buildRunLogWindow(lines, 0, 100, RunLogTextMaxBytes)
	if w.FirstErrorLine != 700 {
		t.Fatalf("FirstErrorLine = %d, want 700", w.FirstErrorLine)
	}
	at := buildRunLogWindow(lines, 698, 5, RunLogTextMaxBytes)
	if !strings.Contains(at.Text, "\nERROR: boom\n") && !strings.HasSuffix(at.Text, "\nERROR: boom") {
		t.Fatalf("window at 698 = %q, want the plain ERROR line", at.Text)
	}
	if strings.Contains(at.Text, "\x1b") {
		t.Errorf("window text keeps an ANSI escape: %q", at.Text)
	}
}

func TestBuildRunLogWindowCapKeepsTheEndOfATail(t *testing.T) {
	pad := strings.Repeat("x", 290)
	lines := windowTestLines(500, func(n int) string { return fmt.Sprintf("%04d %s", n, pad) })
	w := buildRunLogWindow(lines, 0, 500, RunLogTextMaxBytes)
	if !w.Truncated {
		t.Fatal("Truncated = false, want true")
	}
	if w.EndLine != 500 {
		t.Errorf("EndLine = %d, want 500 (a tail keeps its end)", w.EndLine)
	}
	enc, err := json.Marshal(w.Text)
	if err != nil {
		t.Fatal(err)
	}
	if len(enc) > RunLogTextMaxBytes {
		t.Errorf("encoded text is %d bytes, want at most %d", len(enc), RunLogTextMaxBytes)
	}
}

func TestBuildRunLogWindowCapKeepsTheStartOfAWindow(t *testing.T) {
	pad := strings.Repeat("x", 290)
	lines := windowTestLines(500, func(n int) string { return fmt.Sprintf("%04d %s", n, pad) })
	w := buildRunLogWindow(lines, 1, 500, RunLogTextMaxBytes)
	if !w.Truncated {
		t.Fatal("Truncated = false, want true")
	}
	if w.StartLine != 1 {
		t.Errorf("StartLine = %d, want 1 (a window keeps its start)", w.StartLine)
	}
	if w.EndLine >= 500 {
		t.Errorf("EndLine = %d, want below 500", w.EndLine)
	}
}

func TestBuildRunLogWindowCountsEscapedBytes(t *testing.T) {
	// Each "<" is one raw byte but six encoded bytes (<), so the
	// budget must count the escapes, not the raw bytes.
	const budget = 1000
	text := strings.Repeat("<", 100)
	lines := windowTestLines(3, func(int) string { return text })
	if len(text)*3 > budget {
		t.Fatalf("test setup: raw bytes %d exceed the budget", len(text)*3)
	}
	w := buildRunLogWindow(lines, 0, 3, budget)
	enc, _ := json.Marshal(w.Text)
	if len(enc) > budget {
		t.Fatalf("encoded text is %d bytes, want at most %d", len(enc), budget)
	}
	if !w.Truncated {
		t.Error("Truncated = false, want true: the escaped text is over budget")
	}
}

func TestBuildRunLogWindowTailKeepsTheEndOfOneLongLine(t *testing.T) {
	long := "start " + strings.Repeat("a", 100*1024) + " END-REASON"
	lines := windowTestLines(1, func(int) string { return long })
	w := buildRunLogWindow(lines, 0, 1, RunLogTextMaxBytes)
	if !w.Truncated {
		t.Fatal("Truncated = false, want true")
	}
	if !strings.HasSuffix(w.Text, "END-REASON") {
		t.Fatalf("tail lost the end of its line: suffix %q", w.Text[len(w.Text)-20:])
	}
}

func TestBuildRunLogWindowCutsOneLongLine(t *testing.T) {
	long := strings.Repeat("a", 100*1024)
	lines := windowTestLines(1, func(int) string { return long })
	w := buildRunLogWindow(lines, 0, 1, RunLogTextMaxBytes)
	if !w.Truncated {
		t.Fatal("Truncated = false, want true")
	}
	if want := RunLogTextMaxBytes / 6; len(w.Text) != want {
		t.Fatalf("text is %d bytes, want %d", len(w.Text), want)
	}
	if w.StartLine != 1 || w.EndLine != 1 {
		t.Errorf("start %d end %d, want 1 and 1", w.StartLine, w.EndLine)
	}
}
