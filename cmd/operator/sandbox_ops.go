package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/sandboxapi"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/substrate"
	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2/none"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
	"github.com/varroaci/varroa-jenkins/internal/keylock"
)

const (
	// sandboxReadTimeout bounds a status and a get. It is less than the wait of
	// the requester, so the operator sends its own reply first.
	sandboxReadTimeout = 8 * time.Second
	// sandboxStartTimeout bounds a start with the wait for the lock.
	sandboxStartTimeout = 4*time.Minute + 50*time.Second
	// sandboxRuntimeStartTimeout bounds the call of the runtime in a start.
	sandboxRuntimeStartTimeout = 4*time.Minute + 30*time.Second
	// sandboxStopTimeout bounds the call of the runtime in a stop. The wait for
	// a start of the same run comes before it.
	sandboxStopTimeout = 2 * time.Minute

	// stoppedRunTTL is the time that a stopped run id stays in memory. It is
	// longer than the largest run timeout of the chart.
	stoppedRunTTL = 5 * time.Hour

	// sandboxConcurrency limits the requests that one replica runs at a time on
	// one verb. A stop holds a slot while it waits for a start, and the
	// requester sends it again, so the limit is higher than forgeConcurrency.
	sandboxConcurrency = 64

	// crashMax bounds the cause of a crash in bytes. A longer text keeps its first
	// crashHead bytes and its end, because a wrapped error has its cause last.
	crashMax  = 500
	crashHead = 150
	crashJoin = " … "

	// substrateMountPath is the projected volume of the chart.
	substrateMountPath = "/var/run/varroa/substrate"
)

// baseResolver is the slice of *forgeops.Ops that a start calls.
type baseResolver interface {
	ResolveBase(ctx context.Context, tenant, repoURL, ref string) (string, error)
	ResolveTrusted(ctx context.Context, tenant, repoURL, ref, commit string) (string, error)
}

// secretLister lists Secrets as records with the key _name.
type secretLister interface {
	ListSecrets(ctx context.Context, namespace, labelSelector string) ([]map[string][]byte, error)
}

// sandboxServer answers the four sandbox verbs. One start or stop of a run id
// runs at a time. The record of the stopped run ids is in memory only: after a
// restart, or on a new shard owner, the deadline sweep is the bound of a start
// that comes after its stop.
type sandboxServer struct {
	runtime v2.Runtime
	forge   baseResolver
	store   crdstore.Backend
	secrets secretLister
	enter   shardEnterer
	rules   agenttasks.RuleOptions
	locks   *keylock.KeyLock
	now     func() time.Time
	logger  *slog.Logger

	mu      sync.Mutex
	stopped map[string]time.Time
}

// sandboxFailure is a refusal with a reply code. The message goes to the
// requester, so it holds no credential value.
type sandboxFailure struct{ code, message string }

func (e *sandboxFailure) Error() string { return e.code + ": " + e.message }

func sandboxFail(code, format string, args ...any) error {
	return &sandboxFailure{code: code, message: fmt.Sprintf(format, args...)}
}

// sandboxErrorReply returns the code and the message of a reply. An error with
// no code is unavailable, so the requester tries again.
func sandboxErrorReply(err error) (code, message string) {
	var f *sandboxFailure
	var crash *v2.CrashError
	switch {
	case err == nil:
		return "", ""
	case errors.As(err, &f):
		return f.code, f.message
	case errors.As(err, &crash):
		return sandboxapi.CodeCrashed, "the sandbox crashed at its start: " + crashCause(crash.Message)
	case errors.Is(err, v2.ErrUnsupported):
		return sandboxapi.CodeUnsupported, "the install has no sandbox runtime"
	case errors.Is(err, v2.ErrInvalidSpec):
		return sandboxapi.CodeInvalid, err.Error()
	case errors.Is(err, v2.ErrWorkerTooSmall):
		return sandboxapi.CodeWorkerTooSmall, "no worker of the pool is large enough for the CPU and memory limits of the task"
	case errors.Is(err, v2.ErrNoWorker):
		return sandboxapi.CodeNoWorker, "no worker of the pool can take the sandbox"
	default:
		return sandboxapi.CodeUnavailable, err.Error()
	}
}

