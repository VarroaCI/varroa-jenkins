// Package secrets reads a secret from the engine of the administrator at the
// moment of use. It stores no value. A consumer uses only Reader, and it sees
// only neutral words: the package of one provider is the only code that knows
// the product.
package secrets

import (
	"context"

	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

// The size limits of one read.
const (
	// MaxReadPaths is the number of different paths in one read.
	MaxReadPaths = 32
	// MaxReadFields is the number of fields that one read names. A field that a
	// read names two times counts two times, here and in MaxAnswerBytes.
	MaxReadFields = 256
	// MaxReadNames is the size of the paths and the field names in the answer of
	// one read. The answer names the path again for each field.
	MaxReadNames = 64 << 10
	// MaxEngineBody is the size of one answer of the engine.
	MaxEngineBody = 1 << 20
	// MaxFieldBytes is the size of one field.
	MaxFieldBytes = 64 << 10
	// MaxAnswerBytes is the size of all fields of one read.
	MaxAnswerBytes = 256 << 10
)

// Subject says who reads, and for what.
type Subject = identity.Subject

// Token is the signed identity of one read.
type Token = identity.Token

// Ref names fields of one secret. A consumer never reads the text of Role or
// Path.
type Ref struct {
	Engine string
	Role   string
	Path   string
	Fields []string
}

// Secret holds the values of one Ref by field name.
type Secret struct{ Fields map[string]Value }

// Reader is the only interface of a consumer. A read answers one Secret for
// each Ref, in the same order, or one *Error and no value.
type Reader interface {
	Read(ctx context.Context, by Subject, refs []Ref) ([]Secret, error)
}

// TokenSource gets one signed identity.
type TokenSource interface {
	Token(ctx context.Context, by Subject, engine string) (Token, error)
}

// Provider is the code of one engine product. Each error of a Provider or a
// Session holds an *Error, and never a value, a token, or a text of the engine.
// An error matches ErrNoAnswer when the connection failed before an answer.
type Provider interface {
	// Check asks for the health of the engine with no identity. A failure is a
	// *CheckError.
	Check(ctx context.Context) error
	// Validate tests a reference with no network call.
	Validate(role, path string) error
	Login(ctx context.Context, t Token, role string) (Session, error)
}

// Session is one login.
type Session interface {
	// Read answers each field of fields, or an error.
	Read(ctx context.Context, path string, fields []string) (Secret, error)
	// Close ends the session at the engine. It has its own limit of time, and a
	// failure has no effect on the read.
	Close()
}
