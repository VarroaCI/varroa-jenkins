package agenttasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

const (
	maxBundleCommits = 100
	maxBundleFiles   = 500
	// maxBundleNames bounds the JSON text of the file names in the reply. The reply
	// must fit in one bus message of 1 MiB.
	maxBundleNames = 256 << 10
	// maxBundleSubject bounds one commit subject, in columns, and
	// maxSubjectBytes bounds it in bytes. A character can have no width, and JSON
	// makes at most 6 bytes of one byte.
	maxBundleSubject = 200
	maxSubjectBytes  = 800
	// bundleSlots is the number of bundles that one replica works on at a time.
	bundleSlots = 2
	// localTime bounds all commands of one check that read the bundle. It is well
	// below the time of a check, so a slow bundle gets a refusal and no retry.
	localTime = 25 * time.Second

	checkRef     = "refs/varroa/check"
	workDirStart = "run-"
)

// ErrForge means that a command that calls the forge failed. A later call can
// succeed.
var ErrForge = errors.New("the forge did not accept the git request")

// Refusal means that the content of a bundle, or the branch on the forge, is not
// acceptable. A retry gets the same answer.
type Refusal struct {
	Code    string
	Message string
}

func (r *Refusal) Error() string { return r.Code + ": " + r.Message }

func refuse(code, format string, args ...any) error {
	return &Refusal{Code: code, Message: fmt.Sprintf(format, args...)}
}

// BundleObjects reads the bundle of a run. The caller closes the reader.
type BundleObjects interface {
	Get(ctx context.Context, name string) (io.ReadCloser, error)
}

// BundleSource names one bundle and the commit that it must descend from.
type BundleSource struct {
	RunID      string
	SHA256     string
	BaseCommit string
	// Head is the only head that the check accepts. Empty accepts each head.
	Head string
	Repo forgeurl.RepoURL
	Auth Auth
}

// Bundles checks and pushes the bundles of runs.
type Bundles struct {
	git      Git
	objects  BundleObjects
	maxBytes int64
	slots    chan struct{}
	// localTime, checkHost, and remoteURL change only in a test.
	localTime time.Duration
	checkHost func(ctx context.Context, host string) (netip.Addr, error)
	remoteURL func(forgeurl.RepoURL) string
}

// NewBundles returns the checker. It removes each work directory that an operator
// process left when it stopped during a check.
func NewBundles(workDir string, objects BundleObjects, maxBytes int64) *Bundles {
	if workDir != "" {
		old, _ := filepath.Glob(filepath.Join(workDir, workDirStart+"*"))
		for _, dir := range old {
			_ = os.RemoveAll(dir)
		}
	}
	return &Bundles{
		git: Git{WorkDir: workDir}, objects: objects, maxBytes: maxBytes,
		slots:     make(chan struct{}, bundleSlots),
		localTime: localTime,
		checkHost: forge.CheckHost,
		remoteURL: forgeurl.RepoURL.String,
	}
}

// PushBundle pushes the checked head to a new branch. It calls confirm directly
// before the push, and an error of confirm stops it.
type PushBundle func(ctx context.Context, branch string, confirm func(context.Context) error) error

// Check checks one bundle in a bare repository of its own, and never checks a
// file out. When the bundle passes and then is not nil, Check calls it before it
// removes the repository.
func (b *Bundles) Check(ctx context.Context, src BundleSource, then func(push PushBundle) error) (forgeapi.BundleCheckReply, error) {
	var none forgeapi.BundleCheckReply
	if !forgeurl.IsCommitSHA(src.BaseCommit) {
		return none, refuse(forgeapi.CodeInvalidRequest, "the base commit is not a full commit SHA")
	}
	select {
	case b.slots <- struct{}{}:
		defer func() { <-b.slots }()
	case <-ctx.Done():
		return none, ctx.Err()
	}
	dir, err := os.MkdirTemp(b.git.WorkDir, workDirStart)
	if err != nil {
		return none, fmt.Errorf("make the work directory: %w", err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck // NewBundles removes the rest at the next start.

	if err := b.load(ctx, filepath.Join(dir, "bundle"), src); err != nil {
		return none, err
	}
	addr, err := b.checkHost(ctx, src.Repo.Host)
	if err != nil {
		return none, fmt.Errorf("%w: %w", ErrForge, err)
	}
	r := &checkout{git: b.git, dir: dir, url: b.remoteURL(src.Repo), host: src.Repo.Host, addr: addr, auth: src.Auth, base: src.BaseCommit, left: b.localTime}
	reply, err := r.check(ctx)
	if err != nil {
		return none, err
	}
	if src.Head != "" && reply.Head != src.Head {
		return none, refuse(forgeapi.CodeBundleHash, "the head of the bundle is not the head that was checked before")
	}
	if then != nil {
		err = then(func(ctx context.Context, branch string, confirm func(context.Context) error) error {
			return r.push(ctx, reply.Head, branch, confirm)
		})
	}
	return reply, err
}

// load writes the object to a file and tests its size and its hash.
func (b *Bundles) load(ctx context.Context, file string, src BundleSource) error {
	in, err := b.objects.Get(ctx, src.RunID)
	if err != nil {
		return fmt.Errorf("read the bundle: %w", err)
	}
	defer in.Close() //nolint:errcheck // The object is only read.
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("write the bundle: %w", err)
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, sum), io.LimitReader(in, b.maxBytes+1))
	if err = errors.Join(err, out.Close()); err != nil {
		return fmt.Errorf("read the bundle: %w", err)
	}
	if n > b.maxBytes {
		return refuse(forgeapi.CodeBundleInvalid, "the bundle is larger than %d bytes", b.maxBytes)
	}
	if hex.EncodeToString(sum.Sum(nil)) != src.SHA256 {
		return refuse(forgeapi.CodeBundleHash, "the bundle is not the bundle that the run sent")
	}
	return nil
}

