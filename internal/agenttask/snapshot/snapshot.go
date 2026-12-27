// Package snapshot holds the copy of a task that its run keeps. A run reads its
// task only from this copy, so a change of the task changes no run that exists.
package snapshot

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/datashare"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/grant"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/startreq"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/validate"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// The CRD defaults of the limits. A task with no limits object gets none of them
// from the API server.
const (
	defaultConcurrency = 1
	defaultRunsPerDay  = 50
)

// Task names the AgentTask object of a run.
type Task struct {
	Namespace  string    `json:"namespace"`
	Name       string    `json:"name"`
	UID        types.UID `json:"uid"`
	Generation int64     `json:"generation"`
}

// Trigger is the trigger that started a run. Index is the place of the trigger
// in the spec, and 0 for a manual start.
type Trigger struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
	Key   string `json:"key"`
}

// ForgeContext is the forge event that started a run.
type ForgeContext struct {
	Forge      string `json:"forge"`
	Repository string `json:"repository"`
	Event      string `json:"event"`
	Number     int    `json:"number,omitempty"`
	HeadSHA    string `json:"headSHA,omitempty"`
	HeadRef    string `json:"headRef,omitempty"`
	BaseSHA    string `json:"baseSHA,omitempty"`
	BaseRef    string `json:"baseRef,omitempty"`
	Sender     string `json:"sender,omitempty"`
}

// Snapshot is the context of an agent_task session row.
type Snapshot struct {
	Task   Task   `json:"task"`
	Tenant string `json:"tenant"`
	// TenantUID is the UID of the Tenant object at the start.
	TenantUID   types.UID                    `json:"tenantUID"`
	Cluster     string                       `json:"cluster"`
	Trigger     Trigger                      `json:"trigger"`
	Inputs      map[string]any               `json:"inputs,omitempty"`
	Probe       bool                         `json:"probe,omitempty"`
	RequestedBy string                       `json:"requestedBy,omitempty"`
	BaseCommit  string                       `json:"baseCommit,omitempty"`
	Image       string                       `json:"image"`
	Command     []string                     `json:"command"`
	Env         []v1alpha1.AgentTaskEnv      `json:"env,omitempty"`
	Goal        string                       `json:"goal,omitempty"`
	Model       string                       `json:"model,omitempty"`
	Workspace   *v1alpha1.AgentTaskWorkspace `json:"workspace,omitempty"`
	Reach       []v1alpha1.AgentTaskReach    `json:"reach,omitempty"`
	Outputs     v1alpha1.AgentTaskOutputs    `json:"outputs"`
	DataSharing string                       `json:"dataSharing"`
	// Limits holds the effective limits, with the defaults and the maximums.
	Limits   v1alpha1.AgentTaskLimits `json:"limits"`
	Deadline time.Time                `json:"deadline"`
	// Grants holds the unattended values that have effect in this run.
	Grants []string      `json:"grants"`
	Fork   bool          `json:"fork,omitempty"`
	Forge  *ForgeContext `json:"forge,omitempty"`
	// Cause is the cause of a follow-up, and empty for each other run. A skipped run
	// holds a cause and no record.
	Cause string `json:"cause,omitempty"`
	// Event is what started an automatic follow-up.
	Event *FollowUpEvent `json:"followUpEvent,omitempty"`
	// PullRequest is the record of the pull request that the run opened or changes.
	PullRequest *agent.PullRequest `json:"pull_request,omitempty"`
	// Caller is the run of a build that asked for this run. The insert of the row writes it,
	// and no later write changes it.
	Caller *Caller `json:"caller,omitempty"`
	// Build is the revision of the build, only when the run checks it out.
	Build *BuildRevision `json:"build,omitempty"`
}

// Caller names one step of a run. Wait is the wait mode at the start.
type Caller struct {
	Cluster string `json:"cluster"`
	Tenant  string `json:"tenant"`
	RunID   string `json:"runID"`
	StepID  string `json:"stepID"`
	Attempt int    `json:"attempt"`
	Wait    string `json:"wait"`
}

