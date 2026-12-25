// Package identity holds the facts and the signed form of the identity that
// Varroa shows to a secrets engine.
package identity

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"
)

// Purpose says why Varroa reads a secret.
type Purpose string

// The purposes of an identity. An administrator writes rules on these texts.
const (
	// PurposeBuild is a read of a run with the script of its job.
	PurposeBuild Purpose = "build"
	// PurposeReplay is a read of a run with a replaced script.
	PurposeReplay Purpose = "replay"
	// PurposeJob is a read for a job or a branch item with no known run.
	PurposeJob Purpose = "job"
	// PurposeProject is a read for a multibranch project or a folder.
	PurposeProject Purpose = "project"
	// PurposeForge is a read of the operator for a call to a forge.
	PurposeForge Purpose = "forge"
	// PurposeAgentTask is a read of the operator for an agent task.
	PurposeAgentTask Purpose = "agent_task"
	// PurposeAssistant is a read of a model key.
	PurposeAssistant Purpose = "assistant"
)

// Life is the time between the signature and the end of an identity.
const Life = 300 * time.Second

// Subject is what a reader knows about the read. It holds no cluster, because
// the bus subject of the request proves the cluster. An empty field is a fact
// that the read does not have. The type stays comparable: a cache uses the
// whole value as its key.
type Subject struct {
	Purpose Purpose `json:"purpose,omitempty"`
	Tenant  string  `json:"tenant,omitempty"`
	// ItemPath is the full name of the Jenkins item, as Jenkins encodes it.
	ItemPath string `json:"itemPath,omitempty"`
	// Job is the job path below the tenant folder, with no branch item.
	Job string `json:"job,omitempty"`
	// RefType is branch, tag, or change_request.
	RefType string `json:"refType,omitempty"`
	Ref     string `json:"ref,omitempty"`
	// Fork is "true", "false", or empty. An engine compares claims as text.
	Fork       string `json:"fork,omitempty"`
	Repository string `json:"repository,omitempty"`
	// Script is repository, job, or replaced.
	Script string `json:"script,omitempty"`
	RunID  string `json:"runId,omitempty"`
	// Task is the name of the AgentTask.
	Task string `json:"task,omitempty"`
	// ModelProvider is the name of the model provider.
	ModelProvider string `json:"modelProvider,omitempty"`
}

// redacted is the only printed form of a Token.
const redacted = "[redacted]"

// errEncode refuses each encoding of a Token.
var errEncode = errors.New("an identity token has no encoded form")

// Token is one signed identity. It prints [redacted]. The text is inside a
// function, because fmt prints the unexported fields of an outer struct with no
// call of Format, and it follows a pointer.
type Token struct {
	raw func() string
	exp time.Time
}

// NewToken holds the signed text raw, which ends at exp.
func NewToken(raw string, exp time.Time) Token {
	return Token{raw: func() string { return raw }, exp: exp}
}

// Raw returns the signed text. A test lists each caller.
func (t Token) Raw() string {
	if t.raw == nil {
		return ""
	}
	return t.raw()
}

// Expires returns the end of the token.
func (t Token) Expires() time.Time { return t.exp }

// Format prints [redacted] for each verb.
func (Token) Format(s fmt.State, _ rune) { _, _ = io.WriteString(s, redacted) }

// String returns [redacted].
func (Token) String() string { return redacted }

// LogValue returns [redacted].
func (Token) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON returns an error.
func (Token) MarshalJSON() ([]byte, error) { return nil, errEncode }

// MarshalText returns an error.
func (Token) MarshalText() ([]byte, error) { return nil, errEncode }