// checkout is the bare repository of one bundle.
type checkout struct {
	git  Git
	dir  string
	url  string
	host string
	addr netip.Addr
	auth Auth
	base string
	// left is the time that the local commands can still use.
	left time.Duration
}

// localTo runs one command over the bundle. A command that reaches a bound does it
// again on each retry, so the bundle is refused.
func (r *checkout) localTo(ctx context.Context, out io.Writer, args ...string) error {
	start := time.Now()
	lctx, cancel := context.WithTimeout(ctx, r.left)
	defer cancel()
	err := r.git.run(lctx, r.dir, nil, "", netip.Addr{}, out, append([]string{"--git-dir=repo"}, args...)...)
	r.left -= time.Since(start)
	if err != nil && (errors.Is(err, errGitBound) || lctx.Err() != nil && ctx.Err() == nil) {
		return refuse(forgeapi.CodeBundleInvalid, "git cannot check the bundle inside its limits of memory, disk, and time")
	}
	return err
}

func (r *checkout) local(ctx context.Context, args ...string) ([]byte, error) {
	out := &cappedBuffer{limit: gitMaxOutput}
	err := r.localTo(ctx, out, args...)
	if out.over {
		return nil, errGitOutput
	}
	return out.buf.Bytes(), err
}

// count returns the number that one command prints.
func (r *checkout) count(ctx context.Context, args ...string) (int, error) {
	out, err := r.local(ctx, append([]string{"rev-list", "--count"}, args...)...)
	if err != nil {
		return 0, unreadable(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("count the commits: %w", err)
	}
	return n, nil
}

// addsTooMany reports whether the head holds more than maxBundleFiles files above
// the base. git prints a tree while it reads it, but a diff first holds each
// changed name in memory.
func (r *checkout) addsTooMany(ctx context.Context) (bool, error) {
	base := &nameCounter{limit: math.MaxInt}
	if err := r.localTo(ctx, base, "ls-tree", "-r", "-z", "--name-only", r.base); err != nil {
		return false, unreadable(err)
	}
	head := &nameCounter{limit: base.names + maxBundleFiles}
	err := r.localTo(ctx, head, "ls-tree", "-r", "-z", "--name-only", checkRef)
	if head.over() {
		return true, nil
	}
	return false, unreadable(err)
}

func (r *checkout) remote(ctx context.Context, args ...string) ([]byte, error) {
	out, err := r.git.Run(ctx, r.dir, &r.auth, r.host, r.addr, append([]string{"--git-dir=repo"}, args...)...)
	switch {
	case errors.Is(err, errGitBound):
		return nil, refuse(forgeapi.CodeRepositoryTooLarge, "the repository is too large: git cannot read one commit of it inside its limits of memory and disk")
	case errors.Is(err, errGitHost):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrForge, err)
	}
	return out, nil
}

var shortstat = regexp.MustCompile(`(\d+) (insertion|deletion)`)