// crashFilters remove the usual forms of a credential from the text of a worker.
// They run in this order on the lines of the text. The Bearer filter is before
// the pairs, because the value of a pair ends at a space.
var crashFilters = []struct {
	match *regexp.Regexp
	with  string
}{
	// A registry can redirect a pull to a URL whose query is a signature.
	{regexp.MustCompile(`(://[^\s?"']*)\?[^\s"']*`), "$1"},
	{regexp.MustCompile(`(://)[^/\s@]+@`), "$1"},
	{regexp.MustCompile(`(?i)(authorization(?:\\*")?[ \t]*:[ \t]*(?:\\*")?)[^"\n]+`), "${1}[removed]"},
	{regexp.MustCompile(`(?i)\b(bearer|basic)[ \t]+[^\s"']+`), "$1 [removed]"},
	// A key with a colon counts only in quotes. The text "fetch the token: not
	// found" holds a cause and no value.
	{regexp.MustCompile(`(?i)(` + crashKey + `[ \t]*=[ \t]*|` + crashKey + `\\*"[ \t]*:[ \t]*)` +
		`(?:\\+"[^"]*"?|"(?:[^"\\]|\\.)*"?|'[^']*'?|\[[^\]]*\]?|[^\s"&]+)`), "${1}[removed]"},
}

// crashKey matches the name of a value that is a credential.
const crashKey = `[\w.-]*(?:token|secret|password|passwd|api[_-]?key|access[_-]?key|signature)[\w.-]*`

// crashCause returns the crash message of a sandbox as one line of at most
// crashMax bytes for a person. The filters run before the cut, so a cut leaves no
// part of a credential.
func crashCause(text string) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r':
			return '\n'
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, " "))
	for _, f := range crashFilters {
		text = f.match.ReplaceAllString(text, f.with)
	}
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return "the runtime gives no cause"
	}
	if len(text) > crashMax {
		// A cut can split a character.
		tail := text[len(text)-(crashMax-crashHead-len(crashJoin)):]
		text = strings.ToValidUTF8(text[:crashHead], "") + crashJoin + strings.ToValidUTF8(tail, "")
	}
	return text
}

// serveSandbox decodes one request and runs work as the shard owner of its
// Tenant. A replica that does not hold the shard returns nil, so it sends no
// reply. The work does not depend on the requester, so it runs to its end when
// the requester is gone.
func serveSandbox[Req any](ctx context.Context, s *sandboxServer, verb string, data []byte, key func(Req) (tenant, runID string), work func(context.Context, Req) (any, error), refuse func(code, message string) any) []byte {
	var req Req
	if err := json.Unmarshal(data, &req); err != nil {
		s.logger.Warn("sandbox request decode failed", "verb", verb, "error", err)
		return encodeSandboxReply(refuse(sandboxapi.CodeInvalid, "invalid request"))
	}
	tenant, runID := key(req)
	wctx, leave, ok := s.enter(ctx, forgeops.ShardKey(tenant))
	if !ok {
		return nil
	}
	defer leave()
	reply, err := work(wctx, req)
	if err != nil {
		code, message := sandboxErrorReply(err)
		level := slog.LevelWarn
		if code == sandboxapi.CodeNoWorker {
			// The requester repeats a start while each worker is busy.
			level = slog.LevelDebug
		}
		s.logger.Log(ctx, level, "sandbox request failed", "verb", verb, "tenant", tenant, "run", runID, "code", code, "error", err)
		return encodeSandboxReply(refuse(code, message))
	}
	return encodeSandboxReply(reply)
}

func (s *sandboxServer) handleStatus(ctx context.Context, data []byte) []byte {
	return serveSandbox(ctx, s, sandboxapi.VerbStatus, data,
		func(r sandboxapi.StatusRequest) (string, string) { return r.Tenant, "" },
		func(ctx context.Context, _ sandboxapi.StatusRequest) (any, error) {
			ctx, cancel := context.WithTimeout(ctx, sandboxReadTimeout)
			defer cancel()
			st, err := s.runtime.Status(ctx)
			return sandboxapi.StatusReply{OK: true, Ready: st.Ready, Reason: st.Reason, Message: st.Message}, err
		},
		func(code, message string) any { return sandboxapi.StatusReply{Code: code, Error: message} })
}

