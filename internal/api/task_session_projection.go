package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/pipeapi"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// startedByJSON is the build that started a task run. A reader who cannot read the
// build gets Tenant alone. Ref and Commit are set when the task run checks out the
// revision of the build.
type startedByJSON struct {
	Tenant      string `json:"tenant"`
	Job         string `json:"job,omitempty"`
	RunID       string `json:"runId,omitempty"`
	BuildNumber int64  `json:"buildNumber,omitempty"`
	URL         string `json:"url,omitempty"`
	Ref         string `json:"ref,omitempty"`
	Commit      string `json:"commit,omitempty"`
}

// taskActor names who asked for, decided, or cancelled a task run. Its JSON form is a
// text, or the object of build for a build that the reader can read.
type taskActor struct {
	text  string
	build *startedByJSON
}

// MarshalJSON writes the text or the object.
func (a taskActor) MarshalJSON() ([]byte, error) {
	if a.build != nil {
		return json.Marshal(a.build)
	}
	return json.Marshal(a.text)
}

// UnmarshalJSON reads either form.
func (a *taskActor) UnmarshalJSON(data []byte) error {
	*a = taskActor{}
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '{' {
		a.build = &startedByJSON{}
		return json.Unmarshal(data, a.build)
	}
	return json.Unmarshal(data, &a.text)
}

// taskSessionView is what a reader gets from the context of a task session. StartedBy is
// nil for a run that no build started, and CancelledBy for a run that no one cancelled.
type taskSessionView struct {
	Context     map[string]any
	StartedBy   *startedByJSON
	CancelledBy *taskActor
}

// contextRule says how much of one value of a session context a response holds.
type contextRule struct {
	// keys names the keys of an object. Each other key stays inside. The rule of a
	// list applies to each of its elements.
	keys map[string]contextRule
	kind contextKind
}

// contextKind is zero for a value with no object at any depth. An object of that kind
// stays inside.
type contextKind int

const (
	// contextFree is a payload of the task: its inputs and its usage report. Varroa does
	// not know the names in it, so it passes as it is.
	contextFree contextKind = iota + 1
	// contextActor is a name that can be a run.
	contextActor
)

func contextObject(keys map[string]contextRule) contextRule { return contextRule{keys: keys} }

// plainKeys returns the rules of an object with plain values. more holds its other keys.
func plainKeys(more map[string]contextRule, names ...string) map[string]contextRule {
	out := make(map[string]contextRule, len(names)+len(more))
	for _, name := range names {
		out[name] = contextRule{}
	}
	for name, rule := range more {
		out[name] = rule
	}
	return out
}

// taskContextKeys is the allow list of the keys that Varroa owns in the context of a task
// session, at each depth. Such a key that is absent here is in no response. It leaves out
// caller, build, and trigger.key, because they hold the run id of the calling build.
var taskContextKeys = plainKeys(map[string]contextRule{
	"task":        contextObject(plainKeys(nil, "namespace", "name", "uid", "generation")),
	"trigger":     contextObject(plainKeys(nil, "type", "index")),
	"inputs":      {kind: contextFree},
	"requestedBy": {kind: contextActor},
	"env":         contextObject(plainKeys(nil, "name", "value")),
	"workspace":   contextObject(plainKeys(nil, "repository", "ref")),
	"reach": contextObject(plainKeys(map[string]contextRule{
		"credential": contextObject(plainKeys(map[string]contextRule{
			"secretRef": contextObject(plainKeys(nil, "name", "key")),
		}, "engineCredential", "header", "prefix")),
	}, "host", "port", "scheme", "passthrough", "env", "allowForks")),
	"outputs": contextObject(plainKeys(map[string]contextRule{
		"issues": contextObject(plainKeys(nil, "repo", "forge", "labels")),
		"pullRequest": contextObject(plainKeys(map[string]contextRule{
			"followUps": contextObject(plainKeys(nil, "causes")),
		}, "base")),
	}, "notes", "webhook", "review")),
	"limits": contextObject(plainKeys(nil, "timeout", "cpu", "memory", "concurrency", "runsPerDay", "concurrencyPolicy")),
	"forge": contextObject(plainKeys(nil, "forge", "repository", "event", "number",
		"headSHA", "headRef", "baseSHA", "baseRef", "sender")),
	"followUpEvent": contextObject(map[string]contextRule{
		"build": contextObject(plainKeys(nil, "run", "job", "number")),
		"review": contextObject(plainKeys(map[string]contextRule{
			"comments": contextObject(plainKeys(nil, "path", "line", "body")),
		}, "author", "body", "url", "truncated")),
	}),
	agent.CtxPullRequest: contextObject(plainKeys(nil, "repository", "number", "url", "branch", "base", "opened_by",
		"head", "round", "start_head", "target_head")),
	agent.CtxReport: contextObject(plainKeys(map[string]contextRule{
		agent.ReportUsage:             {kind: contextFree},
		agent.ReportOutputs:           contextObject(plainKeys(nil, agent.OutputIssues, agent.OutputWebhooks)),
		agent.ReportCancelRequestedBy: {kind: contextActor},
		agent.ReportCancelledBy:       {kind: contextActor},
	}, "lastSeq", "outputBytes", "outputChunks", "cut", agent.ReportStopped, "startedAt", agent.ReportUsageSet,
		agent.ReportResultSet, agent.ReportReviewed, agent.ReportBundle, agent.ReportBundleStored, agent.ReportPushing,
		agent.ReportCancelRequested, agent.ReportPullRequestURL, agent.ReportWaiting)),
}, "tenant", "tenantUID", "cluster", "probe", agent.CtxBaseCommit, "image", "command", "goal", "model",
	"dataSharing", "deadline", "grants", "fork", agent.CtxCause)

