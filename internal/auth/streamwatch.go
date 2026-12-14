package auth

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
)

// streamRecheckInterval is how often an open event stream checks its
// credential again. It bounds how long a stream stays open after the
// credential fails a check.
var streamRecheckInterval = 15 * time.Second

// ErrCheckUnavailable marks a credential check that could not read its store.
// The stream stays open, and the next tick checks again.
var ErrCheckUnavailable = errors.New("credential check unavailable")

// ErrNoKeyChecker refuses the claims of an API key when no key verifier is set.
var ErrNoKeyChecker = errors.New("no key verifier can check an API key")

// credentialCheck reads the credential of an open stream again. It answers
// the present claims of the credential, or an error.
type credentialCheck func(ctx context.Context) (*Claims, error)

// streamCheck answers the check of the credential behind claims. It answers
// nil when an open stream does not check the credential: an IdP session
// carries an expiry. Each credential kind is one case here.
func streamCheck(p Provider, kv APIKeyVerifier, claims *Claims) credentialCheck {
	switch {
	case claims == nil:
		return nil
	case claims.UserUID != "":
		return func(context.Context) (*Claims, error) { return CheckSession(p, claims) }
	case claims.APIKeyPrefix != "":
		prefix := claims.APIKeyPrefix
		if kv == nil {
			return func(context.Context) (*Claims, error) { return nil, ErrNoKeyChecker }
		}
		return func(ctx context.Context) (*Claims, error) { return kv.CheckKey(ctx, prefix) }
	default:
		return nil
	}
}

// watchStream returns a context that ends when check refuses the credential
// or answers other groups than claims. An error that wraps
// ErrCheckUnavailable keeps the stream open. A nil check returns ctx
// unchanged. The stream handler ends with the context, and the client opens
// a new stream.
func watchStream(ctx context.Context, check credentialCheck, claims *Claims, logger *slog.Logger) (context.Context, context.CancelFunc) {
	if check == nil {
		return ctx, func() {}
	}
	every := streamRecheckInterval
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		unavailable := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				checkCtx, stop := context.WithTimeout(ctx, every)
				live, err := check(checkCtx)
				stop()
				if errors.Is(err, ErrCheckUnavailable) {
					if !unavailable {
						logger.Warn("cannot check the credential of an event stream; the stream stays open", "error", err)
					}
					unavailable = true
					continue
				}
				unavailable = false
				if err == nil && sameGroups(live.Groups, claims.Groups) {
					continue
				}
				logger.Info("closing an event stream: the credential changed", "error", err)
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
