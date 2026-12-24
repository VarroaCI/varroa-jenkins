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

// BundleSource names one bundle and the commit that it must descend from. Target is
// the only other commit of the forge that the bundle can merge, or empty.
type BundleSource struct {
	RunID      string
	SHA256     string
	BaseCommit string
	Target     string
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
	// mergeSlot is held during a merge check, before one of slots.
	mergeSlot chan struct{}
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
		mergeSlot: make(chan struct{}, 1),
		localTime: localTime,
		checkHost: forge.CheckHost,
		remoteURL: forgeurl.RepoURL.String,
	}
}

// PushBundle pushes the checked head.
type PushBundle func(ctx context.Context, to PushTarget) error

// Check checks one bundle in a bare repository of its own, and never checks a
// file out. When the bundle passes and then is not nil, Check calls it before it
// removes the repository.
func (b *Bundles) Check(ctx context.Context, src BundleSource, then func(push PushBundle) error) (forgeapi.BundleCheckReply, error) {
	var none forgeapi.BundleCheckReply
	if !forgeurl.IsCommitSHA(src.BaseCommit) || src.Target != "" && !forgeurl.IsCommitSHA(src.Target) {
		return none, refuse(forgeapi.CodeInvalidRequest, "the base commit or the target commit is not a full commit SHA")
	}
	r, release, err := b.open(ctx, src.Repo, src.Auth)
	if err != nil {
		return none, err
	}
	defer release()
	r.base, r.target = src.BaseCommit, src.Target
	if err := b.load(ctx, filepath.Join(r.dir, "bundle"), src); err != nil {
		return none, err
	}
	if err := b.reach(ctx, r); err != nil {
		return none, err
	}
	reply, err := r.check(ctx)
	if err != nil {
		return none, err
	}
	if src.Head != "" && reply.Head != src.Head {
		return none, refuse(forgeapi.CodeBundleHash, "the head of the bundle is not the head that was checked before")
	}
	if then != nil {
		err = then(func(ctx context.Context, to PushTarget) error { return r.push(ctx, reply.Head, to) })
	}
	return reply, err
}

// open takes a slot and makes the work directory. The caller calls release at the end.
func (b *Bundles) open(ctx context.Context, repo forgeurl.RepoURL, auth Auth) (r *checkout, release func(), err error) {
	select {
	case b.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	dir, err := os.MkdirTemp(b.git.WorkDir, workDirStart)
	if err != nil {
		<-b.slots
		return nil, nil, fmt.Errorf("make the work directory: %w", err)
	}
	return &checkout{git: b.git, dir: dir, url: b.remoteURL(repo), host: repo.Host, auth: auth, left: b.localTime}, func() {
		_ = os.RemoveAll(dir) // NewBundles removes the rest at the next start.
		<-b.slots
	}, nil
}

// reach finds the address of the forge for each remote command.
func (b *Bundles) reach(ctx context.Context, r *checkout) error {
	addr, err := b.checkHost(ctx, r.host)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrForge, err)
	}
	r.addr = addr
	return nil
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
	// target is the target head of a follow-up, or empty.
	target string
	// left is the time that the local commands can still use.
	left time.Duration
}

// localTo runs one command over the bundle. A command that reaches a bound does it
// again on each retry, so the bundle is refused.
func (r *checkout) localTo(ctx context.Context, out io.Writer, args ...string) error {
	return bundleBound(r.localInTo(ctx, repoDir, out, args...))
}

// localInTo runs one local command in the repository dir. The time limit of the local
// commands is a bound of git too.
func (r *checkout) localInTo(ctx context.Context, dir string, out io.Writer, args ...string) error {
	start := time.Now()
	lctx, cancel := context.WithTimeout(ctx, r.left)
	defer cancel()
	err := r.git.run(lctx, r.dir, nil, "", netip.Addr{}, out, append([]string{"--git-dir=" + dir}, args...)...)
	r.left -= time.Since(start)
	if err != nil && lctx.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("%w: %w", errGitBound, err)
	}
	return err
}