func (s *sandboxServer) handleGet(ctx context.Context, data []byte) []byte {
	return serveSandbox(ctx, s, sandboxapi.VerbGet, data,
		func(r sandboxapi.GetRequest) (string, string) { return r.Tenant, r.RunID },
		func(ctx context.Context, r sandboxapi.GetRequest) (any, error) {
			if err := requireRun(r.Tenant, r.RunID); err != nil {
				return nil, err
			}
			ctx, cancel := context.WithTimeout(ctx, sandboxReadTimeout)
			defer cancel()
			st, err := s.runtime.Get(ctx, r.RunID)
			return sandboxapi.GetReply{OK: true, Phase: string(st.Phase), Message: st.Message}, err
		},
		func(code, message string) any { return sandboxapi.GetReply{Code: code, Error: message} })
}

func (s *sandboxServer) handleStop(ctx context.Context, data []byte) []byte {
	return serveSandbox(ctx, s, sandboxapi.VerbStop, data,
		func(r sandboxapi.StopRequest) (string, string) { return r.Tenant, r.RunID },
		func(ctx context.Context, r sandboxapi.StopRequest) (any, error) {
			if err := requireRun(r.Tenant, r.RunID); err != nil {
				return nil, err
			}
			// The record comes before the lock, so a start that waits for the
			// lock sees it.
			s.markStopped(r.RunID)
			if err := s.locks.Lock(ctx, r.RunID); err != nil {
				return nil, err
			}
			defer s.locks.Unlock(r.RunID)
			return sandboxapi.StopReply{OK: true}, s.stopLocked(ctx, r.RunID)
		},
		func(code, message string) any { return sandboxapi.StopReply{Code: code, Error: message} })
}

func (s *sandboxServer) handleStart(ctx context.Context, data []byte) []byte {
	return serveSandbox(ctx, s, sandboxapi.VerbStart, data,
		func(r sandboxapi.StartRequest) (string, string) { return r.Tenant, r.RunID },
		func(ctx context.Context, r sandboxapi.StartRequest) (any, error) {
			commit, err := s.start(ctx, r)
			return sandboxapi.StartReply{OK: true, BaseCommit: commit}, err
		},
		func(code, message string) any { return sandboxapi.StartReply{Code: code, Error: message} })
}

// start holds the lock of the run id from the first check to the end of the
// runtime call. Two starts that overlap therefore use one base commit, and a
// stop that arrives during a start removes what the start made.
func (s *sandboxServer) start(ctx context.Context, req sandboxapi.StartRequest) (baseCommit string, err error) {
	if err := requireRun(req.Tenant, req.RunID); err != nil {
		return "", err
	}
	if req.Deadline.IsZero() {
		return "", sandboxFail(sandboxapi.CodeInvalid, "the deadline is required")
	}
	ctx, cancel := context.WithTimeout(ctx, sandboxStartTimeout)
	defer cancel()
	if err := s.locks.Lock(ctx, req.RunID); err != nil {
		return "", err
	}
	defer s.locks.Unlock(req.RunID)
	if s.isStopped(req.RunID) {
		return "", sandboxFail(sandboxapi.CodeInvalid, "the run is stopped")
	}

	same, err := agenttasks.SameTenant(ctx, s.store, req.Tenant, req.TenantUID)
	if err != nil {
		return "", fmt.Errorf("read the Tenant: %w", err)
	}
	if !same {
		return "", sandboxFail(sandboxapi.CodeInvalid, "the Tenant of the run changed")
	}
	rules, err := agenttasks.BuildRules(req, s.rules)
	if err != nil {
		return "", sandboxFail(sandboxapi.CodeInvalid, "%v", err)
	}
	if err := s.checkReachSecrets(ctx, req); err != nil {
		return "", err
	}
	spec := v2.Spec{
		RunID: req.RunID, Image: req.Image, Command: req.Command, Env: req.Env, Rules: rules,
		Limits:   v2.Limits{CPUMillis: req.CPUMillis, MemoryBytes: req.MemoryBytes},
		Deadline: req.Deadline,
	}
	if req.Workspace != nil {
		if baseCommit, err = s.baseCommit(ctx, req); err != nil {
			return "", err
		}
		spec.Workspace = &v2.Workspace{Repository: req.Workspace.Repository, BaseCommit: baseCommit}
	}

	rctx, cancelStart := context.WithTimeout(ctx, sandboxRuntimeStartTimeout)
	defer cancelStart()
	err = s.runtime.Start(rctx, spec)
	if errors.Is(err, v2.ErrSpecMismatch) {
		// A run id never gets a second sandbox, so the run id is also stopped.
		s.markStopped(req.RunID)
		if stopErr := s.stopLocked(ctx, req.RunID); stopErr != nil {
			s.logger.Warn("stop of a sandbox with another spec failed", "tenant", req.Tenant, "run", req.RunID, "error", stopErr)
		}
		return "", sandboxFail(sandboxapi.CodeInvalid, "the sandbox of the run differs from the request")
	}
	if err != nil {
		return "", err
	}
	return baseCommit, nil
}