// BuildRevision is a commit and the ref of the workspace repository that must hold it.
type BuildRevision struct {
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
}

// Limits returns the effective limits of a task. The run route and the start
// check both use it, so they agree on the concurrency.
func Limits(spec *v1alpha1.AgentTaskSpec, o validate.Options) v1alpha1.AgentTaskLimits {
	var l v1alpha1.AgentTaskLimits
	if spec.Limits != nil {
		l = *spec.Limits
	}
	if l.Concurrency <= 0 {
		l.Concurrency = defaultConcurrency
	}
	if l.RunsPerDay <= 0 {
		l.RunsPerDay = defaultRunsPerDay
	}
	if l.ConcurrencyPolicy == "" {
		l.ConcurrencyPolicy = v1alpha1.AgentTaskConcurrencySkip
	}
	return validate.Clamp(l, o)
}

// From builds the snapshot of one run. tenant is the Tenant object that the
// acceptance check resolved, and it is never nil. The caller reads t one time.
func From(t *v1alpha1.AgentTask, tenant *v1alpha1.Tenant, r startreq.StartRequest, settings agent.Settings, o validate.Options, cluster string, now time.Time) Snapshot {
	t = t.DeepCopy()
	limits := Limits(&t.Spec, o)
	granted, _ := grant.Effective(t, tenant.UID, settings)
	level := agent.DataSharing(t.Spec.DataSharing)
	if level == "" {
		level = agent.DataMetadata
	}
	return Snapshot{
		Task:        Task{Namespace: t.Namespace, Name: t.Name, UID: t.UID, Generation: t.Generation},
		Tenant:      tenant.Name,
		TenantUID:   tenant.UID,
		Cluster:     cluster,
		Trigger:     Trigger{Type: r.TriggerType, Index: r.TriggerIndex, Key: r.TriggerKey},
		Inputs:      r.Inputs,
		Probe:       r.Probe,
		RequestedBy: r.RequestedBy,
		Image:       t.Spec.Image,
		Command:     t.Spec.Command,
		Env:         t.Spec.Env,
		Goal:        t.Spec.Goal,
		Model:       t.Spec.Model,
		Workspace:   t.Spec.Workspace,
		Reach:       t.Spec.Reach,
		Outputs:     t.Spec.Outputs,
		DataSharing: string(datashare.Min(level, datashare.TenantLevel(settings.TenantDataSharing, tenant.Name))),
		Limits:      limits,
		Deadline:    now.Add(limits.Timeout.Duration).UTC(),
		Grants:      append([]string{}, granted...),
	}
}

// Context returns s in the form of the session context.
func (s Snapshot) Context() (map[string]any, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encode the snapshot: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("encode the snapshot: %w", err)
	}
	out, _ = WithoutNUL(out).(map[string]any)
	return out, nil
}

// WithoutNUL replaces each NUL character. A jsonb column refuses it, so the row
// of a request that holds one could never be written.
func WithoutNUL(v any) any {
	switch t := v.(type) {
	case string:
		return strings.ReplaceAll(t, "\x00", "\uFFFD")
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[strings.ReplaceAll(k, "\x00", "\uFFFD")] = WithoutNUL(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = WithoutNUL(e)
		}
		return out
	}
	return v
}

// FollowUpEvent is what started an automatic follow-up. One field is set.
type FollowUpEvent struct {
	Build  *FailedBuild `json:"build,omitempty"`
	Review *Review      `json:"review,omitempty"`
}

// FailedBuild is the failed build of the cause build_failed.
type FailedBuild struct {
	Run    string `json:"run"`
	Job    string `json:"job"`
	Number int64  `json:"number"`
}

