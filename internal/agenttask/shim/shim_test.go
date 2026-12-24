package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

const runID = "0192f0a1-1c2d-7abc-9def-0123456789ab"

type chunk struct {
	Seq    int64  `json:"seq"`
	Stream string `json:"stream"`
	Text   string `json:"text"`
}

// server records the reports of one run.
type server struct {
	*httptest.Server
	task string
	// answer replaces the success of a route when it returns a status.
	answer func(route string, n int) int

	mu     sync.Mutex
	calls  []string
	count  map[string]int
	chunks []chunk
	bodies map[string]string
}

func newServer(t *testing.T, task string) *server {
	t.Helper()
	s := &server{task: task, count: map[string]int{}, bodies: map[string]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer placeholder" {
			t.Errorf("%s %s has the header %q, want the placeholder", r.Method, r.URL.Path, got)
		}
		body, _ := io.ReadAll(r.Body)
		route := strings.TrimPrefix(r.URL.Path, "/api/v1/task-runs/"+runID+"/")
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, r.Method+" "+route)
		s.count[route]++
		if s.answer != nil {
			if status := s.answer(route, s.count[route]); status != 0 {
				w.WriteHeader(status)
				return
			}
		}
		switch route {
		case "task":
			_, _ = io.WriteString(w, s.task)
			return
		case "output":
			var c chunk
			if err := json.Unmarshal(body, &c); err != nil || len(body) > bodyMax || c.Text == "" {
				t.Errorf("chunk of %d bytes: %v", len(body), err)
			}
			s.chunks = append(s.chunks, c)
		default:
			s.bodies[route] = string(body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *server) text(stream string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out strings.Builder
	for _, c := range s.chunks {
		if c.Stream == stream {
			out.WriteString(c.Text)
		}
	}
	return out.String()
}

func (s *server) config(t *testing.T) Config {
	t.Helper()
	root := t.TempDir()
	cfg := Config{
		RunID: runID, APIURL: s.URL + "/api/v1",
		TrustBundle: filepath.Join(root, "bundle.pem"), InDir: filepath.Join(root, "in"), OutDir: filepath.Join(root, "out"),
		Workspace: filepath.Join(root, "workspace"), Home: filepath.Join(root, "home"),
		flushEvery: 20 * time.Millisecond, retryDelay: time.Millisecond, retryFor: 20 * time.Second,
	}
	for _, dir := range []string{cfg.InDir, cfg.OutDir, cfg.Workspace} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

// helper returns the command that runs one mode of TestHelperProcess.
func helper(t *testing.T, args ...string) []string {
	t.Helper()
	t.Setenv("SHIM_HELPER", "1")
	return append([]string{os.Args[0], "-test.run=^TestHelperProcess$", "--"}, args...)
}

// TestMain makes the test binary a git that only records its arguments, when a
// link with the name git starts it.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) != "git" {
		os.Exit(m.Run())
	}
	f, err := os.OpenFile(os.Getenv("SHIM_GIT_LOG"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		os.Exit(1)
	}
	if json.NewEncoder(f).Encode(os.Args[1:]) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// TestHelperProcess is the command of a run. It is no test on its own.
func TestHelperProcess(_ *testing.T) {
	if os.Getenv("SHIM_HELPER") != "1" {
		return
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	switch args[0] {
	case "exit":
		code, _ := strconv.Atoi(args[1])
		os.Exit(code)
	case "env":
		_ = json.NewEncoder(os.Stdout).Encode(os.Environ())
	case "task":
		raw, err := os.ReadFile(os.Getenv("VARROA_TASK_FILE"))
		if err != nil {
			os.Exit(1)
		}
		fmt.Println(string(raw))
		dir, _ := os.Getwd()
		fmt.Fprintln(os.Stderr, "in", filepath.Base(dir))
	case "lines":
		n, _ := strconv.Atoi(args[1])
		for i := range n {
			fmt.Println("line", i)
		}
		fmt.Print("the end")
	case "write":
		for i := 1; i+1 < len(args); i += 2 {
			if err := os.WriteFile(filepath.Join(os.Getenv("VARROA_OUT_DIR"), args[i]), []byte(args[i+1]), 0o600); err != nil {
				os.Exit(1)
			}
		}
	case "wait":
		// The child shares the process group, so the signal must reach it too.
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		if len(args) == 1 {
			child := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "--", "wait", "child")
			child.Stdout = os.Stdout
			if child.Start() != nil {
				os.Exit(1)
			}
			<-ch
			_ = child.Wait()
			os.Exit(7)
		}
		fmt.Println("ready")
		<-ch
		fmt.Println("child got the signal")
	case "leave":
		// The child inherits the lock and holds it until its own end.
		lock, err := os.Create(args[1])
		if err != nil || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX) != nil {
			os.Exit(1)
		}
		child := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "--", "stay")
		child.Stdout = os.Stdout
		child.ExtraFiles = []*os.File{lock}
		if child.Start() != nil {
			os.Exit(1)
		}
	case "stay":
		time.Sleep(time.Minute)
	case "kill":
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
	os.Exit(0)
}

const plainTask = `{"goal":"g","probe":false,"workspace":null,"reachEnv":[]}`

// TestRunFollowsTheContract is a harness that reads only the task file. Its
// transcript and its exit code reach the run.
func TestRunFollowsTheContract(t *testing.T) {
	s := newServer(t, plainTask)
	cfg := s.config(t)
	if code := Run(context.Background(), cfg, helper(t, "task")); code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	if got := s.text("stdout"); got != plainTask+"\n" {
		t.Errorf("stdout = %q", got)
	}
	if got := s.text("stderr"); got != "in workspace\n" {
		t.Errorf("stderr = %q", got)
	}
	if got := s.bodies["exit"]; got != `{"code":0}` {
		t.Errorf("exit report = %s", got)
	}
	info, err := os.Stat(filepath.Join(cfg.InDir, "task.json"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("task file = %v, %v", info, err)
	}
	if first, last := s.calls[0], s.calls[len(s.calls)-1]; first != "GET task" || last != "POST exit" {
		t.Errorf("calls = %v", s.calls)
	}
}

func TestChildEnv(t *testing.T) {
	s := newServer(t, `{"reachEnv":["OPENAI_API_KEY","VARROA_OUT_DIR"]}`)
	cfg := s.config(t)
	argv := helper(t, "env")
	t.Setenv("HOME", "/")
	t.Setenv("OPENAI_API_KEY", "from the image")
	t.Setenv("KEPT", "yes")
	t.Setenv("CURL_CA_BUNDLE", "/cacert.pem")
	t.Setenv("NIX_SSL_CERT_FILE", "/nix/ca-bundle.crt")
	if code := Run(context.Background(), cfg, argv); code != 0 {
		t.Fatalf("exit code = %d: %s", code, s.text("stderr"))
	}
	var env []string
	if err := json.Unmarshal([]byte(s.text("stdout")), &env); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"KEPT": "yes", "OPENAI_API_KEY": "placeholder", "HOME": cfg.Home,
		"VARROA_TASK_FILE": filepath.Join(cfg.InDir, "task.json"), "VARROA_OUT_DIR": cfg.OutDir, "VARROA_MCP_URL": s.URL + "/api/v1/mcp",
		"SSL_CERT_FILE": cfg.TrustBundle, "GIT_SSL_CAINFO": cfg.TrustBundle, "NODE_EXTRA_CA_CERTS": cfg.TrustBundle, "REQUESTS_CA_BUNDLE": cfg.TrustBundle,
		"CURL_CA_BUNDLE": cfg.TrustBundle, "NIX_SSL_CERT_FILE": cfg.TrustBundle,
	}
	for name, value := range want {
		if got := lookup(env, name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
}

func TestChildEnvKeepsAWritableHome(t *testing.T) {
	home := t.TempDir()
	cfg := Config{Home: filepath.Join(home, "other")}
	for name, tc := range map[string]struct{ home, want string }{
		"writable": {home, home}, "empty": {"", cfg.Home}, "root": {"/", cfg.Home}, "absent": {filepath.Join(home, "no"), cfg.Home},
	} {
		env, err := childEnv(cfg, task{}, "", []string{"HOME=" + tc.home})
		if err != nil || lookup(env, "HOME") != tc.want {
			t.Errorf("%s: HOME = %q, %v", name, lookup(env, "HOME"), err)
		}
	}
	env, err := childEnv(Config{Home: home, Workspace: "/w"}, task{Workspace: &workspace{}}, "",
		[]string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=a"})
	if err != nil || lookup(env, "GIT_CONFIG_COUNT") != "2" || lookup(env, "GIT_CONFIG_VALUE_0") != "a" || lookup(env, "GIT_CONFIG_VALUE_1") != "/w" {
		t.Errorf("git config = %v, %v", env, err)
	}
}

// TestOutputOrder checks that no line is lost, that seq grows by 1, and that a
// repeated chunk keeps its seq.
func TestOutputOrder(t *testing.T) {
	s := newServer(t, plainTask)
	s.answer = func(route string, n int) int {
		if route == "output" && n == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	const lines = 20000
	if code := Run(context.Background(), s.config(t), helper(t, "lines", strconv.Itoa(lines))); code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	var want strings.Builder
	for i := range lines {
		fmt.Fprintln(&want, "line", i)
	}
	want.WriteString("the end")
	if s.text("stdout") != want.String() {
		t.Error("the transcript differs from the output")
	}
	for i, c := range s.chunks {
		if c.Seq != int64(i+1) {
			t.Fatalf("chunk %d has the seq %d", i, c.Seq)
		}
		if len(c.Text) > chunkMax || (i < len(s.chunks)-1 && !strings.HasSuffix(c.Text, "\n")) {
			t.Errorf("chunk %d has %d bytes and does not end at a line end", i, len(c.Text))
		}
	}
}

func TestCut(t *testing.T) {
	line := strings.Repeat("a", 100) + "\n"
	for name, tc := range map[string]struct {
		buf  string
		all  bool
		want int
	}{
		"empty":             {"", true, 0},
		"no full line":      {"abc", false, 0},
		"the last line":     {"abc", true, 3},
		"to the line end":   {"ab\ncd", true, 3},
		"many lines":        {strings.Repeat(line, 1000), false, chunkMax / 101 * 101},
		"one long line":     {strings.Repeat("a", chunkMax+5), false, chunkMax},
		"between two runes": {"a" + strings.Repeat("é", chunkMax), false, chunkMax - 1},
	} {
		if got := cut([]byte(tc.buf), chunkMax, tc.all); got != tc.want {
			t.Errorf("%s = %d, want %d", name, got, tc.want)
		}
	}
	// Each of these bytes becomes six bytes in JSON.
	for _, hard := range []string{"\x01", "\xff"} {
		buf := bytes.Repeat([]byte(hard), 2*chunkMax)
		for len(buf) > 0 {
			n := cut(buf, chunkMax, true)
			if size := len(encodeChunk(1<<53, "stdout", string(buf[:n]))); n == 0 || size > bodyMax {
				t.Fatalf("a chunk of %d bytes has a body of %d bytes", n, size)
			}
			buf = buf[n:]
		}
	}
	text := strings.Repeat("\u2028é", chunkMax)
	for buf := []byte(text); len(buf) > 0; {
		n := cut(buf, chunkMax, true)
		if !utf8.Valid(buf[:n]) {
			t.Fatal("a cut splits a character")
		}
		buf = buf[n:]
	}
}

func TestExitCodes(t *testing.T) {
	for name, tc := range map[string]struct {
		argv []string
		want int
	}{
		"its own code": {[]string{"exit", "3"}, 3},
		"a signal":     {[]string{"kill"}, 128 + int(syscall.SIGKILL)},
	} {
		s := newServer(t, plainTask)
		if got := Run(context.Background(), s.config(t), helper(t, tc.argv...)); got != tc.want {
			t.Errorf("%s: exit code = %d, want %d", name, got, tc.want)
		}
		if got := s.bodies["exit"]; got != fmt.Sprintf(`{"code":%d}`, tc.want) {
			t.Errorf("%s: exit report = %s", name, got)
		}
	}
}

// TestAFailedStepEndsWith125 covers each step before the command. The transcript
// holds one line with the reason.
func TestAFailedStepEndsWith125(t *testing.T) {
	const withWorkspace = `{"workspace":{"repository":"https://git.example.com/a/b","fetchRef":""}}`
	for name, tc := range map[string]struct {
		task   string
		argv   []string
		answer int
		change func(*Config)
		reason string
	}{
		"no command":      {task: plainTask, reason: "the task has no command"},
		"no program":      {task: plainTask, argv: []string{"/no/such/program"}, reason: "start the command"},
		"no task":         {task: plainTask, argv: []string{"x"}, answer: http.StatusForbidden, reason: "read the task: the server answered 403"},
		"no valid task":   {task: "[]", argv: []string{"x"}, reason: "the task file is not valid"},
		"no in directory": {task: plainTask, argv: []string{"x"}, change: func(c *Config) { c.InDir += "/no" }, reason: "write the task file"},
		"no base commit":  {task: withWorkspace, argv: []string{"x"}, reason: "VARROA_BASE_COMMIT is not set"},
	} {
		s := newServer(t, tc.task)
		s.answer = func(route string, _ int) int {
			if route == "task" {
				return tc.answer
			}
			return 0
		}
		cfg := s.config(t)
		if tc.change != nil {
			tc.change(&cfg)
		}
		if got := Run(context.Background(), cfg, tc.argv); got != ExitNotStarted {
			t.Errorf("%s: exit code = %d, want 125", name, got)
		}
		if len(s.chunks) != 1 || !strings.Contains(s.chunks[0].Text, tc.reason) || s.bodies["exit"] != `{"code":125}` {
			t.Errorf("%s: chunks = %v, exit = %s", name, s.chunks, s.bodies["exit"])
		}
	}
}

func TestReportFiles(t *testing.T) {
	big := `"` + strings.Repeat("a", usageFileMax) + `"`
	for name, tc := range map[string]struct {
		argv   []string
		result string
		usage  string
		notes  []string
	}{
		"none":         {argv: []string{"exit", "0"}},
		"both":         {argv: []string{"write", "result.json", `{"summary":"s"}`, "usage.json", `{"tokens":1}`}, result: `{"summary":"s"}`, usage: `{"tokens":1}`},
		"too large":    {argv: []string{"write", "result.json", `{}`, "usage.json", big}, result: `{}`, notes: []string{"usage.json is not stored"}},
		"no JSON":      {argv: []string{"write", "result.json", "{"}, notes: []string{"result.json is not stored: it is not valid JSON"}},
		"an empty one": {argv: []string{"write", "result.json", ""}, notes: []string{"result.json is not stored"}},
	} {
		s := newServer(t, plainTask)
		if code := Run(context.Background(), s.config(t), helper(t, tc.argv...)); code != 0 {
			t.Errorf("%s: exit code = %d", name, code)
		}
		if s.bodies["result"] != tc.result || s.bodies["usage"] != tc.usage {
			t.Errorf("%s: reports = %v", name, s.bodies)
		}
		notes := s.text("stderr")
		for _, note := range tc.notes {
			if !strings.Contains(notes, note) {
				t.Errorf("%s: stderr = %q, want %q", name, notes, note)
			}
		}
		if len(tc.notes) == 0 && notes != "" {
			t.Errorf("%s: stderr = %q", name, notes)
		}
	}
}

// TestSignalReachesTheProcessGroup ends the context while the command and its
// child wait. Both get SIGTERM, and the reports still go out.
func TestSignalReachesTheProcessGroup(t *testing.T) {
	s := newServer(t, plainTask)
	cfg := s.config(t)
	argv := helper(t, "wait")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if strings.Contains(s.text("stdout"), "ready") {
				cancel()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	if code := Run(ctx, cfg, argv); code != 7 || s.bodies["exit"] != `{"code":7}` {
		t.Errorf("exit code = %d, report = %s", code, s.bodies["exit"])
	}
	if got := s.text("stdout"); !strings.Contains(got, "child got the signal") {
		t.Errorf("stdout = %q", got)
	}
}

// TestAProcessLeftBehindDoesNotHoldTheRun covers a command that ends before a
// process that it started. The run ends, and that process ends too. The test reads
// a lock and not the PID, because an ended process that nobody waits for keeps
// its PID.
func TestAProcessLeftBehindDoesNotHoldTheRun(t *testing.T) {
	s := newServer(t, plainTask)
	done := make(chan int, 1)
	path := filepath.Join(t.TempDir(), "lock")
	cfg, argv := s.config(t), helper(t, "leave", path)
	go func() { done <- Run(context.Background(), cfg, argv) }()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit code = %d", code)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the run waits for the process that the command left")
	}
	lock, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close() //nolint:errcheck // The test only reads the lock.
	for range 1000 {
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("the process that the command left still runs: %v", err)
}

func TestHeartbeat(t *testing.T) {
	s := newServer(t, plainTask)
	cfg := s.config(t)
	cfg.heartbeatEvery = 5 * time.Millisecond
	argv := helper(t, "wait")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			s.mu.Lock()
			beats := s.count["heartbeat"]
			s.mu.Unlock()
			if beats >= 3 && strings.Contains(s.text("stdout"), "ready") {
				cancel()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	Run(ctx, cfg, argv)
	if got := (Config{}).withDefaults().heartbeatEvery; got != 15*time.Second {
		t.Errorf("the default interval = %s", got)
	}
}

// TestRepeats checks which answers the shim repeats. A 409 is final.
func TestRepeats(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusServiceUnavailable: 3, http.StatusTooManyRequests: 3, http.StatusInternalServerError: 3,
		http.StatusConflict: 1, http.StatusForbidden: 1, http.StatusUnprocessableEntity: 1, http.StatusFound: 1,
	} {
		s := newServer(t, plainTask)
		s.answer = func(_ string, n int) int {
			if n < 3 {
				return status
			}
			return 0
		}
		rep := newReporter(s.config(t).withDefaults())
		rep.exit(context.Background(), 0)
		if got := s.count["exit"]; got != want {
			t.Errorf("%d: %d requests, want %d", status, got, want)
		}
	}
	s := newServer(t, plainTask)
	s.answer = func(string, int) int { return http.StatusServiceUnavailable }
	cfg := s.config(t)
	cfg.Deadline = time.Now().Add(-time.Hour)
	newReporter(cfg.withDefaults()).exit(context.Background(), 0)
	if got := s.count["exit"]; got != 1 {
		t.Errorf("%d requests after the deadline, want 1", got)
	}
}

// TestAnEndedRunGetsNoMoreOutput checks that a 409 stops the chunks and not the
// command.
func TestAnEndedRunGetsNoMoreOutput(t *testing.T) {
	s := newServer(t, plainTask)
	s.answer = func(route string, _ int) int {
		if route == "output" {
			return http.StatusConflict
		}
		return 0
	}
	if code := Run(context.Background(), s.config(t), helper(t, "lines", "20000")); code != 0 {
		t.Errorf("exit code = %d", code)
	}
	if got := s.count["output"]; got != 1 {
		t.Errorf("%d chunks after a 409, want 1", got)
	}
}

// TestAFileStoredByAnEarlierAttempt loses the answer of the first attempt. The
// 409 to the second one is no failure. A 409 to the first attempt is one.
func TestAFileStoredByAnEarlierAttempt(t *testing.T) {
	for first, notes := range map[int]string{
		http.StatusBadGateway: "",
		http.StatusConflict:   "varroa: result.json is not stored: the server answered 409\nvarroa: usage.json is not stored: the server answered 409\n",
	} {
		s := newServer(t, plainTask)
		s.answer = func(route string, n int) int {
			switch {
			case route != "result" && route != "usage":
				return 0
			case n == 1:
				return first
			}
			return http.StatusConflict
		}
		if code := Run(context.Background(), s.config(t), helper(t, "write", "result.json", "{}", "usage.json", "{}")); code != 0 {
			t.Errorf("%d: exit code = %d", first, code)
		}
		if got := s.text("stderr"); got != notes {
			t.Errorf("%d: stderr = %q, want %q", first, got, notes)
		}
	}
}

// TestAGapIsNamed loses two chunks. The next chunk names the gap one time, and it
// stays in the limits of the route also when it is full.
func TestAGapIsNamed(t *testing.T) {
	s := newServer(t, plainTask)
	s.answer = func(_ string, n int) int {
		if n == 2 || n == 3 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	cfg := s.config(t)
	cfg.retryFor = time.Nanosecond
	rep := newReporter(cfg.withDefaults())
	hard := bytes.Repeat([]byte{1}, chunkMax)
	full := string(hard[:cut(hard, chunkMax-gapMax, true)])
	for _, text := range []string{"a\n", "bb\n", "ccc\n", full, "d\n"} {
		rep.output(context.Background(), "stdout", text)
	}
	want := []chunk{
		{1, "stdout", "a\n"},
		{4, "stdout", "varroa: the transcript has a gap here: at most 7 bytes of output are missing\n" + full},
		{5, "stdout", "d\n"},
	}
	if !slices.Equal(s.chunks, want) {
		t.Errorf("chunks = %.300q", fmt.Sprint(s.chunks))
	}
	if n := len(gapLine(1 << 62)); n > gapMax {
		t.Errorf("the line of a gap has %d bytes, and a chunk keeps %d", n, gapMax)
	}
}

// TestOnlyFullChunksBetweenTwoFlushes writes fast output. Only the first chunk and
// the last one can be short.
func TestOnlyFullChunksBetweenTwoFlushes(t *testing.T) {
	s := newServer(t, plainTask)
	cfg := s.config(t)
	cfg.flushEvery = time.Hour
	src, dst, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close() //nolint:errcheck // The read side has no data to lose.
	want := strings.Repeat("0123456789\n", 100000)
	go func() {
		_, _ = io.WriteString(dst, want)
		_ = dst.Close()
	}()
	newReporter(cfg.withDefaults()).copyOutput(context.Background(), "stdout", src, make(chan struct{}))
	if s.text("stdout") != want {
		t.Error("the transcript differs from the output")
	}
	short := 0
	for _, c := range s.chunks {
		if len(c.Text) < chunkMax-2*gapMax {
			short++
		}
	}
	if short > 3 {
		t.Errorf("%d of %d chunks are short", short, len(s.chunks))
	}
}

// TestEachGitStepHasTheHeader reads the arguments of each step. A checkout can
// also read from the forge.
func TestEachGitStepHasTheHeader(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	if err := errors.Join(os.Symlink(self, filepath.Join(bin, "git")), os.WriteFile(log, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	cfg := Config{Workspace: t.TempDir(), BaseCommit: "abc"}
	if err := prepareWorkspace(context.Background(), cfg, workspace{Repository: "r", FetchRef: "f"}, append(os.Environ(), "SHIM_GIT_LOG="+log)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var verbs []string
	for line := range bytes.Lines(raw) {
		var args []string
		if err := json.Unmarshal(line, &args); err != nil {
			t.Fatal(err)
		}
		if len(args) < 3 || args[0] != "-c" || args[1] != "http.extraHeader=Authorization: Basic placeholder" {
			t.Errorf("git %v has no header", args)
			continue
		}
		verbs = append(verbs, args[2])
	}
	if !slices.Equal(verbs, []string{"clone", "fetch", "checkout", "checkout"}) {
		t.Errorf("steps with the header = %v", verbs)
	}
}

func gitOrSkip(t *testing.T) func(dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on the path, so the workspace step has no test here")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	return func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=a", "-c", "user.email=a@example.com"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
}

// TestWorkspace clones a local repository. The base commit is not the head, and
// the commit of fetchRef is on no branch.
func TestWorkspace(t *testing.T) {
	git := gitOrSkip(t)
	forge := t.TempDir()
	git(forge, "init", "-q", "-b", "main")
	git(forge, "commit", "-q", "--allow-empty", "-m", "one")
	first := git(forge, "rev-parse", "HEAD")
	git(forge, "commit", "-q", "--allow-empty", "-m", "two")
	pull := git(forge, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "pull")
	git(forge, "update-ref", "refs/pull/1/head", pull)

	for name, tc := range map[string]struct{ base, ref string }{"base": {first, ""}, "fetch ref": {pull, "refs/pull/1/head"}} {
		s := newServer(t, fmt.Sprintf(`{"workspace":{"repository":%q,"fetchRef":%q}}`, forge, tc.ref))
		cfg := s.config(t)
		cfg.BaseCommit = tc.base
		if code := Run(context.Background(), cfg, helper(t, "exit", "0")); code != 0 {
			t.Fatalf("%s: exit code = %d: %s", name, code, s.text("stderr"))
		}
		if got := git(cfg.Workspace, "rev-parse", "HEAD"); got != tc.base {
			t.Errorf("%s: head = %s, want %s", name, got, tc.base)
		}
		if got := git(cfg.Workspace, "symbolic-ref", "HEAD"); got != "refs/heads/varroa-work" {
			t.Errorf("%s: branch = %s", name, got)
		}
		raw, err := os.ReadFile(filepath.Join(cfg.Workspace, ".git", "config"))
		if err != nil || bytes.Contains(raw, []byte("placeholder")) {
			t.Errorf("%s: the git config holds the header: %v", name, err)
		}
	}
}

// TestCloneSendsThePlaceholder reads the header of the request that git makes.
func TestCloneSendsThePlaceholder(t *testing.T) {
	gitOrSkip(t)
	headers := make(chan string, 10)
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("Authorization")
		http.Error(w, "no", http.StatusNotFound)
	}))
	defer forge.Close()
	s := newServer(t, fmt.Sprintf(`{"workspace":{"repository":"%s/a/b"}}`, forge.URL))
	cfg := s.config(t)
	cfg.BaseCommit = "abc"
	if code := Run(context.Background(), cfg, []string{"x"}); code != ExitNotStarted {
		t.Errorf("exit code = %d, want 125", code)
	}
	if got := <-headers; got != "Basic placeholder" {
		t.Errorf("the clone sent the header %q", got)
	}
	if got := s.text("stderr"); !strings.Contains(got, "prepare the workspace: git clone:") {
		t.Errorf("stderr = %q", got)
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{
		"VARROA_RUN_ID": "r", "VARROA_API_URL": "https://varroa.example.com/api/v1/", "VARROA_BASE_COMMIT": "c", "VARROA_RUN_DEADLINE": "2026-01-02T03:04:05Z",
	}
	cfg, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil || cfg.APIURL != "https://varroa.example.com/api/v1" || cfg.BaseCommit != "c" || cfg.Deadline.Year() != 2026 ||
		cfg.InDir != "/varroa/in" || cfg.OutDir != "/varroa/out" || cfg.Workspace != "/workspace" || cfg.TrustBundle != "/varroa/run/trust-bundle.pem" {
		t.Errorf("config = %+v, %v", cfg, err)
	}
	for name, value := range map[string]string{"VARROA_RUN_ID": "", "VARROA_API_URL": "", "VARROA_RUN_DEADLINE": "secret"} {
		changed := maps.Clone(env)
		changed[name] = value
		if _, err := ConfigFromEnv(func(k string) string { return changed[k] }); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}

// TestImports keeps the shim free of each package outside the standard library.
func TestImports(t *testing.T) {
	const own = "github.com/varroaci/varroa-jenkins/internal/agenttask/shim"
	_, here, _, _ := runtime.Caller(0)
	dir := filepath.Dir(here)
	seen := 0
	for _, pattern := range []string{filepath.Join(dir, "*.go"), filepath.Join(dir, "../../../cmd/taskshim/*.go")} {
		files, err := filepath.Glob(pattern)
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %v, %v", pattern, files, err)
		}
		for _, file := range files {
			f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			seen++
			for _, imp := range f.Imports {
				path, _ := strconv.Unquote(imp.Path.Value)
				if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") && path != own {
					t.Errorf("%s imports %s", filepath.Base(file), path)
				}
			}
		}
	}
	if seen < 4 {
		t.Error(errors.New("the test read too few files"))
	}
}

// TestTargetBranch checks that the clone holds the target commit on varroa-target,
// when no branch of the forge holds the target commit. The work branch stays at the
// start commit.
func TestTargetBranch(t *testing.T) {
	git := gitOrSkip(t)
	s, cfg, _, target := targetServer(t, git, false)
	if code := Run(context.Background(), cfg, helper(t, "exit", "0")); code != 0 {
		t.Fatalf("exit code = %d: %s", code, s.text("stderr"))
	}
	if got := git(cfg.Workspace, "rev-parse", targetBranch); got != target {
		t.Errorf("%s = %s, want the target %s", targetBranch, got, target)
	}
	if got := git(cfg.Workspace, "rev-parse", "HEAD"); got != cfg.BaseCommit {
		t.Errorf("head = %s, want the start %s", got, cfg.BaseCommit)
	}
}

// TestTargetCommitIsGone checks that a target commit that the forge does not serve
// ends the run with exit code 125, and that the transcript names the commit.
func TestTargetCommitIsGone(t *testing.T) {
	git := gitOrSkip(t)
	const absent = "0123456789abcdef0123456789abcdef01234567"
	forge := t.TempDir()
	git(forge, "init", "-q", "-b", "main")
	git(forge, "commit", "-q", "--allow-empty", "-m", "one")
	s := newServer(t, fmt.Sprintf(`{"workspace":{"repository":%q,"targetCommit":%q}}`, forge, absent))
	cfg := s.config(t)
	cfg.BaseCommit = git(forge, "rev-parse", "HEAD")
	if code := Run(context.Background(), cfg, helper(t, "exit", "0")); code != 125 {
		t.Fatalf("exit code = %d, want 125: %s", code, s.text("stderr"))
	}
	if !strings.Contains(s.text("stderr"), absent) {
		t.Errorf("stderr = %q, want it to name the commit %s", s.text("stderr"), absent)
	}
}

// TestTargetBranchNameMatchesTheOperator checks that the shim and the task bundle
// hold the same name of the target branch. The package imports only the standard
// library, so the test reads the constant of the bundle package from its source.
func TestTargetBranchNameMatchesTheOperator(t *testing.T) {
	_, here, _, _ := runtime.Caller(0)
	file := filepath.Join(filepath.Dir(here), "../taskbundle/taskbundle.go")
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if name.Name == "TargetBranch" && i < len(vs.Values) {
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok {
						got, _ = strconv.Unquote(lit.Value)
					}
				}
			}
		}
	}
	if got == "" || targetBranch != got {
		t.Errorf("shim branch %q, bundle branch %q", targetBranch, got)
	}
}
