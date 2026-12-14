package auth

import (
	"errors"
)

// SessionChecker reads the account of a local session again. The local
// provider and MultiProvider implement it. A session checker reads a watch
// cache and never calls the API server.
type SessionChecker interface {
	// CheckSession answers a copy of c with the present groups of the
	// account. It answers an error when the account is gone, has another
	// UID, no longer signs in, or holds a password set after c.PasswordAt.
	CheckSession(c *Claims) (*Claims, error)
}

// ErrNoSessionChecker refuses claims that name a User UID when the provider
// cannot read the account.
var ErrNoSessionChecker = errors.New("provider cannot check a local session")

// CheckSession reads the account of a local session again through p.
// Claims without a UserUID are not a local session and pass unchanged.
func CheckSession(p Provider, c *Claims) (*Claims, error) {
	if c == nil || c.UserUID == "" {
		return c, nil
	}
	sc, ok := p.(SessionChecker)
	if !ok {
		return nil, ErrNoSessionChecker
	}
	return sc.CheckSession(c)
}
