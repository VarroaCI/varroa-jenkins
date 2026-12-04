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

// RunLogWindow is one bounded read of a run's console log. Each line number
// counts from one at the start of the console object, as the log stream
// counts. StartLine and EndLine are zero when Text holds no line.
type RunLogWindow struct {
	Text           string `json:"text"`
	TotalLines     int64  `json:"totalLines"`
	StartLine      int64  `json:"startLine"`
	EndLine        int64  `json:"endLine"`
	FirstErrorLine int64  `json:"firstErrorLine"`
	Truncated      bool   `json:"truncated"`
}

// buildRunLogWindow selects count lines of all. A fromLine of zero selects
// the last count lines (the tail). Any other fromLine selects count lines
// that start at that line, counted from one. The text drops ANSI escapes
// and keeps its JSON-encoded length within budget. When the budget cuts
// lines, a tail keeps its end and a window keeps its start.
func buildRunLogWindow(all []runLogLine, fromLine int64, count int, budget int) RunLogWindow {
	total := int64(len(all))
	w := RunLogWindow{TotalLines: total, FirstErrorLine: computeFirstErrorLine(all)}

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

	sel := all[start:end]
	texts := make([]string, len(sel))
	for i, ln := range sel {
		texts[i] = stripANSIEscapes(ln.Text)
	}

	lo, hi := 0, len(sel)
	used := 0
	if fromLine == 0 {
		i := len(sel) - 1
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
		for ; i < len(sel); i++ {
			enc := runLogEncodedLen(texts[i])
			if used+enc > budget {
				break
			}
			used += enc
		}
		hi = i
	}

	kept := hi - lo
	w.Truncated = kept < len(sel)
	if kept == 0 {
		// One line can exceed the whole budget. JSON encodes one byte in at
		// most six bytes, so budget/6 bytes of the line always fit.
		b := 0
		if fromLine == 0 {
			b = len(sel) - 1
			texts[b] = cutRunLogLineTail(texts[b], budget/6)
		} else {
			texts[b] = cutRunLogLine(texts[b], budget/6)
		}
		lo, hi = b, b+1
	}

	w.Text = strings.Join(texts[lo:hi], "\n")
	w.StartLine = sel[lo].N
	w.EndLine = sel[hi-1].N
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
