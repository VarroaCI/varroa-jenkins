package secrets

import (
	"errors"

	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// Reason says why a read failed, in neutral words.
type Reason string

// The reasons of a read that fails.
const (
	ReasonEngineLocked        Reason = "EngineLocked"
	ReasonEngineUnreachable   Reason = "EngineUnreachable"
	ReasonIdentityUnavailable Reason = identity.ReasonUnavailable
	ReasonIdentityRefused     Reason = identity.ReasonRefused
	ReasonLoginRefused        Reason = "LoginRefused"
	ReasonReadRefused         Reason = "ReadRefused"
	ReasonNotFound            Reason = "NotFound"
	ReasonFieldMissing        Reason = "FieldMissing"
	ReasonLeaseUnsupported    Reason = "LeaseUnsupported"
	ReasonTooLarge            Reason = "TooLarge"
	ReasonInvalidReference    Reason = "InvalidReference"
	ReasonHostRefused         Reason = "HostRefused"
)

type reasonRow struct {
	retry bool
	text  string
}

// reasonTable is the one table of the texts. The rows LoginRefused,
// FieldMissing, and HostRefused get a second part in Text.
var reasonTable = map[Reason]reasonRow{
	ReasonEngineLocked:        {true, "The secrets engine is locked. An administrator must unlock it."},
	ReasonEngineUnreachable:   {true, "The secrets engine does not answer."},
	ReasonIdentityUnavailable: {true, "Varroa cannot sign the identity of this build now."},
	ReasonIdentityRefused:     {false, "Varroa refuses the identity. This cell does not run the build."},
	ReasonLoginRefused:        {false, "The engine refuses the role for this build."},
	ReasonReadRefused:         {false, "The engine refuses the path for this role."},
	ReasonNotFound:            {false, "The engine holds no secret at this path."},
	ReasonFieldMissing:        {false, "The secret has no field "},
	ReasonLeaseUnsupported:    {false, "The secret has a lease. This version reads only stored values."},
	ReasonTooLarge:            {false, "The secret is larger than 64 KiB."},
	ReasonInvalidReference:    {false, "The engine or the path is not in the configuration."},
	ReasonHostRefused:         {false, "The credential "},
}

// The words of Error.Claim that are not claims of an identity.
const (
	ClaimTime      = "time"
	ClaimSignature = "signature"
	ClaimRole      = "role"
)

// claimNames is the closed list of the names that a refusal can show.
var claimNames = map[string]bool{
	"iss": true, "aud": true, "sub": true, "jti": true,
	"cluster": true, "tenant": true, "purpose": true, "job": true,
	"ref_type": true, "ref": true, "replayed_ref": true, "fork": true,
	"repository": true, "script": true, "run_id": true,
	"upstream_tenant": true, "task": true, "model_provider": true,
	ClaimTime: true, ClaimSignature: true, ClaimRole: true,
}

// KnownClaim returns name when it is in the closed list, and "" otherwise.
func KnownClaim(name string) string {
	if claimNames[name] {
		return name
	}
	return ""
}

// Error is a read that failed. It holds no value, no token, and no text of the
// engine.
type Error struct {
	Reason Reason
	// Claim is the claim that the engine refuses, or "".
	Claim string
	// Field is the missing field of FieldMissing, or the id of the credential
	// of HostRefused. An activity event names no missing field, so it is then "".
	Field string
	// Host is the host that the lookup of HostRefused named, or "".
	Host string
	// Retry says that the same read can work later.
	Retry bool
}

// NewError returns the error of a reason, with its Retry.
func NewError(r Reason) *Error { return &Error{Reason: r, Retry: reasonTable[r].retry} }

// Text returns the text for a person.
func (e *Error) Text() string {
	text := reasonTable[e.Reason].text
	switch e.Reason {
	case ReasonLoginRefused:
		switch claim := KnownClaim(e.Claim); claim {
		case "":
			return text + " The audit log of the engine gives the cause."
		case ClaimTime:
			return text + " The clocks of Varroa and the engine do not agree."
		case ClaimSignature:
			return text + " The engine does not have the present key of Varroa."
		case ClaimRole:
			return text + " The engine has no role with this name."
		default:
			return text + " The rule on " + claim + " does not match."
		}
	case ReasonFieldMissing:
		if e.Field == "" {
			return "The secret lacks a field of the reference."
		}
		return text + e.Field + "."
	case ReasonHostRefused:
		text += e.Field + " is not for this host."
		if e.Host == "" {
			text += " Use ssh:// for this remote."
		}
	}
	return text
}

// Error returns the reason and its text.
func (e *Error) Error() string { return string(e.Reason) + ": " + e.Text() }

// ReasonOf returns the reason of err. ok is false when err holds no *Error.
func ReasonOf(err error) (reason Reason, ok bool) {
	var e *Error
	if !errors.As(err, &e) {
		return "", false
	}
	return e.Reason, true
}

// ErrNoAnswer marks a connection that failed before any answer. Only such a
// request is safe to repeat.
var ErrNoAnswer = identity.ErrNoAnswer

// CheckError is a health check that failed.
type CheckError struct {
	Err *Error
	// TLS says that the TLS handshake failed.
	TLS bool
	// Cause is one sentence for the administrator. It holds no text of the
	// engine.
	Cause string
}

// Error returns the reason, its text, and the cause.
func (e *CheckError) Error() string { return e.Err.Error() + " " + e.Cause }

// Unwrap returns the *Error.
func (e *CheckError) Unwrap() error { return e.Err }
