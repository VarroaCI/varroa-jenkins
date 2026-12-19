package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// grantDecision is the answer of the grant check of an event stream.
type grantDecision int

const (
	// grantAllowed means that the reader holds the grant.
	grantAllowed grantDecision = iota
	// grantRefused means that the reader does not hold the grant. Only this
	// answer closes an open stream.
	grantRefused
	// grantUnknown means that the check could not read a source of the
	// decision. An open stream stays open, and the next tick checks again.
	grantUnknown
)

// grantOf answers grantAllowed for true and grantRefused for false.
func grantOf(allowed bool) grantDecision {
	if allowed {
		return grantAllowed
	}
	return grantRefused
}

// grantRecheckInterval is the wait between two grant checks of an open event
// stream. The credential watch of internal/auth uses the same interval.
const grantRecheckInterval = 15 * time.Second

// grantCheckTimeout bounds one grant check. It is shorter than the interval,
// so a refusal closes a stream at most grantRecheckInterval plus
// grantCheckTimeout after the watch caches of the BFF hold the change.
const grantCheckTimeout = 5 * time.Second

// newGrantTicker answers the ticks of one grant check loop and a function
// that stops them.
func (s *Server) newGrantTicker() (<-chan time.Time, func()) {
	if s.grantTicker != nil {
		return s.grantTicker()
	}
	t := time.NewTicker(grantRecheckInterval)
	return t.C, t.Stop
}

// writeGateRefusal writes the answer of a stream gate that does not allow the
// caller, and reports true. A refusal is 403. A gate that could not read a
// source of the decision is 503, so the client tries again. It writes nothing
// for grantAllowed.
func (s *Server) writeGateRefusal(w http.ResponseWriter, d grantDecision) bool {
	switch d {
	case grantAllowed:
		return false
	case grantUnknown:
		s.writeJSONError(w, http.StatusServiceUnavailable, "cannot check the grant now; try again")
	default:
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
	}
	return true
}

// watchGrant returns copies of w and r for an event stream. The context of
// the returned request ends when check answers grantRefused. check runs once
// on each tick of newGrantTicker, never once per event, and each call gets
// grantCheckTimeout. check must apply the gate of the route again.
//
// A grantUnknown answer keeps the stream open. The watch logs one Warn line
// until a check decides again.
//
// The returned writer drops each write after the context ends, so a frame
// that waits in a buffer at that moment is not sent. Only a write that is in
// progress completes. The returned writer is an http.Flusher when w is one.
// Call the returned function when the handler returns.
func (s *Server) watchGrant(w http.ResponseWriter, r *http.Request, route string, check func(context.Context) grantDecision) (http.ResponseWriter, *http.Request, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	logger := s.deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ticks, stopTicks := s.newGrantTicker()
	go func() {
		defer stopTicks()
		unknown := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticks:
				checkCtx, stop := context.WithTimeout(ctx, grantCheckTimeout)
				d := check(checkCtx)
				stop()
				if ctx.Err() != nil {
					return
				}
				switch d {
				case grantAllowed:
					unknown = false
				case grantUnknown:
					if !unknown {
						logger.Warn("cannot check the grant of an event stream; the stream stays open", "route", route)
					}
					unknown = true
				default:
					logger.Info("closing an event stream: the reader lost the grant", "route", route)
					cancel()
					return
				}
			}
		}
	}()
	return grantWriterFor(ctx, w), r.WithContext(ctx), cancel
}

// grantWriter drops each write after its context ends.
type grantWriter struct {
	http.ResponseWriter
	ctx context.Context
}

// Write writes p while the context is live. After the end of the context it
// writes nothing and answers the context error.
func (g *grantWriter) Write(p []byte) (int, error) {
	if err := g.ctx.Err(); err != nil {
		return 0, err
	}
	return g.ResponseWriter.Write(p)
}

// Unwrap answers the wrapped writer for http.ResponseController.
func (g *grantWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// grantFlushWriter is a grantWriter over an http.Flusher.
type grantFlushWriter struct {
	*grantWriter
}

// Flush flushes the wrapped writer while the context is live.
func (g grantFlushWriter) Flush() {
	if g.ctx.Err() != nil {
		return
	}
	g.ResponseWriter.(http.Flusher).Flush()
}

// grantWriterFor wraps w in a grantWriter. The result is an http.Flusher only
// when w is one, so the stream handler keeps its flusher check.
func grantWriterFor(ctx context.Context, w http.ResponseWriter) http.ResponseWriter {
	g := &grantWriter{ResponseWriter: w, ctx: ctx}
	if _, ok := w.(http.Flusher); ok {
		return grantFlushWriter{g}
	}
	return g
}

// controllerStreamDecision is the one gate of the controller stream scope:
// the controller events, the mite stream, the controller log, and the
// controller: ticket. It applies the controller read check to the labels of
// the controller on its own cluster.
//
// The check reads the labels only for a controllerSelector binding of the
// reader. A label read that fails makes that binding miss. When the check
// then refuses, the answer is grantUnknown, because the binding can match.
// An answer that no such controller exists is not a failed read: no selector
// can match it, so the refusal stands. A deleted binding causes no label read,
// so its refusal stands too.
func (s *Server) controllerStreamDecision(ctx context.Context, claims *auth.Claims, cluster, namespace, name string) grantDecision {
	if s.deps.Authorizer == nil {
		return grantRefused
	}
	target := s.deps.ControllerTarget(ctx, cluster, namespace, name)
	var readErr error
	if labelsOf := target.Labels; labelsOf != nil {
		target.Labels = func() (map[string]string, error) {
			labels, err := labelsOf()
			if err != nil && !labelReadAnswers(err) {
				readErr = err
			}
			return labels, err
		}
	}
	if s.deps.Authorizer.CanReadController(claims, target) {
		return grantAllowed
	}
	if readErr != nil {
		return grantUnknown
	}
	return grantRefused
}

// labelReadAnswers reports whether a failed label read is an answer about the
// controller: the local watch cache or the member operator holds no such
// controller. Any other error is a read that did not complete.
func labelReadAnswers(err error) bool {
	if k8serrors.IsNotFound(err) {
		return true
	}
	var be *BroodError
	return errors.As(err, &be) && be.Code == bus.CodeNotFound
}