// taskProjection gives each part of a task session as one reader can see it. Each
// response that holds a session of the kind agent_task uses it. It reads each build one
// time, so its life is one response: a longer one keeps an old right.
type taskProjection struct {
	s      *Server
	claims *auth.Claims
	builds map[[2]string]startedByJSON
	// callers holds the caller of each session that an approval names.
	callers map[uuid.UUID]approvalSession
	// denied holds who denied the approval of each cancelled run. A run with no denial
	// has an empty name.
	denied map[uuid.UUID]string
}

type approvalSession struct {
	other  bool
	caller taskCaller
}

// taskCaller is the build of a task session. Both fields are nil for each other start.
type taskCaller struct {
	Caller *snapshot.Caller        `json:"caller"`
	Build  *snapshot.BuildRevision `json:"build"`
}

func (s *Server) newTaskProjection(claims *auth.Claims) *taskProjection {
	return &taskProjection{
		s: s, claims: claims, builds: map[[2]string]startedByJSON{}, callers: map[uuid.UUID]approvalSession{},
		denied: map[uuid.UUID]string{},
	}
}

// readDenials reads who denied each run of sessions that a denial can have ended, with
// one lookup. A list calls it before it gives its sessions.
func (p *taskProjection) readDenials(ctx context.Context, sessions ...agent.Session) {
	var ids []uuid.UUID
	for _, sess := range sessions {
		if _, ok := p.denied[sess.ID]; ok || sess.Kind != agent.KindAgentTask || sess.State != agent.StateCancelled ||
			sess.TaskReport().CancelledBy != "" || !p.s.deps.AgentTasks {
			continue
		}
		p.denied[sess.ID] = ""
		ids = append(ids, sess.ID)
	}
	if len(ids) == 0 {
		return
	}
	denied, err := p.s.deps.Assistant.Store.DeniedBy(ctx, ids)
	if err != nil {
		p.s.deps.Logger.Warn("read who denied a task run failed", "runs", len(ids), "error", err)
		return // The store can give a part of the answer with an error.
	}
	maps.Copy(p.denied, denied)
}

// cancelledBy names who ended sess. A cancel writes the name to the report. A denial
// writes it only to the approval.
func (p *taskProjection) cancelledBy(ctx context.Context, sess agent.Session) string {
	if by := sess.TaskReport().CancelledBy; by != "" {
		return by
	}
	p.readDenials(ctx, sess)
	return p.denied[sess.ID]
}

// projectTaskSession gives the context of sess through the allow list, and the build
// that started the run in the place of the keys that the list leaves out.
func (p *taskProjection) projectTaskSession(ctx context.Context, sess agent.Session) taskSessionView {
	values, caller, err := readTaskContext(sess)
	if err != nil {
		p.s.deps.Logger.Error("read the context of a task run", "run", sess.ID, "error", err)
		return taskSessionView{Context: map[string]any{}}
	}
	view := taskSessionView{}
	if caller.Caller != nil && p.s.deps.AgentTasks {
		by := p.startedBy(ctx, caller.Caller.Tenant, caller.Caller.RunID, caller)
		view.StartedBy = &by
	}
	// The run checks out the commit of the build, so its base commit is that commit.
	if caller.Build != nil && (view.StartedBy == nil || view.StartedBy.RunID == "") {
		delete(values, agent.CtxBaseCommit)
	}
	actor := func(name string) taskActor { return p.projectTaskActor(ctx, name, caller) }
	view.Context, _ = allowed(contextObject(taskContextKeys), values, actor).(map[string]any)
	p.projectFailedBuild(ctx, sess.Tenant, view.Context)
	if by := p.cancelledBy(ctx, sess); by != "" && p.s.deps.AgentTasks {
		cancelledBy := actor(by)
		view.CancelledBy = &cancelledBy
	}
	return view
}

