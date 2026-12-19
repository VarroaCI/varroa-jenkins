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
// nil when the BFF holds no record of the credential to read again: an IdP
// or LDAP session. watchStream closes such a stream at Claims.ExpiresAt. Each
// credential kind is one case here.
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

// sessionExpired reports whether a session token with the exp time exp is
// expired at now. A zero exp never expires. It adds no leeway: the token is
// expired from the start of the exp second, which is when go-oidc refuses an
// ID token. The local and LDAP verifiers accept a token during the exp
// second, so this function can be up to one second earlier than they are.
func sessionExpired(exp, now time.Time) bool {
	return !exp.IsZero() && now.After(exp)
}

// watchStream returns a context that ends when check refuses the credential,
// when check answers other groups than claims, or at claims.ExpiresAt. An
// error that wraps ErrCheckUnavailable keeps the stream open. A nil check and
// a zero ExpiresAt return ctx unchanged. The stream handler ends with the
// context, and the client opens a new stream. Call the returned function
// when the handler returns: it stops the expiry timer.
func watchStream(ctx context.Context, check credentialCheck, claims *Claims, logger *slog.Logger) (context.Context, context.CancelFunc) {
	var exp time.Time
	if claims != nil {
		exp = claims.ExpiresAt
	}
	if check == nil && exp.IsZero() {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	stopExpiry := func() bool { return false }
	if !exp.IsZero() {
		expiry := time.AfterFunc(time.Until(exp), func() {
			if ctx.Err() == nil {
				logger.Info("closing an event stream: the session expired")
				cancel()
			}
		})
		stopExpiry = expiry.Stop
	}
	stop := func() {
		stopExpiry()
		cancel()
	}
	if check == nil {
		return ctx, stop
	}
	every := streamRecheckInterval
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
	return ctx, stop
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