func (r *checkout) check(ctx context.Context) (reply forgeapi.BundleCheckReply, err error) {
	file := filepath.Join(r.dir, "bundle")
	if _, err := r.git.Run(ctx, r.dir, nil, "", netip.Addr{}, "init", "--quiet", "--bare", "--template=", "repo"); err != nil {
		return reply, err
	}
	out, err := r.local(ctx, "bundle", "list-heads", file)
	if err != nil {
		return reply, refused(err, forgeapi.CodeBundleInvalid, "the file is not a git bundle")
	}
	heads := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	sha, ref, ok := strings.Cut(heads[0], " ")
	if len(heads) != 1 || !ok || !strings.HasPrefix(ref, "refs/heads/") ||
		forgeurl.ValidateBranch(strings.TrimPrefix(ref, "refs/heads/")) != nil {
		return reply, refuse(forgeapi.CodeBundleRefs, "the bundle must hold exactly one branch")
	}
	if _, err := r.remote(ctx, "fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules", r.url, r.base); err != nil {
		return reply, fmt.Errorf("fetch the base commit: %w", err)
	}
	if _, err := r.local(ctx, "bundle", "verify", "--quiet", file); err != nil {
		return reply, refused(err, forgeapi.CodeBundleInvalid, "the bundle needs a commit that is not the base commit of the run")
	}
	if _, err := r.local(ctx, "-c", "fetch.fsckObjects=true", "fetch", "--quiet", "--no-tags", "--no-recurse-submodules",
		file, ref+":"+checkRef); err != nil {
		return reply, refused(err, forgeapi.CodeBundleInvalid, "the bundle holds an object that git refuses")
	}
	if _, err := r.local(ctx, "merge-base", "--is-ancestor", r.base, checkRef); err != nil {
		// git answers 1 for no, and another code for a fault.
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return reply, refuse(forgeapi.CodeBundleHistory, "the commits do not start at the base commit of the run")
		}
		return reply, unreadable(err)
	}
	commits := r.base + ".." + checkRef
	count, err := r.count(ctx, commits)
	if err != nil {
		return reply, err
	}
	if count < 1 || count > maxBundleCommits {
		return reply, refuse(forgeapi.CodeBundleCommits, "the bundle holds %d commits, and the limit is %d", count, maxBundleCommits)
	}
	// A merge can bring in a history of its own, and the file list does not show it.
	descend, err := r.count(ctx, "--ancestry-path", commits)
	if err != nil {
		return reply, err
	}
	if descend != count {
		return reply, refuse(forgeapi.CodeBundleInvalid, "%d commits of the bundle do not descend from the base commit of the run", count-descend)
	}
	tooMany, err := r.addsTooMany(ctx)
	if err != nil {
		return reply, err
	}
	if tooMany {
		return reply, refuse(forgeapi.CodeBundleFiles, "the bundle changes more than %d files", maxBundleFiles)
	}
	diff := []string{"--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", r.base, checkRef}
	out, err = r.local(ctx, append([]string{"diff", "--name-only", "-z"}, diff...)...)
	names := bytes.Count(out, []byte{0})
	if errors.Is(err, errGitOutput) || names > maxBundleFiles || len(out) > maxBundleNames {
		return reply, refuse(forgeapi.CodeBundleFiles, "the bundle changes more than %d files, or its file names are too long", maxBundleFiles)
	}
	if err != nil {
		return reply, unreadable(err)
	}
	for name := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if name != "" {
			reply.Files = append(reply.Files, strings.ToValidUTF8(name, "\uFFFD"))
		}
	}
	if raw, err := json.Marshal(reply.Files); err != nil || len(raw) > maxBundleNames {
		return reply, refuse(forgeapi.CodeBundleFiles, "the file names of the bundle are too long")
	}
	if out, err = r.local(ctx, append([]string{"diff", "--shortstat"}, diff...)...); err != nil {
		return reply, unreadable(err)
	}
	for _, m := range shortstat.FindAllStringSubmatch(string(out), -1) {
		n, _ := strconv.Atoi(m[1])
		if m[2] == "insertion" {
			reply.Insertions = n
		} else {
			reply.Deletions = n
		}
	}
	// The width keeps a long subject out of the memory of the operator.
	if out, err = r.local(ctx, "log", "--no-show-signature", "--format=%H%x09%<("+strconv.Itoa(maxBundleSubject)+",trunc)%s", commits); err != nil {
		return reply, unreadable(err)
	}
	for line := range strings.Lines(string(out)) {
		id, subject, _ := strings.Cut(strings.TrimRight(line, "\n"), "\t")
		reply.Commits = append(reply.Commits, forgeapi.BundleCommit{SHA: id, Subject: cleanSubject(subject)})
	}
	reply.OK, reply.Head = true, sha
	return reply, nil
}

// cleanSubject returns the subject as valid text of at most maxSubjectBytes bytes.
func cleanSubject(subject string) string {
	subject = strings.ReplaceAll(strings.ToValidUTF8(subject, "\uFFFD"), "\x00", "")
	if len(subject) > maxSubjectBytes {
		// The cut can leave a part of a character at the end.
		subject = strings.ToValidUTF8(subject[:maxSubjectBytes], "")
	}
	return strings.TrimRight(subject, " ")
}

// refused makes a refusal of the failure of a local command. Only a certain fault of
// the host stays an error, because the caller repeats it: errGitHost, a deadline, a
// command that something killed, and the codes 125 to 127 of a shell that did not
// start git.
func refused(err error, code, message string) error {
	var exit *exec.ExitError
	failed := errors.As(err, &exit) && !errors.Is(err, errGitHost)
	if failed {
		status, state := exit.ExitCode(), exit.String()
		failed = (status < 125 || status > 127) && state != "signal: killed" && state != "signal: terminated"
	}
	if errors.Is(err, errGitOutput) || failed {
		return refuse(code, "%s", message)
	}
	return err
}

// unreadable is refused for a command that has no text of its own.
func unreadable(err error) error {
	return refused(err, forgeapi.CodeBundleInvalid, "git cannot read the commits of the bundle")
}
