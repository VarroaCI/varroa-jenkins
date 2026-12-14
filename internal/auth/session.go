package auth

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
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

// sessionRecheckInterval is how often an open event stream of a local
// session reads the account again. It bounds how long a stream stays open
// after the account is deleted, its groups change, or its password changes.
var sessionRecheckInterval = 15 * time.Second

// watchSession returns a context that ends when the account of a local
// session is gone or holds other groups than claims. The stream handler
// ends with the context, and the client opens a new stream with a new
// ticket. Claims that are not a local session return ctx unchanged.
func watchSession(ctx context.Context, p Provider, claims *Claims, logger *slog.Logger) (context.Context, context.CancelFunc) {
	if claims == nil || claims.UserUID == "" {
		return ctx, func() {}
	}
	every := sessionRecheckInterval
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				live, err := CheckSession(p, claims)
				if err == nil && sameGroups(live.Groups, claims.Groups) {
					continue
				}
				logger.Info("closing an event stream: the local account changed", "error", err)
				cancel()
				return
			}
		}
	}()
	return ctx, cancel
}

// sameGroups reports whether a and b hold the same group names in any order.
func sameGroups(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}
