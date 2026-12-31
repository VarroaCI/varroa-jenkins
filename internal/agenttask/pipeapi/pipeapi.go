// Package pipeapi holds the two core NATS requests that the recorder sends to
// varroa-agent for a build: the start of a task run and its cancel. The recorder imports
// it, so it imports no session store.
package pipeapi

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/strict"
)

// The values of StartAsk.Trigger and StartAsk.Cause. The recorder always sends both. The
// cause has an effect only when the start is a round.
const (
	TriggerPipeline = v1alpha1.AgentTaskTriggerPipeline
	CausePipeline   = "pipeline"
)

// The build classes that can start a task. The recorder refuses each other class, so an
// ask never holds one.
const (
	ClassNotChangeRequest = "not_change_request"
	ClassChangeRequest    = "change_request"
)

// The wait modes of a start.
const (
	WaitWaited  = "waited"
	WaitStarted = "started"
)

// The outcomes of a start.
const (
	OutcomeCreated  = "created"
	OutcomeSkipped  = "skipped"
	OutcomeExisting = "existing"
	OutcomeRefused  = "refused"
)

// The reasons of OutcomeRefused.
const (
	// ReasonTaskNotAvailable covers each failed authorization. The answer does not say
	// which check failed, so a build cannot find the tasks that exist.
	ReasonTaskNotAvailable = "TASK_NOT_AVAILABLE"
	// ReasonFollowUpNotAllowed means that the task gives no consent to a round by a build.
	ReasonFollowUpNotAllowed = "FOLLOW_UP_NOT_ALLOWED"
	// ReasonExpired means that the deadline of the ask passed before the row.
	ReasonExpired = "EXPIRED"
)

// The answers of a cancel.
const (
	AnswerCancelled = "cancelled"
	// AnswerDeferred means that a push is in progress. Its end applies the cancel.
	AnswerDeferred = "deferred"
	// AnswerClaimed means that a person decides about the approval now.
	AnswerClaimed = "claimed"
	// AnswerEnded means that the run has an end state, or that no such run exists.
	AnswerEnded = "ended"
	// AnswerRetry means that the state changed during each try.
	AnswerRetry = "retry"
)

// Caller is the run that calls the step.
type Caller struct {
	Cluster string `json:"cluster"`
	Tenant  string `json:"tenant"`
	JobPath string `json:"jobPath"`
	RunID   string `json:"runID"`
	StepID  string `json:"stepID"`
	Attempt int    `json:"attempt"`
	// Wait is the wait mode at the start.
	Wait string `json:"wait"`
}

// Revision is the trusted revision of a build.
type Revision struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	Commit     string `json:"commit"`
}

// StartAsk asks for one run of a task. Each ask of one reservation holds the same values.
type StartAsk struct {
	Trigger string `json:"trigger"`
	Cause   string `json:"cause"`
	// Tenant is the tenant of the task, and TenantUID is the UID of its object at the
	// admission.
	Tenant    string         `json:"tenant"`
	TenantUID types.UID      `json:"tenantUID"`
	Task      string         `json:"task"`
	Inputs    map[string]any `json:"inputs,omitempty"`
	Caller    Caller         `json:"caller"`

	BuildClass   string    `json:"buildClass"`
	SourceBranch string    `json:"sourceBranch,omitempty"`
	Trusted      *Revision `json:"trusted,omitempty"`
	// Deadline is the time after which the ask inserts no session. The clock of the
	// database decides.
	Deadline time.Time `json:"deadline"`
}

// StartReply answers a start. Reason is set only for OutcomeRefused, and SkipReason only
// for OutcomeSkipped.
type StartReply struct {
	Outcome    string    `json:"outcome"`
	Reason     string    `json:"reason,omitempty"`
	SessionID  string    `json:"sessionID,omitempty"`
	Namespace  string    `json:"namespace,omitempty"`
	TaskUID    types.UID `json:"taskUID,omitempty"`
	StartedAt  time.Time `json:"startedAt,omitzero"`
	SkipReason string    `json:"skipReason,omitempty"`
}

// CancelAsk asks for the end of one task run. Canceller has the form of Actor.
type CancelAsk struct {
	SessionID string `json:"sessionID"`
	Reason    string `json:"reason"`
	Canceller string `json:"canceller"`
}

// CancelReply answers a cancel. State is set only for AnswerEnded, and it is empty when
// no such run exists.
type CancelReply struct {
	Answer string `json:"answer"`
	State  string `json:"state,omitempty"`
}

// Key returns the trigger key of one attempt of one step.
func Key(runID, stepID string, attempt int) string {
	return fmt.Sprintf("pipeline:%s:%s:a%d", runID, stepID, attempt)
}

// Actor returns the name of a run that starts or cancels a task run.
func Actor(tenant, runID string) string { return ActorPrefix + tenant + "/" + runID }

// ActorPrefix starts each name of a run.
const ActorPrefix = "run:"

// ParseActor returns the tenant and the run id of a name that Actor made. It answers
// false for each other name.
func ParseActor(actor string) (tenant, runID string, ok bool) {
	rest, ok := strings.CutPrefix(actor, ActorPrefix)
	if !ok {
		return "", "", false
	}
	// A run id holds no slash, and a tenant can.
	i := strings.LastIndexByte(rest, '/')
	if i < 1 || i == len(rest)-1 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

// ErrIncomplete means that an ask has no value for a part that it must hold.
var ErrIncomplete = errors.New("the ask is not complete")

// DecodeStartAsk reads one ask. An unknown field, trigger, cause, or build class answers
// an UnknownPartError and the parts that this version knows, so a log line can name the
// task. The names in Inputs are free.
func DecodeStartAsk(data []byte) (StartAsk, error) {
	var out StartAsk
	if err := strict.Decode(data, &out); err != nil {
		return out, err
	}
	unknown := func(part string) (StartAsk, error) { return out, &strict.UnknownPartError{Part: part} }
	switch {
	case out.Trigger != TriggerPipeline:
		return unknown("trigger")
	case out.Cause != CausePipeline:
		return unknown("cause")
	case !slices.Contains([]string{ClassNotChangeRequest, ClassChangeRequest}, out.BuildClass):
		return unknown("buildClass")
	}
	c := out.Caller
	if out.Tenant == "" || out.TenantUID == "" || out.Task == "" || out.Deadline.IsZero() ||
		c.Tenant == "" || c.JobPath == "" || c.RunID == "" || c.StepID == "" || c.Attempt < 1 {
		return out, ErrIncomplete
	}
	return out, nil
}

// DecodeCancelAsk reads one cancel ask with the same rule for an unknown field.
func DecodeCancelAsk(data []byte) (CancelAsk, error) {
	var out CancelAsk
	if err := strict.Decode(data, &out); err != nil {
		return out, err
	}
	if out.SessionID == "" || out.Canceller == "" {
		return out, ErrIncomplete
	}
	return out, nil
}