// projectFailedBuild leaves the tenant alone of the failed build that started a
// follow-up, for a reader who cannot read that build. The build is of the tenant of the
// task.
func (p *taskProjection) projectFailedBuild(ctx context.Context, tenant string, values map[string]any) {
	event, _ := values["followUpEvent"].(map[string]any)
	build, ok := event["build"].(map[string]any)
	if !ok {
		return
	}
	run, _ := build["run"].(string)
	if p.startedBy(ctx, tenant, run, taskCaller{}).RunID == "" {
		event["build"] = map[string]any{"tenant": tenant}
	}
}

// projectTaskActor gives the name of a person as it is, and the name of a run as the
// build that the reader can see. caller is the build of the same session.
func (p *taskProjection) projectTaskActor(ctx context.Context, actor string, caller taskCaller) taskActor {
	tenant, run, ok := pipeapi.ParseActor(actor)
	if !ok {
		return taskActor{text: actor}
	}
	by := p.startedBy(ctx, tenant, run, caller)
	if by.RunID == "" {
		return taskActor{text: "run:" + by.Tenant}
	}
	return taskActor{build: &by}
}

// startedBy gives the build run of tenant. It gives the tenant alone when the reader
// cannot read the build, when the record store does not hold it, and when the store
// gives no answer.
func (p *taskProjection) startedBy(ctx context.Context, tenant, run string, caller taskCaller) startedByJSON {
	key := [2]string{tenant, run}
	by, ok := p.builds[key]
	if !ok {
		by = p.readBuild(ctx, tenant, run)
		p.builds[key] = by
	}
	if by.RunID != "" && caller.Caller != nil && caller.Caller.RunID == run && caller.Build != nil {
		by.Ref, by.Commit = caller.Build.Ref, caller.Build.Commit
	}
	return by
}

func (p *taskProjection) readBuild(ctx context.Context, tenant, id string) startedByJSON {
	alone := startedByJSON{Tenant: tenant}
	if _, err := uuid.Parse(id); err != nil || !p.s.deps.AgentTasks || p.s.deps.RecordStore == nil {
		return alone
	}
	run, err := p.s.deps.RecordStore.GetRunRow(ctx, id)
	if err != nil {
		if !errors.Is(err, recordstore.ErrRunNotFound) {
			p.s.deps.Logger.Warn("read the build of a task run failed", "runId", id, "error", err)
		}
		return alone
	}
	if run.Tenant != tenant || !p.s.canReadRun(p.claims, run.Tenant, run.JobPath, run.CreatedAt) {
		return alone
	}
	return p.s.startedByRun(run)
}

// startedByRun gives run to a reader who passed the run read check. The address is the
// build page, and it is absent without a dashboard address.
func (s *Server) startedByRun(run recordstore.Run) startedByJSON {
	out := startedByJSON{Tenant: run.Tenant, Job: run.JobPath, RunID: run.RunID}
	if run.BuildNumber != nil {
		out.BuildNumber = *run.BuildNumber
	}
	if base := s.dashboardBase(); base != "" {
		out.URL = base + DashboardRunPath(run.Tenant, run.JobPath, run.RunID)
	}
	return out
}

// dashboardBase gives the dashboard address with no slash at its end. It is empty
// without an address.
func (s *Server) dashboardBase() string { return strings.TrimRight(s.deps.DashboardURL, "/") }

// sessionJSON gives sess as the API shape. A session of another kind keeps its context.
func (p *taskProjection) sessionJSON(ctx context.Context, sess agent.Session) assistantSessionJSON {
	if sess.Kind != agent.KindAgentTask {
		return toAssistantSessionJSON(sess)
	}
	view := p.projectTaskSession(ctx, sess)
	sess.Context = view.Context
	out := toAssistantSessionJSON(sess)
	out.StartedBy, out.CancelledBy = view.StartedBy, view.CancelledBy
	return out
}

