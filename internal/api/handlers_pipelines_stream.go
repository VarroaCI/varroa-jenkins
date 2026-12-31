package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/api/sse"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// runStreamTenant holds the read decision for one tenant of a run stream.
// The handler resolves it at subscribe, and again on each grant tick. fence
// is the run fence of the tenant for the caller's grants, and fenced reports
// whether one applies.
type runStreamTenant struct {
	folder  string
	grants  []rbac.TenantGrant
	granted bool
	fence   time.Time
	fenced  bool
}

// runStreamAccess holds the read decisions of one run stream, keyed by
// cluster/tenant. The fan-out calls allow on its own goroutine, and the stream
// loop calls store, so the map sits behind an atomic pointer.
type runStreamAccess struct {
	byKey atomic.Pointer[map[string]runStreamTenant]
}

// store replaces the read decisions.
func (a *runStreamAccess) store(byKey map[string]runStreamTenant) {
	a.byKey.Store(&byKey)
}

// allow reports whether the present read decisions admit n.
func (a *runStreamAccess) allow(n recordstore.RunNotification) bool {
	byKey := a.byKey.Load()
	if byKey == nil {
		return false
	}
	return allowRunNotification(*byKey, n)
}

// handleTenantRunStream streams live run notifications for one tenant. A
// pipelines ticket opens it, so the ticket's claims decide the visible
// tenants. It writes no frame at connect: the page refetches when the
// stream reports itself open.
func (s *Server) handleTenantRunStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	claims := auth.ClaimsFromContext(ctx)
	refs, keys, serr := s.tenantStreamRefs(ctx, claims, r.PathValue("tenant"))
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	if s.deps.RunFanout == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "SSE not available")
		return
	}
	s.serveRunStream(w, r, keys, claims, refs)
}

// tenantStreamRefs is the one gate of the pipelines:{tenant} stream scope.
// The ticket mint and GET /pipelines/{tenant}/stream call it, so the two
// answer the same. It answers the readable tenants of the tenant and their
// fan-out keys: 503 without a record store, the resolver error, or 404 when
// no key remains.
func (s *Server) tenantStreamRefs(ctx context.Context, claims *auth.Claims, tenant string) ([]TenantRef, []string, *ServiceError) {
	if s.deps.RecordStore == nil {
		return nil, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, tenant)
	if serr != nil {
		return nil, nil, serr
	}
	keys := runStreamKeys(refs)
	if len(keys) == 0 {
		return nil, nil, &ServiceError{Status: http.StatusNotFound, Message: "not found"}
	}
	return refs, keys, nil
}

// handleFleetRunStream streams the run notifications of every tenant the
// caller may read. The ticket scope pipelines-runs opens it. The keys are the
// readable scopes of the pipelines walk, and the filter applies the per-tenant
// job check to each notification.
func (s *Server) handleFleetRunStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	claims := auth.ClaimsFromContext(ctx)
	refs, keys, serr := s.fleetStreamRefs(ctx, claims)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	if s.deps.RunFanout == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "SSE not available")
		return
	}
	s.serveRunStream(w, r, keys, claims, refs)
}

