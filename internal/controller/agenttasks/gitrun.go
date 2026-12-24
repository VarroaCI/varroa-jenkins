package agenttasks

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/bundle"
)

const (
	// DefaultGitUser is the user name for a credential that has no user name.
	DefaultGitUser = "x-access-token"

	gitTimeout = 90 * time.Second
	// gitMaxOutput is the most output that one command can hold in memory.
	gitMaxOutput = 4 << 20
	// gitMaxMemory bounds the address space of each process of a command, in bytes.
	// The largest command is a fetch: git, its transport, and the program that
	// writes the pack. The memory limit of the operator in the chart holds
	// bundleSlots of them.
	gitMaxMemory = 128 << 20
	// gitMaxRepoFile and gitMaxBundleFile bound each file that a command writes.
	// A check writes one pack of the repository and one pack of the bundle, and the
	// memory bound limits their indexes. bundleSlots checks thus fit in the 2 GiB
	// work volume of the chart.
	gitMaxRepoFile   = 512 << 20
	gitMaxBundleFile = 256 << 20
	// gitMaxMergeFile bounds the pack of the history and the pack of a merge base.
	gitMaxMergeFile = 128 << 20
	// gitMaxError is the part of the error output that goes into an error.
	gitMaxError = 300
)

// errGitOutput means that a command wrote more than gitMaxOutput.
var errGitOutput = errors.New("the output of git is too long")

// errGitBound means that a command stopped at its memory bound or its file bound.
var errGitBound = errors.New("git reached a bound")

// errGitHost means that the operator host has a fault, such as a full disk.
var errGitHost = errors.New("git found a fault of the host")

// limitGit sets the bounds and then becomes git, so git and each program that git
// starts hold them. The shell counts memory in KiB and a file in blocks of 512
// bytes. A bound that the shell cannot set stops the command. Signal 25 is SIGXFSZ:
// with the signal ignored, git names the error of a file that is too large.
const limitGit = `trap '' 25 && ulimit -c 0 && ulimit -v "$1" && ulimit -f "$2" || exit 125
shift 2
exec git "$@"`

// The texts are those of git, of Go, and of the two C libraries musl and glibc. A
// process that cannot grow its stack ends with a segmentation fault.
//
// git can also print text of a bundle, such as the name of a capability. It then
// adds a quote or a length after that text. A system error is therefore a match only
// at the end of a line, and each other text only at its start.
var (
	hostText = regexp.MustCompile(`(?m)^(?:error|fatal): (?:cannot fork\(\)|.*: (?:No space left on device|(?:Disk q|Q)uota exceeded|Input/output error|I/O error|Read-only file system|Too many open files|No file descriptors available)$)`)
	// The forge writes these lines, and they name no fault of this host.
	remoteText = regexp.MustCompile(`(?m)^(?:remote:|fatal: remote error:).*$`)
	boundText  = regexp.MustCompile(`(?m)^signal: segmentation fault|^(?:error|fatal): (?:Out of memory|attempting to allocate \d+ over limit|(?:in|de)flate\w*: out of memory|packfile \S+ cannot be mapped|[\w-]+ died of signal 11$|.*: (?:Out of memory|Cannot allocate memory|File too large)$)`)
)

// Auth is a forge credential. An empty User selects DefaultGitUser.
type Auth struct {
	User  string
	Token string
}

// Git runs git on the content of a sandbox, which is not trusted. No command
// runs a program that a repository names, and no command reads the environment
// or the git configuration of the operator.
type Git struct {
	// WorkDir holds one directory for each check. Empty selects the default
	// directory for temporary files.
	WorkDir string

	// remoteProtocol is https outside a test.
	remoteProtocol string
	// maxRepoFile, maxBundleFile, and maxMergeFile replace the file bounds.
	maxRepoFile, maxBundleFile, maxMergeFile int64
	// env holds more environment values.
	env []string
}

