// Package shim is the program that Varroa runs inside the sandbox of an agent
// task. It reads the task file, prepares the workspace, starts the command of the
// task, and reports the output and the exit code. It holds no credential: the
// egress gateway replaces the placeholder header of each request.
//
// The package imports only the standard library, because its binary runs in each
// tenant image.
package shim

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// ExitNotStarted is the exit code of a run whose command did not start.
	ExitNotStarted = 125

	// placeholder is the value of each credential that the sandbox sees.
	placeholder = "placeholder"
	// workBranch holds the commits of the command.
	workBranch = "varroa-work"
	// targetBranch holds the target head of a follow-up. The command can merge it.
	targetBranch = "varroa-target"

	taskFileMax   = 256 << 10
	resultFileMax = 64 << 10
	usageFileMax  = 16 << 10
	// gitErrorMax bounds the git output that goes into a reason.
	gitErrorMax = 2 << 10
)

// Config is the environment of one run. ConfigFromEnv fills it. A test uses
// other paths and shorter times.
type Config struct {
	RunID string
	// APIURL ends with the version of the API, for example https://host/api/v1.
	APIURL     string
	BaseCommit string
	// Deadline ends the repeats of a report. It does not stop the command,
	// because the owner of the run ends the run at that time. It can be zero.
	Deadline time.Time

	TrustBundle string
	InDir       string
	OutDir      string
	Workspace   string
	// Home is the home directory when the image gives none that it can write.
	Home string

	heartbeatEvery time.Duration
	// flushEvery is the longest time that a full line of output waits.
	flushEvery time.Duration
	// drainFor bounds the read of the output after the command ended.
	drainFor time.Duration
	// retryFor bounds the repeats of one report, and retryDelay is the first delay.
	retryFor   time.Duration
	retryDelay time.Duration
}

// ConfigFromEnv reads the variables that Varroa sets in the sandbox. An error
// names a variable and never a value.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{
		RunID:       getenv("VARROA_RUN_ID"),
		APIURL:      strings.TrimSuffix(getenv("VARROA_API_URL"), "/"),
		BaseCommit:  getenv("VARROA_BASE_COMMIT"),
		TrustBundle: "/varroa/run/trust-bundle.pem",
		InDir:       "/varroa/in",
		OutDir:      "/varroa/out",
		Workspace:   "/workspace",
		Home:        "/tmp/home",
	}
	if cfg.RunID == "" {
		return cfg, errors.New("VARROA_RUN_ID is not set")
	}
	if cfg.APIURL == "" {
		return cfg, errors.New("VARROA_API_URL is not set")
	}
	if raw := getenv("VARROA_RUN_DEADLINE"); raw != "" {
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return cfg, errors.New("VARROA_RUN_DEADLINE is not a time")
		}
		cfg.Deadline = at
	}
	return cfg, nil
}

func (c Config) withDefaults() Config {
	c.heartbeatEvery = cmp.Or(c.heartbeatEvery, 15*time.Second)
	c.flushEvery = cmp.Or(c.flushEvery, time.Second)
	c.drainFor = cmp.Or(c.drainFor, 30*time.Second)
	c.retryFor = cmp.Or(c.retryFor, 5*time.Minute)
	c.retryDelay = cmp.Or(c.retryDelay, time.Second)
	return c
}

// task is the part of the task file that the shim reads.
type task struct {
	Probe             bool       `json:"probe"`
	PullRequest       bool       `json:"pullRequest"`
	Workspace         *workspace `json:"workspace"`
	ReachEnv          []string   `json:"reachEnv"`
	PrivateCanaryHost string     `json:"privateCanaryHost"`
}

type workspace struct {
	Repository string `json:"repository"`
	FetchRef   string `json:"fetchRef"`
	// TargetCommit is the target head of a follow-up. It is empty for a first run.
	TargetCommit string `json:"targetCommit"`
}

// Run does the steps of one run and returns the exit code that it reported. When
// ctx ends, the process group of the command gets SIGTERM. The reports go on,
// because the exit code of the command is still of value.
func Run(ctx context.Context, cfg Config, argv []string) int {
	cfg = cfg.withDefaults()
	reports := context.WithoutCancel(ctx)
	rep := newReporter(cfg)
	stop := rep.heartbeats(reports)
	defer stop()

	code, err := execute(ctx, reports, cfg, rep, argv)
	if err != nil {
		code = ExitNotStarted
		rep.note(reports, err.Error())
	}
	rep.exit(reports, code)
	return code
}

