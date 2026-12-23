package shim

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// chunkMax bounds the text of one chunk. bodyMax is the limit of the route
	// for the JSON body, and escapes can make the body larger than the text.
	chunkMax = 32 << 10
	bodyMax  = 64 << 10
	// gapMax is the space that a chunk keeps for the line of gapLine.
	gapMax = 256

	requestTimeout = 30 * time.Second
	retryDelayMax  = 30 * time.Second
)

// statusError is an answer that is not a success. It holds no response body.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("the server answered %d", int(e)) }

// reporter sends the reports of one run.
type reporter struct {
	cfg    Config
	client *http.Client
	base   string

	// mu covers a whole send, so the chunks of both streams arrive in the order
	// of seq. The server drops a chunk whose seq is not above the last one.
	mu     sync.Mutex
	seq    int64
	closed bool
	// lost counts the bytes of the chunks that failed since the last success.
	lost int
}

func newReporter(cfg Config) *reporter {
	return &reporter{
		cfg:    cfg,
		client: newClient(cfg.TrustBundle, requestTimeout),
		base:   cfg.APIURL + "/task-runs/" + url.PathEscape(cfg.RunID) + "/",
	}
}

// newClient trusts the system roots and the trust bundle. It reads no proxy
// setting, because the environment belongs to the task. It follows no redirect,
// because a report goes only to the server of the run.
func newClient(bundle string, timeout time.Duration) *http.Client {
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if pem, err := os.ReadFile(bundle); err == nil {
		roots.AppendCertsFromPEM(pem)
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// request sends one request with the header that the gateway replaces. The
// gateway adds no header to a request that has none.
func request(ctx context.Context, client *http.Client, method, target string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+placeholder)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return client.Do(req)
}

func (r *reporter) once(ctx context.Context, method, route string, body []byte) ([]byte, error) {
	resp, err := request(ctx, r.client, method, r.base+route, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // The body is read or dropped.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, statusError(resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, taskFileMax+1))
	if err == nil && len(raw) > taskFileMax {
		return nil, errors.New("the answer is too large")
	}
	return raw, err
}

// call sends one report. It repeats a request that got no answer, 429, or a 5xx.
// Each other status is final, and 409 is one of them. A 409 to a repeated PUT is a
// success: an earlier attempt stored the file, and its answer was lost.
func (r *reporter) call(ctx context.Context, method, route string, body []byte) ([]byte, error) {
	return r.repeat(ctx, method, func() ([]byte, error) { return r.once(ctx, method, route, body) })
}

func (r *reporter) repeat(ctx context.Context, method string, send func() ([]byte, error)) ([]byte, error) {
	until := time.Now().Add(r.cfg.retryFor)
	if d := r.cfg.Deadline; !d.IsZero() && d.Before(until) {
		until = d
	}
	repeated := false
	for delay := r.cfg.retryDelay; ; delay = min(2*delay, retryDelayMax) {
		raw, err := send()
		var status statusError
		final := errors.As(err, &status) && status < 500 && status != http.StatusTooManyRequests
		if repeated && method == http.MethodPut && status == http.StatusConflict {
			return nil, nil
		}
		repeated = true
		if err == nil || final || time.Now().Add(delay).After(until) {
			return raw, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
	}
}

func (r *reporter) taskFile(ctx context.Context) ([]byte, error) {
	return r.call(ctx, http.MethodGet, "task", nil)
}

// heartbeats sends a heartbeat at each interval until the returned function runs.
// A lost heartbeat is not repeated, because the next one has the same content.
func (r *reporter) heartbeats(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(r.cfg.heartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_, _ = r.once(ctx, http.MethodPost, "heartbeat", nil)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// output sends one chunk. A chunk that the server refuses is lost: the shim
// writes the text to no other place, because it is content of the tenant. The next
// chunk that arrives starts with a line that names the gap. A lost chunk keeps its
// seq, because the server can have stored it without an answer.
func (r *reporter) output(ctx context.Context, stream, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.seq++
	_, err := r.call(ctx, http.MethodPost, "output", encodeChunk(r.seq, stream, gapLine(r.lost)+text))
	if err == nil {
		r.lost = 0
		return
	}
	r.lost += len(text)
	var status statusError
	if errors.As(err, &status) && status == http.StatusConflict {
		// The run ended, so the server refuses each later chunk too.
		r.closed = true
	}
}

// gapLine returns the line that names lost output, or nothing. The number is an
// upper bound, because the server can have stored a chunk without an answer.
func gapLine(lost int) string {
	if lost == 0 {
		return ""
	}
	return fmt.Sprintf("varroa: the transcript has a gap here: at most %d bytes of output are missing\n", lost)
}

// note sends one line of the shim itself.
func (r *reporter) note(ctx context.Context, text string) {
	r.output(ctx, "stderr", "varroa: "+text+"\n")
}

func encodeChunk(seq int64, stream, text string) []byte {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	// A struct of numbers and strings always encodes.
	_ = enc.Encode(struct {
		Seq    int64  `json:"seq"`
		Stream string `json:"stream"`
		Text   string `json:"text"`
	}{seq, stream, text})
	return out.Bytes()
}

// copyOutput sends the data of one stream until its end. After the command
// ended, it also stops when no data comes or when drainFor is over, because a
// process outside the process group can hold the pipe open.
func (r *reporter) copyOutput(ctx context.Context, stream string, src *os.File, ended <-chan struct{}) {
	var (
		buf     []byte
		sent    time.Time
		drainTo time.Time
		part    = make([]byte, chunkMax)
	)
	for {
		// over is read before the data. The command can write its last line between
		// an idle read and its end.
		over := isClosed(ended)
		_ = src.SetReadDeadline(time.Now().Add(r.cfg.flushEvery))
		n, err := src.Read(part)
		buf = append(buf, part[:n]...)
		idle := errors.Is(err, os.ErrDeadlineExceeded)
		last := err != nil && !idle
		if over {
			if drainTo.IsZero() {
				drainTo = time.Now().Add(r.cfg.drainFor)
			}
			last = last || idle || time.Now().After(drainTo)
		}
		// Between two flushes only full chunks go out, because the server bounds
		// the number of chunks of a run.
		flush := last || time.Since(sent) >= r.cfg.flushEvery
		for flush || len(buf) > chunkMax-gapMax {
			n := cut(buf, chunkMax-gapMax, last)
			if n == 0 {
				break
			}
			r.output(ctx, stream, string(buf[:n]))
			buf = buf[n:]
		}
		if flush {
			sent = time.Now()
		}
		if last {
			return
		}
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// cut returns the length of the next chunk of buf, or 0 when buf holds no full
// line yet. A chunk ends at a line end. A line above the limit is cut between two
// characters. all also sends a last line that has no end.
func cut(buf []byte, limit int, all bool) int {
	n := bytes.LastIndexByte(buf[:min(len(buf), limit)], '\n') + 1
	if n == 0 {
		if len(buf) <= limit && !all {
			return 0
		}
		n = min(len(buf), limit)
		for back := 1; back < utf8.UTFMax && n > 1 && n < len(buf) && !utf8.RuneStart(buf[n]); back++ {
			n--
		}
	}
	if n > 1 && len(encodeChunk(1<<53, "stdout", string(buf[:n]))) > bodyMax-gapMax {
		return cut(buf, n/2, true)
	}
	return n
}

// file sends one report file of the command when it exists. A file that Varroa
// cannot store changes no exit code, so the reason goes into the transcript.
func (r *reporter) file(ctx context.Context, path, route string, limit int64) {
	raw, err := readReport(path, limit)
	if err == nil && raw == nil {
		return
	}
	if err == nil {
		_, err = r.call(ctx, http.MethodPut, route, raw)
	}
	if err != nil {
		r.note(ctx, fmt.Sprintf("%s is not stored: %v", filepath.Base(path), err))
	}
}

// exit reports the exit code. It is the last report of a run.
func (r *reporter) exit(ctx context.Context, code int) {
	_, _ = r.call(ctx, http.MethodPost, "exit", fmt.Appendf(nil, `{"code":%d}`, code))
}
