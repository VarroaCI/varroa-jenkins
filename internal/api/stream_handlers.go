package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// handleStreamTicket mints a short-lived, single-purpose SSE stream ticket bound to
// the authenticated caller and a requested stream scope. It sits behind AuthMiddleware,
// so the caller is already authenticated via header or cookie. The ticket lets an
// EventSource (which cannot set an Authorization header) open exactly one stream without
// putting a session token in the URL.
func (s *Server) handleStreamTicket(w http.ResponseWriter, r *http.Request) {
	if s.deps.TicketIssuer == nil {
		s.writeJSONError(w, http.StatusNotImplemented, "stream tickets not configured")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil {
		s.writeJSONError(w, http.StatusUnauthorized, "not authenticated")
		return
	}

	scope := r.URL.Query().Get("scope")
	if scope == "" {
		var body struct {
			Scope string `json:"scope"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		scope = body.Scope
	}
	if !validStreamScope(scope) {
		s.writeJSONError(w, http.StatusBadRequest, "invalid scope")
		return
	}

	// Mint-time per-scope authorization. Each scope calls the one gate of its
	// stream, so the mint refuses exactly the caller that the stream refuses.
	if s.deps.Authorizer == nil {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	switch {
	case scope == "brood":
		if !s.deps.Authorizer.CanReadGlobalActivity(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
	case scope == "activity":
		// No additional gate here: /activity/stream itself accepts any
		// authenticated caller and enforces visibility per-event via
		// CanReadActivityEvent. Narrowing the mint would block
		// namespace-scoped callers from a stream they are legitimately
		// allowed to open a (filtered) view of.
	case strings.HasPrefix(scope, "controller:"):
		parts := strings.Split(strings.TrimPrefix(scope, "controller:"), "/")
		// len==3 guaranteed by validStreamScope; parts = [cluster, ns, name].
		cluster, err := ResolveCluster(r.Context(), s.deps.Brood, parts[0])
		if err != nil {
			s.writeClusterRefusal(w, err)
			return
		}
		if s.writeGateRefusal(w, s.controllerStreamDecision(r.Context(), claims, cluster, parts[1], parts[2])) {
			return
		}
	case strings.HasPrefix(scope, "broodop:"):
		ns, _, _ := strings.Cut(strings.TrimPrefix(scope, "broodop:"), "/")
		// The gate of handleBroodStreamWithPoll: the operator namespace needs
		// an admin, and every namespace needs the namespace-level read.
		if !s.broodOpAccess(claims, ns, false) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
	case strings.HasPrefix(scope, "run:"):
		if !s.mintRunTicketAuthorized(w, r, claims, strings.TrimPrefix(scope, "run:")) {
			return
		}
	case scope == "pipelines-runs":
		if _, _, serr := s.fleetStreamRefs(r.Context(), claims); serr != nil {
			s.writeServiceError(w, serr)
			return
		}
	case strings.HasPrefix(scope, "pipelines:"):
		if _, _, serr := s.tenantStreamRefs(r.Context(), claims, strings.TrimPrefix(scope, "pipelines:")); serr != nil {
			s.writeServiceError(w, serr)
			return
		}
	case strings.HasPrefix(scope, "assistant:"):
		if _, _, ok := s.assistantStreamSession(w, r, claims, strings.TrimPrefix(scope, "assistant:")); !ok {
			return
		}
	}

	ticket, ttl, err := s.deps.TicketIssuer.Mint(claims, scope)
	if err != nil {
		s.deps.Logger.Error("mint stream ticket failed", "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "failed to mint ticket")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ticket":           ticket,
		"expiresInSeconds": ttl,
	})
}

// validStreamScope accepts the canonical stream scopes: "brood", "activity",
// "controller:{cluster}/{ns}/{name}", "broodop:{ns}/{name}", "run:{run_id}", or
// "pipelines:{tenant}". It mirrors sseScope in the auth middleware. Three-token form
// only for "controller:"; two-token form is rejected. "run:" and "pipelines:" each
// take exactly one token after the prefix.
func validStreamScope(scope string) bool {
	switch scope {
	case "brood", "activity", "pipelines-runs":
		return true
	}
	if rest, ok := strings.CutPrefix(scope, "controller:"); ok {
		parts := strings.Split(rest, "/")
		if len(parts) != 3 {
			return false // two-token form not recognized
		}
		return parts[0] != "" && parts[1] != "" && parts[2] != ""
	}
	if rest, ok := strings.CutPrefix(scope, "broodop:"); ok {
		ns, name, found := strings.Cut(rest, "/")
		return found && ns != "" && name != "" && !strings.Contains(name, "/")
	}
	if rest, ok := strings.CutPrefix(scope, "run:"); ok {
		return rest != "" && !strings.Contains(rest, "/")
	}
	if rest, ok := strings.CutPrefix(scope, "pipelines:"); ok {
		return rest != "" && !strings.Contains(rest, "/")
	}
	if rest, ok := strings.CutPrefix(scope, "assistant:"); ok {
		return rest != "" && !strings.Contains(rest, "/")
	}
	return false
}

// mintRunTicketAuthorized reads runID's record and applies the run read
// check before a "run:" ticket mints (run-log-viewer's sse-auth-transport
// delta): 503 when the record store is unavailable, 404 for an unknown
// run, 403 for a run whose tenant claims may not read. It reads no
// controller and no placement, so a run whose cell was deleted still
// mints a ticket for a permitted caller.
func (s *Server) mintRunTicketAuthorized(w http.ResponseWriter, r *http.Request, claims *auth.Claims, runID string) bool {
	if s.deps.RecordStore == nil {
		s.pipelinesUnavailable(w)
		return false
	}
	run, _, err := s.deps.RecordStore.GetRun(r.Context(), runID)
	if err != nil {
		if errors.Is(err, recordstore.ErrRunNotFound) {
			s.writeJSONError(w, http.StatusNotFound, "run not found")
			return false
		}
		if s.handleReaderError(w, err, "get run") {
			return false
		}
	}
	if !s.canReadRun(claims, run.Tenant, run.JobPath, run.CreatedAt) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}