// baseCommit returns the commit that an earlier start of the run recorded. It
// resolves the ref only when no record exists. With the commit of a build, the ref must
// hold that commit, and no other commit takes its place.
func (s *sandboxServer) baseCommit(ctx context.Context, req sandboxapi.StartRequest) (string, error) {
	commit, found, err := s.runtime.BaseCommit(ctx, req.RunID)
	if err != nil {
		return "", fmt.Errorf("read the base commit: %w", err)
	}
	if found {
		return commit, nil
	}
	if w := req.Workspace; w.Commit != "" {
		commit, err = s.forge.ResolveTrusted(ctx, req.Tenant, w.Repository, w.Ref, w.Commit)
	} else {
		commit, err = s.forge.ResolveBase(ctx, req.Tenant, w.Repository, w.Ref)
	}
	switch {
	case errors.Is(err, forgeops.ErrNoReadOnlyCredential):
		host := ""
		if repo, err := forgeurl.NormalizeRepoURL(req.Workspace.Repository); err == nil {
			host = repo.Host
		}
		return "", sandboxFail(sandboxapi.CodeNoReadOnlyCredential, "the tenant has no working read-only credential for %s. "+
			"The token must hold only read permissions, and its repository access must include this repository.", host)
	case errors.Is(err, forgeops.ErrInvalidBase):
		return "", sandboxFail(sandboxapi.CodeInvalid, "%v", err)
	case err != nil:
		return "", fmt.Errorf("resolve the workspace ref: %w", err)
	}
	return commit, nil
}

// checkReachSecrets refuses a reach entry that names a tenant credential, so a
// forge credential never becomes a reach credential.
func (s *sandboxServer) checkReachSecrets(ctx context.Context, req sandboxapi.StartRequest) error {
	named := false
	for _, r := range req.Reach {
		named = named || r.SecretName != ""
	}
	if !named {
		return nil
	}
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, s.store, req.Tenant, "")
	if err != nil {
		return fmt.Errorf("read the Tenant: %w", err)
	}
	if tenant.Spec.Pipelines == nil || tenant.Spec.Pipelines.AgentNamespace == "" {
		return sandboxFail(sandboxapi.CodeInvalid, "the Tenant has no agent namespace")
	}
	records, err := s.secrets.ListSecrets(ctx, tenant.Spec.Pipelines.AgentNamespace, v1alpha1.TenantCredentialSelector)
	if err != nil {
		return fmt.Errorf("list the tenant credentials: %w", err)
	}
	credentials := make(map[string]bool, len(records))
	for _, rec := range records {
		credentials[string(rec["_name"])] = true
	}
	for i, r := range req.Reach {
		if r.SecretName != "" && credentials[r.SecretName] {
			return sandboxFail(sandboxapi.CodeInvalid, "reach[%d] (%s): the Secret %s is a tenant credential", i, r.Host, r.SecretName)
		}
	}
	return nil
}

// stopLocked removes the sandbox of a run. The caller holds the lock of the run.
func (s *sandboxServer) stopLocked(ctx context.Context, runID string) error {
	ctx, cancel := context.WithTimeout(ctx, sandboxStopTimeout)
	defer cancel()
	return s.runtime.Stop(ctx, runID)
}

func (s *sandboxServer) markStopped(runID string) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped == nil {
		s.stopped = map[string]time.Time{}
	}
	for id, at := range s.stopped {
		if now.Sub(at) >= stoppedRunTTL {
			delete(s.stopped, id)
		}
	}
	s.stopped[runID] = now
}

func (s *sandboxServer) isStopped(runID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.stopped[runID]
	return ok && s.now().Sub(at) < stoppedRunTTL
}

func requireRun(tenant, runID string) error {
	if tenant == "" || runID == "" {
		return sandboxFail(sandboxapi.CodeInvalid, "the tenant and the run id are required")
	}
	return nil
}

// encodeSandboxReply returns the JSON form of a reply. HTML escaping is off, so
// a message keeps its characters.
func encodeSandboxReply(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		// The reply types hold only strings and booleans.
		return nil
	}
	return buf.Bytes()
}