// Review is the review of the cause changes_requested. A person wrote each text of it.
type Review struct {
	Author   string                   `json:"author"`
	Body     string                   `json:"body"`
	URL      string                   `json:"url,omitempty"`
	Comments []forgeapi.ReviewComment `json:"comments,omitempty"`
	// Truncated is true when the review has more text than the run gets.
	Truncated bool `json:"truncated,omitempty"`
}

// IsFollowUp reports whether the run changes the pull request of an earlier run. A
// record is no proof, because a first run holds one after its pull request opened.
func (s Snapshot) IsFollowUp() bool { return s.Cause != "" && s.PullRequest != nil }

// PullRequestHead returns the head commit of a pull request at the start of the run and
// the ref that serves it: the pull request of a follow-up, else the one of the trigger.
// It answers false when the run has no pull request, or when the workspace is another
// repository, which does not hold that commit.
func (s Snapshot) PullRequestHead() (commit, fetchRef string, ok bool) {
	if s.IsFollowUp() {
		return s.PullRequest.StartHead, pullRef(s.PullRequest.Number), true
	}
	f := s.Forge
	if f == nil || f.Number < 1 || f.HeadSHA == "" || s.Workspace == nil || !forgeurl.SameRepo(s.Workspace.Repository, f.Repository) {
		return "", "", false
	}
	return f.HeadSHA, pullRef(f.Number), true
}

// FetchRef returns the ref that the sandbox fetches beside the branches and the tags of its
// clone, or an empty string. The commit of a pull request is on no branch.
func (s Snapshot) FetchRef() string {
	if _, ref, ok := s.PullRequestHead(); ok {
		return ref
	}
	if s.Build != nil {
		return s.Build.Ref
	}
	return ""
}

func pullRef(number int) string { return fmt.Sprintf("refs/pull/%d/head", number) }

// Read decodes the snapshot of a task row. Each reader of a task row uses it.
func Read(s agent.Session) (Snapshot, error) {
	raw, err := json.Marshal(s.Context)
	if err != nil {
		return Snapshot{}, fmt.Errorf("read the snapshot of %s: %w", s.ID, err)
	}
	var out Snapshot
	if err := json.Unmarshal(raw, &out); err != nil {
		return Snapshot{}, fmt.Errorf("read the snapshot of %s: %w", s.ID, err)
	}
	return out, nil
}

// Known reports whether this version knows each part of a run. A run with an
// unknown part answers an UnknownPartError, and only a newer version can act on it.
// The rule reads nothing below agent.CtxReport, because the platform adds marks
// there during a run.
func Known(s agent.Session) error {
	values := maps.Clone(s.Context)
	delete(values, agent.CtxReport)
	raw, err := json.Marshal(values)
	if err != nil {
		return fmt.Errorf("read the snapshot of %s: %w", s.ID, err)
	}
	var snap Snapshot
	if err := startreq.DecodeStrict(raw, &snap); err != nil {
		return err
	}
	if !knownStored(snap.Trigger.Type) {
		return &startreq.UnknownPartError{Part: "trigger.type"}
	}
	if !followup.KnownCause(snap.Cause) {
		return &startreq.UnknownPartError{Part: "cause"}
	}
	return nil
}

// knownStored reports whether this version can own a stored run of the trigger type. A
// build starts a run with no message on the stream, so startreq.KnownTrigger does not know
// the type pipeline.
func knownStored(triggerType string) bool {
	return startreq.KnownTrigger(triggerType) || triggerType == v1alpha1.AgentTaskTriggerPipeline
}

// SameTenant reports whether a run belongs to the present Tenant object. The
// creation time of a Tenant has a precision of one second, and the UID is exact.
func SameTenant(s Snapshot, tenant *v1alpha1.Tenant) bool {
	return tenant != nil && s.TenantUID != "" && tenant.UID == s.TenantUID
}

// RunOf reports whether the row sess belongs to the present Tenant object. A row
// whose snapshot does not decode belongs to none.
func RunOf(sess agent.Session, tenant *v1alpha1.Tenant) bool {
	s, err := Read(sess)
	return err == nil && SameTenant(s, tenant)
}
