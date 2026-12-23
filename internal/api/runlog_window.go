package api

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// RunLogTextMaxBytes bounds the JSON-encoded text of one get_run_log
// result. The agent loop cuts a whole tool result at 32768 bytes and keeps
// its head, so a longer text loses the end of a tail and the fields that
// sort after text.
const RunLogTextMaxBytes = 28 * 1024

// splitUnfinishedTail holds back the fragment that an unfinished build's
// snapshot may end with. A snapshot of a non-terminal run that does not end
// in a newline ends mid-line, and the live assembler completes that line
// later. It returns the lines without the fragment, the fragment bytes, and
// the fragment's offset (-1 when there is none). A finished run keeps its
// last line.
func splitUnfinishedTail(lines []runLogLine, consoleData []byte, status string) ([]runLogLine, []byte, int64) {
	if runLogIsTerminal(status) || len(consoleData) == 0 || consoleData[len(consoleData)-1] == '\n' || len(lines) == 0 {
		return lines, nil, -1
	}
	last := lines[len(lines)-1]
	fragment := append([]byte(nil), consoleData[last.Off:]...)
	return lines[:len(lines)-1], fragment, last.Off
}

// TextWindow is one bounded read of a text by its lines. Each line number
// counts from one at the start of the text. StartLine and EndLine are zero
// when Text holds no line.
type TextWindow struct {
	Text       string `json:"text"`
	TotalLines int64  `json:"totalLines"`
	StartLine  int64  `json:"startLine"`
	EndLine    int64  `json:"endLine"`
	Truncated  bool   `json:"truncated"`
}

// RunLogWindow is one bounded read of a run's console log. Its line numbers
// count as the log stream counts.
type RunLogWindow struct {
	TextWindow
	FirstErrorLine int64 `json:"firstErrorLine"`
}

// buildRunLogWindow selects the lines of a console log as buildTextWindow
// does. The text drops ANSI escapes.
func buildRunLogWindow(all []runLogLine, fromLine int64, count int, budget int) RunLogWindow {
	return RunLogWindow{
		TextWindow:     buildTextWindow(len(all), func(i int) string { return stripANSIEscapes(all[i].Text) }, fromLine, count, budget),
		FirstErrorLine: computeFirstErrorLine(all),
	}
}

// buildTextWindow selects count lines of the size lines that line returns. A
// fromLine of zero selects the last count lines (the tail). Any other fromLine
// selects count lines that start at that line, counted from one. The text keeps
// its JSON-encoded length within budget. When the budget cuts lines, a tail
// keeps its end and a window keeps its start.
func buildTextWindow(size int, line func(i int) string, fromLine int64, count int, budget int) TextWindow {
	total := int64(size)
	w := TextWindow{TotalLines: total}

	var start, end int64
	if fromLine == 0 {
		start = total - int64(count)
		end = total
	} else {
		start = fromLine - 1
		end = start + int64(count)
	}
	if start < 0 {
		start = 0
	}
	if end > total {
		end = total
	}
	if start >= end {
		return w
	}

	texts := make([]string, end-start)
	for i := range texts {
		texts[i] = line(int(start) + i)
	}

	lo, hi := 0, len(texts)
	used := 0
	if fromLine == 0 {
		i := len(texts) - 1
		for ; i >= 0; i-- {
			enc := runLogEncodedLen(texts[i])
			if used+enc > budget {
				break
			}
			used += enc
		}
		lo = i + 1
	} else {
		i := 0
		for ; i < len(texts); i++ {
			enc := runLogEncodedLen(texts[i])
			if used+enc > budget {
				break
			}
			used += enc
		}
		hi = i
	}

	kept := hi - lo
	w.Truncated = kept < len(texts)
	if kept == 0 {
		// One line can exceed the whole budget. JSON encodes one byte in at
		// most six bytes, so budget/6 bytes of the line always fit.
		b := 0
		if fromLine == 0 {
			b = len(texts) - 1
			texts[b] = cutRunLogLineTail(texts[b], budget/6)
		} else {
			texts[b] = cutRunLogLine(texts[b], budget/6)
		}
		lo, hi = b, b+1
	}

	w.Text = strings.Join(texts[lo:hi], "\n")
	w.StartLine = start + int64(lo) + 1
	w.EndLine = start + int64(hi)
	return w
}

// runLogEncodedLen returns the JSON-encoded length of s, quotes included.
// The quotes of two lines and the escaped newline between them add up to
// the quotes of the joined text, so the sum over the kept lines equals the
// encoded length of the joined text exactly.
func runLogEncodedLen(s string) int {
	b, _ := json.Marshal(s)
	return len(b)
}

// cutRunLogLine shortens s to at most n bytes, keeping its start. The cut
// stays on a UTF-8 rune boundary.
func cutRunLogLine(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// cutRunLogLineTail shortens s to at most n bytes, keeping its end. A tail
// keeps the end of its last line, where a failure reason usually sits. The
// cut stays on a UTF-8 rune boundary.
func cutRunLogLineTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