// execute returns an error only when the command did not start.
func execute(ctx, reports context.Context, cfg Config, rep *reporter, argv []string) (int, error) {
	if len(argv) == 0 {
		return 0, errors.New("the task has no command")
	}
	raw, err := rep.taskFile(ctx)
	if err != nil {
		return 0, fmt.Errorf("read the task: %w", err)
	}
	var t task
	if err := json.Unmarshal(raw, &t); err != nil {
		return 0, errors.New("the task file is not valid")
	}
	path := filepath.Join(cfg.InDir, "task.json")
	if err := writeFile(path, raw); err != nil {
		return 0, fmt.Errorf("write the task file: %w", err)
	}
	env, err := childEnv(cfg, t, path, os.Environ())
	if err != nil {
		return 0, err
	}
	if t.Probe {
		probe(ctx, reports, cfg, rep, t, env)
	}
	if t.Workspace != nil {
		if err := prepareWorkspace(ctx, cfg, *t.Workspace, env); err != nil {
			return 0, fmt.Errorf("prepare the workspace: %w", err)
		}
	}
	code, err := runCommand(ctx, reports, cfg, rep, argv, env)
	if err != nil {
		return 0, fmt.Errorf("start the command: %w", err)
	}
	rep.file(reports, filepath.Join(cfg.OutDir, "result.json"), "result", resultFileMax)
	rep.file(reports, filepath.Join(cfg.OutDir, "usage.json"), "usage", usageFileMax)
	// A failed command opens no pull request, so its commits stay in the sandbox.
	// A bundle that Varroa cannot store changes no exit code.
	if t.PullRequest && t.Workspace != nil && !t.Probe && code == 0 {
		if err := sendBundle(reports, cfg, rep, t.Workspace.TargetCommit, env); err != nil {
			rep.note(reports, "the commits are not stored: "+err.Error())
		}
	}
	return code, nil
}

// writeFile writes a file that each user of the sandbox can read, whatever the
// umask of the image is.
func writeFile(path string, data []byte) error {
	const mode = 0o644
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// childEnv returns the environment of the command. A later entry of one name
// wins, so a variable of the contract wins over a variable of the task.
func childEnv(cfg Config, t task, taskPath string, parent []string) ([]string, error) {
	env := append([]string{}, parent...)
	for _, name := range t.ReachEnv {
		env = append(env, name+"="+placeholder)
	}
	env = append(env,
		"VARROA_TASK_FILE="+taskPath,
		"VARROA_OUT_DIR="+cfg.OutDir,
		"VARROA_MCP_URL="+cfg.APIURL+"/mcp",
		"SSL_CERT_FILE="+cfg.TrustBundle,
		"GIT_SSL_CAINFO="+cfg.TrustBundle,
		"NODE_EXTRA_CA_CERTS="+cfg.TrustBundle,
		"REQUESTS_CA_BUNDLE="+cfg.TrustBundle,
		// Some programs read these before SSL_CERT_FILE, and some images set them.
		"CURL_CA_BUNDLE="+cfg.TrustBundle,
		"NIX_SSL_CERT_FILE="+cfg.TrustBundle,
	)
	if t.Workspace != nil {
		// Git refuses a repository whose directory has another owner. The volume
		// can belong to root when the image runs as another user.
		n, err := strconv.Atoi(lookup(env, "GIT_CONFIG_COUNT"))
		if err != nil || n < 0 {
			n = 0
		}
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_COUNT=%d", n+1),
			fmt.Sprintf("GIT_CONFIG_KEY_%d=safe.directory", n),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n, cfg.Workspace),
		)
	}
	if home := lookup(env, "HOME"); home == "" || home == "/" || !writable(home) {
		if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
			return nil, fmt.Errorf("make the home directory: %w", err)
		}
		env = append(env, "HOME="+cfg.Home)
	}
	return env, nil
}

func lookup(env []string, name string) string {
	value := ""
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok && k == name {
			value = v
		}
	}
	return value
}