// Run runs one git command in dir and returns its output.
func (g Git) Run(ctx context.Context, dir string, auth *Auth, host string, addr netip.Addr, args ...string) ([]byte, error) {
	out := &cappedBuffer{limit: gitMaxOutput}
	err := g.run(ctx, dir, auth, host, addr, out, args...)
	if out.over {
		return nil, errGitOutput
	}
	if err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

// run runs one git command in dir. A command that calls the forge names its host
// and the address that forge.CheckHost answered, and git connects to that address
// only. A command with an empty host is local, and it can read only local files.
//
// The token goes to git through the environment and an askpass script that holds
// no value. No argument, no file, and no error text holds it.
func (g Git) run(ctx context.Context, dir string, auth *Auth, host string, addr netip.Addr, stdout io.Writer, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	prefix := []string{
		"-c", "http.followRedirects=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "credential.helper=",
		"-c", "submodule.recurse=false",
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
		"-c", "core.quotePath=false",
		// These lines let git work with a large repository inside its memory bound.
		"-c", "core.bigFileThreshold=16m",
		"-c", "core.packedGitWindowSize=1m",
		"-c", "core.packedGitLimit=16m",
		"-c", "core.deltaBaseCacheLimit=16m",
		"-c", "transfer.unpackLimit=1",
		"-c", "pack.threads=1",
	}
	// git reads a bundle through the file transport, so a local command allows it.
	protocol, maxFile := "file", cmp.Or(g.maxBundleFile, gitMaxBundleFile)
	if host != "" {
		protocol, maxFile = "https", cmp.Or(g.maxRepoFile, gitMaxRepoFile)
		if g.remoteProtocol != "" {
			protocol = g.remoteProtocol
		}
		prefix = append(prefix, "-c", "http.curloptResolve="+resolveEntry(host, addr))
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=" + protocol,
		"GIT_ALLOC_LIMIT=128m",
	}
	env = append(env, g.env...)
	if host == "" {
		env = append(env, "GIT_NO_LAZY_FETCH=1")
	}
	secret := ""
	if auth != nil && host != "" {
		script := filepath.Join(dir, "askpass")
		if err := os.WriteFile(script, []byte(askpass), 0o700); err != nil {
			return fmt.Errorf("write the askpass script: %w", err)
		}
		user := auth.User
		if user == "" {
			user = DefaultGitUser
		}
		secret = auth.Token
		env = append(env, "GIT_ASKPASS="+script, "VARROA_GIT_USER="+user, "VARROA_GIT_TOKEN="+auth.Token)
	}
	cmd := bundle.GitCommand(ctx, append(prefix, args...)...)
	cmd.Path = "/bin/sh"
	cmd.Args = append([]string{"sh", "-c", limitGit, "git", strconv.Itoa(gitMaxMemory >> 10), strconv.FormatInt(maxFile>>9, 10)}, cmd.Args[1:]...)
	cmd.Dir, cmd.Env = dir, env
	stderr := &tailBuffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		all := err.Error() + "\n" + remoteText.ReplaceAllString(stderr.String(), "")
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		} else if hostText.MatchString(all) {
			err = fmt.Errorf("%w: %w", errGitHost, err)
		} else if boundText.MatchString(all) {
			err = fmt.Errorf("%w: %w", errGitBound, err)
		}
		text := strings.TrimSpace(stderr.String())
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "***")
		}
		if len(text) > gitMaxError {
			text = text[len(text)-gitMaxError:]
		}
		return fmt.Errorf("git: %w: %s", err, strings.ToValidUTF8(text, "?"))
	}
	return nil
}

const askpass = `#!/bin/sh
case "$1" in
Username*) printf '%s\n' "$VARROA_GIT_USER" ;;
*) printf '%s\n' "$VARROA_GIT_TOKEN" ;;
esac
`

// resolveEntry is the form that curl reads. An IPv6 literal needs brackets.
func resolveEntry(host string, addr netip.Addr) string {
	bracket := func(s string) string {
		if ip := net.ParseIP(s); ip != nil && strings.Contains(s, ":") {
			return "[" + s + "]"
		}
		return s
	}
	return bracket(host) + ":443:" + bracket(addr.String())
}

// cappedBuffer stops the command that writes more than the limit.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.over = true
		return 0, errGitOutput
	}
	return b.buf.Write(p)
}

// nameCounter counts names that end with a zero byte, and holds none of them.
type nameCounter struct{ names, limit int }

func (c *nameCounter) over() bool { return c.names > c.limit }

func (c *nameCounter) Write(p []byte) (int, error) {
	c.names += bytes.Count(p, []byte{0})
	if c.over() {
		return 0, errGitOutput
	}
	return len(p), nil
}

// tailBuffer keeps the end of the error output. It holds enough text that a
// token cannot be cut in two before the error text drops it.
type tailBuffer struct{ data []byte }

const tailSize = 64 << 10

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	if len(b.data) > 2*tailSize {
		b.data = append([]byte(nil), b.data[len(b.data)-tailSize:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string { return string(b.data) }