func (r *checkout) localIn(ctx context.Context, dir string, args ...string) ([]byte, error) {
	out := &cappedBuffer{limit: gitMaxOutput}
	err := r.localInTo(ctx, dir, out, args...)
	if out.over {
		return nil, errGitOutput
	}
	return out.buf.Bytes(), err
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
// the commit or the tree point. git prints a tree while it reads it, but a diff first holds each
// changed name in memory.
func (r *checkout) addsTooMany(ctx context.Context, point string) (bool, error) {
	base := &nameCounter{limit: math.MaxInt}
	if err := r.localTo(ctx, base, "ls-tree", "-r", "-z", "--name-only", point); err != nil {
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
	return r.remoteIn(ctx, repoDir, args...)
}

func (r *checkout) remoteIn(ctx context.Context, dir string, args ...string) ([]byte, error) {
	out, err := r.git.Run(ctx, r.dir, &r.auth, r.host, r.addr, append([]string{"--git-dir=" + dir}, args...)...)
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

// makeRepo makes an empty bare repository in the work directory.
func (r *checkout) makeRepo(ctx context.Context, dir string) error {
	_, err := r.git.Run(ctx, r.dir, nil, "", netip.Addr{}, "init", "--quiet", "--bare", "--template=", dir)
	return err
}

// fetchCommits puts some commits of the forge into the repository repo, with no history.
func (r *checkout) fetchCommits(ctx context.Context, commits ...string) error {
	args := append([]string{"fetch", "--quiet", "--depth=1", "--no-tags", "--no-recurse-submodules", r.url}, commits...)
	if _, err := r.remote(ctx, args...); err != nil {
		return fmt.Errorf("fetch the base commit: %w", err)
	}
	return nil
}

func (r *checkout) check(ctx context.Context) (reply forgeapi.BundleCheckReply, err error) {
	file := filepath.Join(r.dir, "bundle")
	if err := r.makeRepo(ctx, repoDir); err != nil {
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
	known := []string{r.base}
	if r.target != "" {
		known = append(known, r.target)
	}
	if err := r.fetchCommits(ctx, known...); err != nil {
		return reply, err
	}
	if _, err := r.local(ctx, "bundle", "verify", "--quiet", file); err != nil {
		return reply, refused(err, forgeapi.CodeBundleInvalid, "the bundle needs a commit that is not the base commit of the run")
	}
	if _, err := r.local(ctx, "-c", "fetch.fsckObjects=true", "fetch", "--quiet", "--no-tags", "--no-recurse-submodules",
		file, ref+":"+checkRef); err != nil {
		return reply, refused(err, forgeapi.CodeBundleInvalid, "the bundle holds an object that git refuses")
	}
	// The bundle is not needed any more, and a merge needs its space.
	if err := os.Remove(file); err != nil {
		return reply, fmt.Errorf("remove the bundle: %w", err)
	}
	follows, err := r.isAncestor(ctx, repoDir, r.base, checkRef)
	if err != nil {
		return reply, unreadable(bundleBound(err))
	}
	if !follows {
		return reply, refuse(forgeapi.CodeBundleHistory, "the commits do not start at the base commit of the run")
	}
	commits := []string{checkRef}
	for _, sha := range known {
		commits = append(commits, "^"+sha)
	}
	count, err := r.count(ctx, commits...)
	if err != nil {
		return reply, err
	}
	if count < 1 || count > maxBundleCommits {
		return reply, refuse(forgeapi.CodeBundleCommits, "the bundle holds %d commits, and the limit is %d", count, maxBundleCommits)
	}
	// A merge can bring in a history of its own, and the file list does not show it.
	descend, err := r.count(ctx, append([]string{"--ancestry-path=" + r.base}, commits...)...)
	if err != nil {
		return reply, err
	}
	if descend != count {
		return reply, refuse(forgeapi.CodeBundleInvalid, "%d commits of the bundle do not descend from the base commit of the run", count-descend)
	}
	points, conflicts, err := r.comparePoints(ctx)
	if err != nil {
		return reply, err
	}
	reply.Files, err = r.changedFiles(ctx, points, conflicts)
	if err != nil {
		return reply, err
	}
	for _, name := range conflicts {
		reply.Conflicts = append(reply.Conflicts, strings.ToValidUTF8(name, "\uFFFD"))
	}
	if raw, err := json.Marshal([][]string{reply.Files, reply.Conflicts}); err != nil || len(raw) > maxBundleNames {
		return reply, refuse(forgeapi.CodeBundleFiles, "the file names of the bundle are too long")
	}
	if out, err = r.local(ctx, append([]string{"diff", "--shortstat"}, diffArgs(points[0])...)...); err != nil {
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
	format := "--format=%H%x09%<(" + strconv.Itoa(maxBundleSubject) + ",trunc)%s"
	if out, err = r.local(ctx, append([]string{"log", "--no-show-signature", format}, commits...)...); err != nil {
		return reply, unreadable(err)
	}
	for line := range strings.Lines(string(out)) {
		id, subject, _ := strings.Cut(strings.TrimRight(line, "\n"), "\t")
		reply.Commits = append(reply.Commits, forgeapi.BundleCommit{SHA: id, Subject: cleanSubject(subject)})
	}
	reply.OK, reply.Head = true, sha
	return reply, nil
}

// comparePoints returns the commits or the tree that the file list compares the head
// with, and the files in conflict of an automatic merge. With a merge of the target
// head, the point is the automatic merge, so the list shows only the work of the run.
func (r *checkout) comparePoints(ctx context.Context) (points, conflicts []string, err error) {
	if r.target == "" {
		return []string{r.base}, nil, nil
	}
	merges, err := r.isAncestor(ctx, repoDir, r.target, checkRef)
	if err != nil {
		return nil, nil, unreadable(bundleBound(err))
	}
	if !merges {
		return []string{r.base}, nil, nil
	}
	m, err := r.merge(ctx, r.base, r.target)
	switch {
	case err != nil:
		return nil, nil, err
	case m.result == forgeapi.MergeUpToDate:
		// The start head already held the target head, so the run merged nothing.
		return []string{r.base}, nil, nil
	case m.tree == "":
		return []string{r.base, r.target}, nil, nil
	}
	return []string{m.tree}, m.conflicts, nil
}

// changedFiles returns each file that differs from one of the points, and then each
// file in conflict that no difference names.
func (r *checkout) changedFiles(ctx context.Context, points, conflicts []string) ([]string, error) {
	var files []string
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			files = append(files, strings.ToValidUTF8(name, "\uFFFD"))
		}
	}
	tooMany := refuse(forgeapi.CodeBundleFiles, "the bundle changes more than %d files, or its file names are too long", maxBundleFiles)
	for _, point := range points {
		over, err := r.addsTooMany(ctx, point)
		if err != nil {
			return nil, err
		}
		if over {
			return nil, tooMany
		}
		out, err := r.local(ctx, append([]string{"diff", "--name-only", "-z"}, diffArgs(point)...)...)
		if errors.Is(err, errGitOutput) || bytes.Count(out, []byte{0}) > maxBundleFiles || len(out) > maxBundleNames {
			return nil, tooMany
		}
		if err != nil {
			return nil, unreadable(err)
		}
		for name := range strings.SplitSeq(string(out), "\x00") {
			add(name)
		}
	}
	for _, name := range conflicts {
		add(name)
	}
	if len(files) > maxBundleFiles {
		return nil, tooMany
	}
	return files, nil
}

func diffArgs(point string) []string {
	return []string{"--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", point, checkRef}
}

// bundleBound refuses the bundle for a command that reached a bound.
func bundleBound(err error) error {
	if errors.Is(err, errGitBound) {
		return refuse(forgeapi.CodeBundleInvalid, "git cannot check the bundle inside its limits of memory, disk, and time")
	}
	return err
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