// newSandboxRuntime builds the runtime from the environment of the chart. The
// second result is nil when the settings give no client. The first result is
// then the runtime that starts no sandbox.
func newSandboxRuntime(getenv func(string) string, logger *slog.Logger) (v2.Runtime, *substrate.Runtime) {
	rt, err := dialSubstrate(getenv)
	if err != nil {
		logger.Error("agent task sandboxes are off", "error", err)
		return none.New(), nil
	}
	return rt, rt
}

func dialSubstrate(getenv func(string) string) (*substrate.Runtime, error) {
	ns := getenv("VARROA_AGENT_TASKS_SUBSTRATE_NAMESPACE")
	atespace := getenv("VARROA_AGENT_TASKS_SUBSTRATE_ATESPACE")
	if ns == "" || atespace == "" {
		return nil, errors.New("the namespace and the atespace of Agent Substrate are required")
	}
	selector := map[string]string{}
	if raw := getenv("VARROA_AGENT_TASKS_SUBSTRATE_WORKER_SELECTOR"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &selector); err != nil {
			return nil, fmt.Errorf("VARROA_AGENT_TASKS_SUBSTRATE_WORKER_SELECTOR: %w", err)
		}
	}
	dashboard, err := url.Parse(getenv(validate.EnvDashboardURL))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", validate.EnvDashboardURL, err)
	}
	serverName := fmt.Sprintf("api.%s.svc", ns)
	client, err := substrate.Dial(substrate.Config{
		APIAddr:    serverName + ":443",
		ServerName: serverName,
		RootsPath:  substrateMountPath + "/ca.pem",
		TokenPath:  substrateMountPath + "/token",
	})
	if err != nil {
		return nil, err
	}
	return substrate.New(client, substrate.RuntimeConfig{
		Atespace:       atespace,
		WorkerSelector: selector,
		ShimImage:      getenv("VARROA_AGENT_TASKS_SHIM_IMAGE"),
		APIURL:         strings.TrimSuffix(dashboard.String(), "/") + "/api/v1",
		TokenURL:       getenv("VARROA_AGENT_TASKS_TOKEN_URL"),
		DashboardHTTPS: dashboard.Scheme == "https",
	}), nil
}

// sweepSandboxes stops the runs that are past their deadline.
func sweepSandboxes(ctx context.Context, rt *substrate.Runtime, logger *slog.Logger) {
	stopped, err := rt.Sweep(ctx, time.Now())
	if len(stopped) > 0 {
		logger.Info("agent task sandboxes stopped after their deadline", "runs", stopped)
	}
	if err != nil {
		logger.Warn("agent task sandbox sweep failed", "error", err)
	}
}

// sandboxRunner serves one sandbox verb on every replica. It subscribes with no
// queue group, because only the Tenant's shard owner may answer.
type sandboxRunner struct {
	busConn *bus.Conn
	cluster string
	verb    string
	handle  func(ctx context.Context, data []byte) []byte
	logger  *slog.Logger
}

// runners returns one runner for each verb.
func (s *sandboxServer) runners(conn *bus.Conn, cluster string) []*sandboxRunner {
	runner := func(verb string, handle func(context.Context, []byte) []byte) *sandboxRunner {
		return &sandboxRunner{busConn: conn, cluster: cluster, verb: verb, handle: handle, logger: s.logger}
	}
	return []*sandboxRunner{
		runner(sandboxapi.VerbStatus, s.handleStatus),
		runner(sandboxapi.VerbStart, s.handleStart),
		runner(sandboxapi.VerbGet, s.handleGet),
		runner(sandboxapi.VerbStop, s.handleStop),
	}
}

// NeedLeaderElection reports that the runner runs on every replica.
func (r *sandboxRunner) NeedLeaderElection() bool { return false }

// Start serves the verb until ctx ends.
func (r *sandboxRunner) Start(ctx context.Context) error {
	sub, err := r.busConn.ServeRequestsConcurrently(bus.OperatorSandboxSubject(r.cluster, r.verb), "", sandboxConcurrency, func(data []byte) []byte {
		return r.handle(ctx, data)
	})
	if err != nil {
		return fmt.Errorf("subscribe sandbox %s: %w", r.verb, err)
	}
	<-ctx.Done()
	if err := sub.Unsubscribe(); err != nil {
		r.logger.Warn("unsubscribe sandbox verb failed", "verb", r.verb, "error", err)
	}
	return nil
}