// approvalJSON gives a as the API shape. Only an approval of a task run can name a run
// as its decider, so only such a name needs its session.
func (p *taskProjection) approvalJSON(ctx context.Context, a agent.Approval, result *string) assistantApprovalJSON {
	out := toAssistantApprovalJSON(a, result)
	if _, _, ok := pipeapi.ParseActor(a.ResolvedBy); !ok {
		return out
	}
	if of := p.approvalSession(ctx, a.SessionID); !of.other {
		out.ResolvedBy = p.projectTaskActor(ctx, a.ResolvedBy, of.caller)
	}
	return out
}

// approvalSession reads the session of an approval. A session that it cannot read counts
// as a task session, so the name of a run never passes unchecked.
func (p *taskProjection) approvalSession(ctx context.Context, id uuid.UUID) approvalSession {
	if of, ok := p.callers[id]; ok {
		return of
	}
	var of approvalSession
	sess, err := p.s.deps.Assistant.Store.GetSession(ctx, id)
	switch {
	case err != nil:
		p.s.deps.Logger.Warn("read the session of an approval failed", "run", id, "error", err)
	case sess.Kind != agent.KindAgentTask:
		of.other = true
	default:
		if _, of.caller, err = readTaskContext(sess); err != nil {
			p.s.deps.Logger.Error("read the context of a task run", "run", id, "error", err)
		}
	}
	p.callers[id] = of
	return of
}

// projectTaskEvent gives e with each name of a run replaced. The task writes the output
// and the result, so those two stay as they are. The stored event does not change.
func (p *taskProjection) projectTaskEvent(ctx context.Context, sess agent.Session, e agent.Event) agent.Event {
	if sess.Kind != agent.KindAgentTask || e.Type == agent.EventOutput || e.Type == agent.EventResult {
		return e
	}
	var payload any
	if err := decodeNumbers(e.Payload, &payload); err != nil {
		return e
	}
	_, caller, err := readTaskContext(sess)
	if err != nil {
		p.s.deps.Logger.Error("read the context of a task run", "run", sess.ID, "error", err)
	}
	changed := false
	payload = replaceRuns(payload, func(name string) taskActor {
		changed = true
		return p.projectTaskActor(ctx, name, caller)
	})
	if !changed {
		return e
	}
	// Each value comes from valid JSON, so the marshal cannot fail.
	e.Payload, _ = json.Marshal(payload)
	return e
}

// replaceRuns replaces each text of v that names a run, at each depth.
func replaceRuns(v any, actor func(string) taskActor) any {
	switch t := v.(type) {
	case string:
		if _, _, ok := pipeapi.ParseActor(t); ok {
			return actor(t)
		}
	case map[string]any:
		for k, e := range t {
			t[k] = replaceRuns(e, actor)
		}
	case []any:
		for i, e := range t {
			t[i] = replaceRuns(e, actor)
		}
	}
	return v
}

// readTaskContext returns a copy of the context of sess and the build that it holds. A
// change of the copy changes no stored value.
func readTaskContext(sess agent.Session) (map[string]any, taskCaller, error) {
	values, caller := map[string]any{}, taskCaller{}
	raw, err := json.Marshal(sess.Context)
	if err != nil {
		return nil, caller, err
	}
	if err := decodeNumbers(raw, &values); err != nil {
		return nil, caller, err
	}
	return values, caller, json.Unmarshal(raw, &caller)
}

// decodeNumbers decodes raw and keeps each digit of a number.
func decodeNumbers(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

// allowed gives the part of v that rule lets out, and nil for none.
func allowed(rule contextRule, v any, actor func(string) taskActor) any {
	if rule.kind == contextFree {
		return v
	}
	switch t := v.(type) {
	case map[string]any:
		if rule.keys == nil {
			return nil
		}
		out := make(map[string]any, len(t))
		for name, value := range t {
			next, ok := rule.keys[name]
			if !ok {
				continue
			}
			if kept := allowed(next, value, actor); kept != nil || value == nil {
				out[name] = kept
			}
		}
		return out
	case []any:
		out := make([]any, 0, len(t))
		for _, value := range t {
			if kept := allowed(rule, value, actor); kept != nil {
				out = append(out, kept)
			}
		}
		return out
	case string:
		if rule.kind == contextActor {
			return actor(t)
		}
	}
	if rule.keys != nil {
		return nil
	}
	return v
}