// fleetStreamRefs is the one gate of the pipelines-runs stream scope. The
// ticket mint and GET /pipelines/runs/stream call it, so the two answer the
// same. It runs the readable-tenant walk and answers the readable tenants
// and their fan-out keys: 503 without a record store, the reader error, or
// 404 when no key remains.
func (s *Server) fleetStreamRefs(ctx context.Context, claims *auth.Claims) ([]TenantRef, []string, *ServiceError) {
	if s.deps.RecordStore == nil {
		return nil, nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	walk, err := s.readablePipelineTenants(ctx, claims)
	if serr := s.readerServiceError(err, "list pipelines tenants"); serr != nil {
		return nil, nil, serr
	}
	// A degraded walk holds the local rows alone. The member tenants it lacks
	// are undecided, so the mint answers 503 and does not count as a refusal.
	if serr := s.readerServiceError(walk.Degraded, "list pipelines tenants"); serr != nil {
		return nil, nil, serr
	}
	var refs []TenantRef
	for _, t := range walk.Items {
		refs = append(refs, t.Refs...)
	}
	keys := runStreamKeys(refs)
	if len(keys) == 0 {
		return nil, nil, &ServiceError{Status: http.StatusNotFound, Message: "not found"}
	}
	return refs, keys, nil
}

// serveRunStream writes the run notification frames of keys that the read
// decisions of refs admit, until the client leaves or the fan-out closes the
// channel. It resolves the decisions again on each tick of newGrantTicker,
// so a lost or narrowed grant stops the matching frames. runStreamTenants
// reads only the watch caches, so each tick decides and replaces the
// decisions. It pings every thirty seconds so a proxy keeps the connection
// open.
func (s *Server) serveRunStream(w http.ResponseWriter, r *http.Request, keys []string, claims *auth.Claims, refs []TenantRef) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeJSONError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	ctx := r.Context()
	access := &runStreamAccess{}
	access.store(s.runStreamTenants(claims, refs))
	ch := s.deps.RunFanout.Subscribe(keys, access.allow)
	defer s.deps.RunFanout.Unsubscribe(keys, ch)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	recheck, stopRecheck := s.newGrantTicker()
	defer stopRecheck()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		case <-recheck:
			access.store(s.runStreamTenants(claims, refs))
		case record, open := <-ch:
			if !open || ctx.Err() != nil {
				return
			}
			// A record buffered before a grant loss passed the filter earlier.
			// Test it again here, so the loss also stops the frames in the buffer.
			n, isRun := record.Data.(recordstore.RunNotification)
			if !isRun || !access.allow(n) {
				continue
			}
			writeRunNotificationFrame(w, flusher, record)
		}
	}
}

// runStreamKeys builds one fan-out key per resolvable tenant. Two refs
// that name the same cluster and tenant yield one key.
func runStreamKeys(refs []TenantRef) []string {
	keys := make([]string, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if ref.Cluster == "" || ref.Tenant == "" {
			continue
		}
		key := ref.Cluster + "/" + ref.Tenant
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

// runStreamTenants resolves the caller's grants once per tenant of refs. The
// stream resolves them at subscribe and again on each grant tick, never once
// per notification. The watch caches and the member clock answer every read,
// so the result has no failure case.
func (s *Server) runStreamTenants(claims *auth.Claims, refs []TenantRef) map[string]runStreamTenant {
	byKey := make(map[string]runStreamTenant, len(refs))
	for _, ref := range refs {
		if ref.Cluster == "" || ref.Tenant == "" {
			continue
		}
		key := ref.Cluster + "/" + ref.Tenant
		if _, dup := byKey[key]; dup {
			continue
		}
		grants, granted := s.deps.Authorizer.tenantGrants(claims, ref.Tenant, ref.Folder)
		entry := runStreamTenant{folder: ref.Folder, grants: grants, granted: granted}
		entry.fence, entry.fenced = s.deps.Authorizer.runFence(grants, ref.Tenant, "read")
		byKey[key] = entry
	}
	return byKey
}

// allowRunNotification is the job filter of a run stream. Each notification
// is tested against the grants of its own tenant in byKey. The filter calls
// grantsAllow, so no second copy of the job rule exists here. Every
// notification carries the run's job path, so the filter drops a
// notification whose job path is empty. A task notification names the calling
// run, so its tenant and its job decide, also when the task is of another
// tenant. The empty-job-path rule admits a
// whole-tenant request that opens the stream, and a notification is never
// such a request. Under a run fence of its tenant, a notification passes only
// when the UUIDv7 time of its run id is at or after the fence, so a late
// event of a deleted Tenant's run does not reach a reader of the new Tenant
// of that name.
func allowRunNotification(byKey map[string]runStreamTenant, n recordstore.RunNotification) bool {
	if n.JobPath == "" {
		return false
	}
	entry, found := byKey[n.Cluster+"/"+n.Tenant]
	if !found || !entry.granted {
		return false
	}
	if !grantsAllow(entry.grants, entry.folder, n.JobPath, "read") {
		return false
	}
	if !entry.fenced {
		return true
	}
	createdAt, ok := recordstore.RunIDCreatedAt(n.RunID)
	return ok && !createdAt.Before(entry.fence)
}

// writeRunNotificationFrame writes one SSE frame for one record. The event
// name is the notification's own kind: run, stage, lock, input, wait, or task.
func writeRunNotificationFrame(w http.ResponseWriter, flusher http.Flusher, record sse.Record) {
	payload, err := json.Marshal(record.Data)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", record.Event, payload)
	flusher.Flush()
}