// writable reports whether this user can make a file in dir.
func writable(dir string) bool {
	f, err := os.CreateTemp(dir, ".varroa-*")
	if err != nil {
		return false
	}
	_ = f.Close()
	return os.Remove(f.Name()) == nil
}

// prepareWorkspace clones the repository and makes the work branch at the base
// commit of the run.
func prepareWorkspace(ctx context.Context, cfg Config, w workspace, env []string) error {
	if cfg.BaseCommit == "" {
		return errors.New("VARROA_BASE_COMMIT is not set")
	}
	steps := [][]string{{"clone", "--", w.Repository, cfg.Workspace}}
	if w.FetchRef != "" {
		steps = append(steps, []string{"fetch", "--", "origin", w.FetchRef})
	}
	steps = append(steps, []string{"checkout", "--detach", cfg.BaseCommit}, []string{"checkout", "-b", workBranch})
	for _, args := range steps {
		if err := git(ctx, cfg.Workspace, env, args); err != nil {
			return err
		}
	}
	if w.TargetCommit == "" {
		return nil
	}
	// The clone holds the target head, unless its branch moved after the start.
	if _, err := gitOutput(ctx, cfg.Workspace, env, []string{"rev-parse", "--verify", "--quiet", w.TargetCommit + "^{commit}"}); err != nil {
		if err := git(ctx, cfg.Workspace, env, []string{"fetch", "--no-tags", "origin", w.TargetCommit}); err != nil {
			return err
		}
	}
	return git(ctx, cfg.Workspace, env, []string{"branch", "--no-track", targetBranch, w.TargetCommit})
}

// git runs one step. Each step has the header, because a checkout can also read
// from the forge: a filter of the image does so for large files. An option before
// the git verb does not go into .git/config, so the command finds no header there.
func git(ctx context.Context, dir string, env, args []string) error {
	_, err := gitOutput(ctx, dir, env, args)
	return err
}

// gitOutput returns the standard output of one git command. The error holds the
// end of its other output.
func gitOutput(ctx context.Context, dir string, env, args []string) (string, error) {
	full := append([]string{"-c", "http.extraHeader=Authorization: Basic " + placeholder}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Env = append(env[:len(env):len(env)], "GIT_TERMINAL_PROMPT=0")
	// A transport helper of git can hold the pipe after git itself ended.
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), nil
	}
	out := stderr.Bytes()
	text := strings.TrimSpace(string(out[max(0, len(out)-gitErrorMax):]))
	if text == "" {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return "", fmt.Errorf("git %s: %w: %s", args[0], err, text)
}

// runCommand starts argv, sends its output, and returns its exit code. An error
// means that the command did not start.
func runCommand(ctx, reports context.Context, cfg Config, rep *reporter, argv, env []string) (int, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer outR.Close() //nolint:errcheck // The read side has no data to lose.
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outW.Close()
		return 0, err
	}
	defer errR.Close() //nolint:errcheck // The read side has no data to lose.

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = cfg.Workspace, env
	cmd.Stdout, cmd.Stderr = outW, errW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	err = cmd.Start()
	// The child has its own copies. The read ends only when each copy is closed.
	_ = outW.Close()
	_ = errW.Close()
	if err != nil {
		return 0, err
	}

	ended := make(chan struct{})
	copied := make(chan struct{}, 2)
	for stream, src := range map[string]*os.File{"stdout": outR, "stderr": errR} {
		go func() {
			rep.copyOutput(reports, stream, src, ended)
			copied <- struct{}{}
		}()
	}
	// The state of the process holds the result. The error repeats it.
	_ = cmd.Wait()
	// A process that the command left behind would hold the pipes open.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	close(ended)
	<-copied
	<-copied
	return exitCode(cmd.ProcessState), nil
}

// exitCode returns 128 plus the signal for a command that a signal ended, as a
// shell does. The report route accepts 0 to 255.
func exitCode(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return state.ExitCode()
}

// readReport reads a report file of the command. It answers no data and no error
// when the file does not exist.
func readReport(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case !info.Mode().IsRegular():
		return nil, errors.New("it is not a regular file")
	case info.Size() > limit:
		return nil, fmt.Errorf("it is larger than %d bytes", limit)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !json.Valid(raw) {
		return nil, errors.New("it is not valid JSON")
	}
	return raw, nil
}
