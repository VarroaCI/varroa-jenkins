package startreq

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/followup"
)

// ErrNoObject means that the bytes of a request hold no JSON object. No replica
// can read them.
var ErrNoObject = errors.New("the request holds no JSON object")

// UnknownPartError names a part of a request or of a run that this version does
// not know. A newer version wrote it, so a caller must not act without the part.
// Part is a name and never a value.
type UnknownPartError struct{ Part string }

func (e *UnknownPartError) Error() string { return "the part " + e.Part + " is not known" }

var (
	knownTriggers = []string{
		v1alpha1.AgentTaskTriggerManual, v1alpha1.AgentTaskTriggerCron, v1alpha1.AgentTaskTriggerWebhook,
		v1alpha1.AgentTaskTriggerForge, v1alpha1.AgentTaskTriggerPlatform, TriggerFollowUp,
	}
	knownForgeEvents = []string{
		EventPullRequestOpened, EventPullRequestSynchronize, EventPullRequestReopened, EventIssueCommentCreated, EventPush,
	}
)

// KnownTrigger reports whether this version can start and own a run of the type. The
// type pipeline is not here, because no door may put a start of a build on the stream.
func KnownTrigger(triggerType string) bool { return slices.Contains(knownTriggers, triggerType) }

// Decode reads one start request. A part that this version does not know answers
// an UnknownPartError and the parts that it knows, so a log line can name the task.
func Decode(data []byte) (StartRequest, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil || object == nil {
		return StartRequest{}, ErrNoObject
	}
	var out StartRequest
	if err := DecodeStrict(data, &out); err != nil {
		return out, err
	}
	if !KnownTrigger(out.TriggerType) {
		return out, &UnknownPartError{Part: "triggerType"}
	}
	// KnownCause also reads stored runs, so it accepts a cause that no request can hold.
	if !followup.KnownCause(out.Cause) || out.Cause == followup.CausePipeline {
		return out, &UnknownPartError{Part: "cause"}
	}
	if out.TriggerType != v1alpha1.AgentTaskTriggerForge {
		return out, nil
	}
	raw, err := json.Marshal(out.Inputs)
	if err != nil {
		return out, err
	}
	var in ForgeInputs
	if err := DecodeStrict(raw, &in); err != nil {
		return out, err
	}
	if !slices.Contains(knownForgeEvents, in.Event) {
		return out, &UnknownPartError{Part: "inputs.event"}
	}
	return out, nil
}

// DecodeStrict decodes raw into out and refuses each field that out does not have.
func DecodeStrict(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err := dec.Decode(out)
	if err == nil {
		return nil
	}
	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return &UnknownPartError{Part: strings.Trim(name, `"`)}
	}
	var wrong *json.UnmarshalTypeError
	if errors.As(err, &wrong) {
		return &UnknownPartError{Part: wrong.Field}
	}
	return &UnknownPartError{Part: "a value"}
}
