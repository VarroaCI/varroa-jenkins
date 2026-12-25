// Package api: the pipelines write paths (design D3, D3a): POST
// /pipelines/{tenant}/jobs/{job}/runs, POST /runs/{run}/cancel, POST
// /runs/{run}/rerun, and the two run input routes POST
// /runs/{run}/inputs/{input}/proceed and .../abort. The BFF mints or
// validates the run identity, then
// publishes one imperative command through the mite transport. It never
// claims the build-record ledger: the ledger row records the claiming
// cell's instance and its placement generation, and the BFF holds
// neither value.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// clientTokenMaxAge is design D3a's bound on a supplied clientToken's
// embedded time: the record store only holds partitions for a bounded
// window, so an older token would place a run where no partition
// exists.
const clientTokenMaxAge = 24 * time.Hour

// runActionResponse is the 202 response for a run request or a rerun
// (components/schemas.yaml#RunActionResponse).
type runActionResponse struct {
	RunID     string `json:"runId"`
	IntentKey string `json:"intentKey"`
	State     string `json:"state"`
}

// createRunRequest is POST /pipelines/{tenant}/jobs/{job}/runs' body
// (components/schemas.yaml#CreateRunRequest). Every field is optional.
type createRunRequest struct {
	ClientToken string            `json:"clientToken,omitempty"`
	Parameters  map[string]string `json:"parameters,omitempty"`
	Cluster     string            `json:"cluster,omitempty"`
}

// decodeJSONBody reads body into v. An empty body decodes as the zero
// value, since every field of createRunRequest is optional.
func decodeJSONBody(body io.Reader, v any) error {
	if body == nil {
		return nil
	}
	if err := json.NewDecoder(body).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// --- Task 4.1: tenant narrowing for a write ---

// selectWriteTenant implements design D3's step 1: narrow refs (already
// read-admitted by TenantResolver.Resolve) to the tenant that hosts
// jobPath, and return the folder-qualified job path to use from that
// point on. A jobPath that already starts with a candidate's folder is
// the long form. A jobPath that omits it is the short form: tenant names
// the tenant already, so the one candidate whose folder equals tenant
// hosts jobPath under that folder. One surviving tenant is used. Two or
// more break on an explicit cluster value; a remaining tie answers 409
// naming every candidate, and no surviving tenant answers 404 naming
// the expected shape. The first candidate is never taken silently.
func selectWriteTenant(refs []TenantRef, tenant, jobPath, cluster string) (TenantRef, string, *ServiceError) {
	survivors, path := matchingWriteTenants(refs, tenant, jobPath)
	if len(survivors) == 0 {
		return TenantRef{}, "", &ServiceError{
			Status:  http.StatusNotFound,
			Message: fmt.Sprintf("no tenant hosts job path %q; expected <tenant>/<job path below the tenant folder>", jobPath),
		}
	}
	if len(survivors) == 1 {
		return survivors[0], path, nil
	}
	if cluster != "" {
		var selectedRef TenantRef
		matches := 0
		for _, ref := range survivors {
			if ref.Cluster == cluster {
				selectedRef = ref
				matches++
			}
		}
		if matches == 1 {
			return selectedRef, path, nil
		}
	}
	names := make([]string, len(survivors))
	for i, ref := range survivors {
		names[i] = ref.Cluster + "/" + ref.Tenant
	}
	return TenantRef{}, "", &ServiceError{
		Status:  http.StatusConflict,
		Message: fmt.Sprintf("job path %q is ambiguous across tenants %s; name a cluster to select one", jobPath, strings.Join(names, ", ")),
	}
}

// matchingWriteTenants returns every ref of refs that hosts jobPath, and
// the folder-qualified job path that qualifyJobPath answers. A ref hosts
// the path when the path lies inside its folder. A folder that disagrees
// with tenant never takes the short form, as qualifyJobPath enforces.
func matchingWriteTenants(refs []TenantRef, tenant, jobPath string) ([]TenantRef, string) {
	path := qualifyJobPath(refs, tenant, jobPath)
	var hosts []TenantRef
	for _, ref := range refs {
		if withinFolder(ref.Folder, path) {
			hosts = append(hosts, ref)
		}
	}
	return hosts, path
}

// --- Task 4.2: the client-token validator (design D3a) ---

// parseClientToken validates a client-supplied run identifier: it must
// be a UUIDv7 whose embedded time is neither ahead of now nor more than
// clientTokenMaxAge behind it. It returns the token's normalized string
// form on success.
func parseClientToken(token string, now time.Time) (string, error) {
	id, err := uuid.Parse(token)
	if err != nil {
		return "", errors.New("clientToken is not a valid UUID")
	}
	if id.Version() != 7 {
		return "", errors.New("clientToken is not a UUIDv7")
	}
	ts := time.UnixMilli(uuidv7Millis(id)).UTC()
	if ts.After(now) {
		return "", errors.New("clientToken time is in the future")
	}
	if now.Sub(ts) > clientTokenMaxAge {
		return "", errors.New("clientToken is more than 24 hours old")
	}
	return id.String(), nil
}

// uuidv7Millis reads a UUIDv7's embedded 48-bit millisecond timestamp
// from its first six bytes. google/uuid's own Time() decodes the
// version-1 Gregorian layout, which a version-7 UUID does not carry.
func uuidv7Millis(id uuid.UUID) int64 {
	return int64(id[0])<<40 | int64(id[1])<<32 | int64(id[2])<<24 |
		int64(id[3])<<16 | int64(id[4])<<8 | int64(id[5])
}

// resolveManualRunID implements D3a's manual-run scheme: a supplied
// clientToken is validated and used as run_id; an absent one mints a
// fresh UUIDv7. The intent key is manual:<run_id> either way, so the
// key and the identifier are the same value for all time.
func resolveManualRunID(clientToken string) (runID, intentKey string, err error) {
	if clientToken == "" {
		id, mintErr := uuid.NewV7()
		if mintErr != nil {
			return "", "", mintErr
		}
		runID = id.String()
	} else {
		runID, err = parseClientToken(clientToken, time.Now())
		if err != nil {
			return "", "", err
		}
	}
	return runID, "manual:" + runID, nil
}

// --- Shared write-path helpers ---

// clusterImperativeSender is a mite transport that can address the mite
// of a controller on another cluster.
type clusterImperativeSender interface {
	SendImperativeToCluster(ctx context.Context, cluster, ns, name string, cmd *mitev1.ImperativeCommand) error
}

// publishImperative sends cmd to ref's controller through the mite
// transport (design D3's Transport.SendImperative), never on the
// ledger's claim subject: the BFF has no claim to make, per D3a. A ref on
// a member cluster goes to that cluster's mite subject: the local send
// always addresses the BFF's own cluster, so a member cell never receives
// it.
func (s *Server) publishImperative(ctx context.Context, ref TenantRef, cmd *mitev1.ImperativeCommand) error {
	if s.deps.MiteRegistry == nil {
		return errors.New("mite transport not configured")
	}
	if ref.Cluster == "" || (s.deps.Brood != nil && ref.Cluster == s.deps.Brood.LocalCluster()) {
		return s.deps.MiteRegistry.SendImperative(ctx, ref.Namespace, ref.Controller, cmd)
	}
	// A named cluster that the brood router does not call local, or any
	// named cluster when there is no router, takes the cluster-addressed
	// send. The local send would reach no member cell.
	sender, ok := s.deps.MiteRegistry.(clusterImperativeSender)
	if !ok {
		return fmt.Errorf("the mite transport cannot reach cluster %q", ref.Cluster)
	}
	return sender.SendImperativeToCluster(ctx, ref.Cluster, ref.Namespace, ref.Controller, cmd)
}

// publishStartCommand sends cmd through publishImperative, and then wakes
// the controller of ref through publishHostWake. A command that starts new
// work uses it: a run, a rerun, a replay, a restart, a branch scan, and a
// forge re-run. A hibernated host holds no mite stream, so no gateway takes
// the command until the host wakes. A cancel and an input answer act on
// work that runs already, so they use publishImperative alone.
func (s *Server) publishStartCommand(ctx context.Context, ref TenantRef, cmd *mitev1.ImperativeCommand) error {
	if err := s.publishImperative(ctx, ref, cmd); err != nil {
		return err
	}
	s.publishHostWake(ref)
	return nil
}

// publishHostWake publishes one wake for the controller of ref on
// wake.<cluster>.<namespace>.<controller>. Only the operator of that cluster
// subscribes there, also for a member cluster. The operator clears
// status.hibernated, and it does nothing for a controller that is not
// hibernated, so the BFF reads no phase first. The publish is at most once.
// A failure is logged and does not fail the request, because the command is
// in the stream already. A ref with no cluster names the local cluster.
func (s *Server) publishHostWake(ref TenantRef) {
	if s.deps.BusConn == nil {
		return
	}
	cluster := ref.Cluster
	if cluster == "" && s.deps.Brood != nil {
		cluster = s.deps.Brood.LocalCluster()
	}
	if cluster == "" || ref.Namespace == "" || ref.Controller == "" {
		s.deps.Logger.Warn("host wake not published, the host name is incomplete",
			"cluster", cluster, "namespace", ref.Namespace, "controller", ref.Controller)
		return
	}
	subject := bus.WakeSubject(cluster, ref.Namespace, ref.Controller)
	if err := s.deps.BusConn.Publish(subject, nil); err != nil {
		s.deps.Logger.Warn("host wake publish failed", "subject", subject, "error", err)
	}
}

// homeRef answers the tenant reference of the member that holds jobPath's
// home slot. A job homed on slot 1 therefore reaches slot 1's holder, and
// not slot 0's, which the TenantRef alone names.
//
// The resolution never guesses. A trigger published to a member that is
// not the job's home answers the permanent NOT_HOME, and the plugin then
// cancels a build this API already reported accepted. A failed read and
// an unbound home slot therefore both answer a retryable 503, and the
// caller repeats the request.
//
// A tenant that holds no placement row keeps the caller's own reference.
// That is a controller with no cell role, which holds one Jenkins and no
// member list. A pipelines Tenant with no cell names no controller, so it
// answers 409 and no command goes out.
func (s *Server) homeRef(ctx context.Context, ref TenantRef, jobPath string) (TenantRef, *ServiceError) {
	if s.deps.RecordStore == nil || ref.Tenant == "" {
		return ref, nil
	}
	home, err := s.deps.RecordStore.JobHome(ctx, ref.Cluster, ref.Tenant, jobPath)
	if err != nil {
		s.deps.Logger.Error("resolve the job home member",
			"tenant", ref.Tenant, "job_path", jobPath, "error", err)
		return TenantRef{}, &ServiceError{
			Status:  http.StatusServiceUnavailable,
			Message: "resolve the job home member failed",
		}
	}
	if !home.Placed {
		if ref.Folder != "" && ref.Controller == "" {
			return TenantRef{}, &ServiceError{
				Status:  http.StatusConflict,
				Message: fmt.Sprintf("tenant %q has no cell yet", ref.TenantName),
			}
		}
		return ref, nil
	}
	if home.Cell == "" {
		return TenantRef{}, &ServiceError{
			Status:  http.StatusServiceUnavailable,
			Message: "the home slot of job " + jobPath + " holds no cell yet",
		}
	}
	out := ref
	out.Namespace = home.Namespace
	out.Controller = home.Cell
	return out, nil
}

// runForWrite reads runID and authorizes it with the tenant write check
// on the run's own TenantRef (pipelines-api's authorization table:
// cancel, rerun, and the two input routes authorize by tenant and job
// path, not by the run read check). It reports a *ServiceError instead
// of writing a response, so the MCP tools and the HTTP handlers share
// one lookup. An unknown run answers 404. A run the caller may not
// write answers 403, and no command is published. A run that the run
// fence refuses (Authorizer.runWriteFenced) answers 404, as the run read
// answers for it.
func (s *Server) runForWrite(ctx context.Context, claims *auth.Claims, runID string) (recordstore.Run, TenantRef, *ServiceError) {
	if s.deps.TenantResolver == nil {
		return recordstore.Run{}, TenantRef{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	run, _, err := s.deps.RecordStore.GetRun(ctx, runID)
	if err != nil {
		if errors.Is(err, recordstore.ErrRunNotFound) {
			return recordstore.Run{}, TenantRef{}, &ServiceError{Status: http.StatusNotFound, Message: "run not found"}
		}
		if errors.Is(err, recordstore.ErrUnavailable) {
			return recordstore.Run{}, TenantRef{}, recordStoreUnreachable()
		}
		if errors.Is(err, recordstore.ErrSchemaTooOld) {
			return recordstore.Run{}, TenantRef{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
		}
		s.deps.Logger.Error("get run", "error", err)
		return recordstore.Run{}, TenantRef{}, &ServiceError{Status: http.StatusInternalServerError, Message: "get run failed"}
	}
	ref, err := s.deps.TenantResolver.ResolveRun(ctx, claims, run)
	if err != nil {
		s.deps.Logger.Error("resolve run tenant", "error", err)
		return recordstore.Run{}, TenantRef{}, &ServiceError{Status: http.StatusInternalServerError, Message: "resolve run tenant failed"}
	}
	if !s.canWritePipeline(claims, ref, run.JobPath) {
		return recordstore.Run{}, TenantRef{}, &ServiceError{Status: http.StatusForbidden, Message: "forbidden"}
	}
	if s.deps.Authorizer.runWriteFenced(claims, RunTenantRow{Tenant: run.Tenant, JobPath: run.JobPath, CreatedAt: run.CreatedAt}) {
		return recordstore.Run{}, TenantRef{}, &ServiceError{Status: http.StatusNotFound, Message: "run not found"}
	}
	return run, ref, nil
}

// resolveRunForWrite is the HTTP wrapper over runForWrite. It writes the
// service error and reports whether the caller continues.
func (s *Server) resolveRunForWrite(w http.ResponseWriter, r *http.Request, claims *auth.Claims, runID string) (recordstore.Run, TenantRef, bool) {
	run, ref, serr := s.runForWrite(r.Context(), claims, runID)
	if serr != nil {
		s.writeServiceError(w, serr)
		return recordstore.Run{}, TenantRef{}, false
	}
	return run, ref, true
}

// --- Task 4.3: POST /pipelines/{tenant}/jobs/{job}/runs ---

// createRun implements design D3's write path: resolve the tenant to one
// write-admitted tenant, mint or validate the run identity, and publish
// one TRIGGER_BUILD command. It is shared by handleCreateRun and the
// run_pipeline MCP tool, which supplies an empty clientToken (design
// D3a: an MCP call carries no client token, so the BFF mints a fresh
// run identifier every time). target carries the request event that the
// route and the tool publish.
func (s *Server) createRun(ctx context.Context, claims *auth.Claims, tenant, jobPath, clientToken, cluster string, parameters map[string]string) (runID, intentKey string, target RequestTarget, serr *ServiceError) {
	if s.deps.RecordStore == nil {
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, tenant)
	if serr != nil {
		return "", "", RequestTarget{}, serr
	}
	ref, jobPath, serr := selectWriteTenant(refs, tenant, jobPath, cluster)
	if serr != nil {
		return "", "", RequestTarget{}, serr
	}
	if !s.canWritePipeline(claims, ref, jobPath) {
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusForbidden, Message: "forbidden"}
	}

	runID, intentKey, verr := resolveManualRunID(clientToken)
	if verr != nil {
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusBadRequest, Message: verr.Error()}
	}
	definitions, serr := s.startParameterDefinitions(ctx, claims, ref, jobPath, parameters)
	if serr != nil {
		return "", "", RequestTarget{}, serr
	}

	cmd := &mitev1.ImperativeCommand{
		CommandId: "trigger-build-" + runID,
		Type:      mitev1.CommandTypeTriggerBuild,
		TriggerBuild: &mitev1.TriggerBuildPayload{
			RunId:                runID,
			IntentKey:            intentKey,
			JobPath:              jobPath,
			Parameters:           parameters,
			ParameterDefinitions: definitions,
			Actor:                ActorFrom(claims),
		},
	}
	home, homeErr := s.homeRef(ctx, ref, jobPath)
	if homeErr != nil {
		return "", "", RequestTarget{}, homeErr
	}
	if err := s.publishStartCommand(ctx, home, cmd); err != nil {
		s.deps.Logger.Error("publish trigger build", "error", err)
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusInternalServerError, Message: "publish trigger build failed"}
	}

	return runID, intentKey, requestTarget(home, ref, jobPath, activity.RunRequestedType,
		fmt.Sprintf("Pipeline run requested for %s (run %s)", jobPath, runID)), nil
}

func (s *Server) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	if s.deps.RecordStore == nil {
		s.pipelinesUnavailable(w)
		return
	}
	ctx := r.Context()
	claims := auth.ClaimsFromContext(ctx)
	tenant := r.PathValue("tenant")
	jobPath := r.PathValue("job")

	var req createRunRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	runID, intentKey, target, serr := s.createRun(ctx, claims, tenant, jobPath, req.ClientToken, req.Cluster, req.Parameters)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.notifyRequestActivity(claims, target)

	s.writeJSON(w, http.StatusAccepted, runActionResponse{RunID: runID, IntentKey: intentKey, State: "requested"})
}

// --- Task 4.5: POST /runs/{run}/cancel and POST /runs/{run}/rerun ---

// cancelRun reads the run, authorizes it with the tenant write check on
// the run's own TenantRef, and publishes one CANCEL_BUILD command to the
// run's own cell. It answers a ServiceError instead of writing a
// response, so the MCP tool and the HTTP handler share one path.
//
// It refuses no run status. The plugin stops only a building run or a
// queue item that carries the run identifier, and the gateway records a
// refused cancel on the run. A run with no build number sends zero, and
// the plugin then searches the queue and the running builds by run
// identifier. A removed queue item makes the gateway end the run record at
// once. It answers the run's own cluster, tenant, and job path, so an
// audit event names the run's own cluster and tenant.
func (s *Server) cancelRun(ctx context.Context, claims *auth.Claims, runID string) (RequestTarget, *ServiceError) {
	if s.deps.RecordStore == nil {
		return RequestTarget{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	run, ref, serr := s.runForWrite(ctx, claims, runID)
	if serr != nil {
		return RequestTarget{}, serr
	}

	var buildNumber int64
	if run.BuildNumber != nil {
		buildNumber = *run.BuildNumber
	}
	cmd := &mitev1.ImperativeCommand{
		CommandId: "cancel-build-" + run.RunID,
		Type:      mitev1.CommandTypeCancelBuild,
		CancelBuild: &mitev1.CancelBuildPayload{
			RunId:       run.RunID,
			JobPath:     run.JobPath,
			BuildNumber: buildNumber,
			Actor:       ActorFrom(claims),
		},
	}
	if err := s.publishImperative(ctx, ref, cmd); err != nil {
		s.deps.Logger.Error("publish cancel build", "error", err)
		return RequestTarget{}, &ServiceError{Status: http.StatusInternalServerError, Message: "publish cancel build failed"}
	}
	return requestTarget(ref, ref, run.JobPath, activity.RunCancelRequestedType,
		fmt.Sprintf("Cancel of run %s requested", run.RunID)), nil
}

// handleCancelRun answers POST /runs/{run}/cancel. The route takes no
// body, so the handler decodes none.
func (s *Server) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	if s.deps.RecordStore == nil {
		s.pipelinesUnavailable(w)
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	target, serr := s.cancelRun(r.Context(), claims, r.PathValue("run"))
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.notifyRequestActivity(claims, target)
	s.writeJSON(w, http.StatusAccepted, map[string]string{"state": "requested"})
}

// runParams unmarshals a run's stored params column into the map shape
// the trigger command carries. A run with no recorded params, or an
// unparseable column, yields a nil map.
func runParams(raw json.RawMessage) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var params map[string]string
	if json.Unmarshal(raw, &params) != nil {
		return nil
	}
	return params
}

func (s *Server) handleRerunRun(w http.ResponseWriter, r *http.Request) {
	if s.deps.RecordStore == nil {
		s.pipelinesUnavailable(w)
		return
	}
	ctx := r.Context()
	claims := auth.ClaimsFromContext(ctx)
	sourceRun, ref, ok := s.resolveRunForWrite(w, r, claims, r.PathValue("run"))
	if !ok {
		return
	}

	intentKey := "retry:" + sourceRun.RunID
	intent, found, err := s.deps.RecordStore.GetIntentByKey(ctx, sourceRun.Cluster, sourceRun.Tenant, intentKey)
	if s.handleReaderError(w, err, "get intent") {
		return
	}
	if found {
		// A retry already exists for this source run: read only, publish
		// nothing, and answer with the existing identifier (D3a's rerun
		// scheme, task 4.5).
		s.writeJSON(w, http.StatusAccepted, runActionResponse{RunID: intent.RunID, IntentKey: intentKey, State: "requested"})
		return
	}
	// The command carries the stored parameters, so a masked value would
	// become the real value of the new build.
	if reason := recordstore.RerunRefusal(sourceRun.Params); reason != "" {
		s.writeJSONError(w, http.StatusConflict, "run does not rerun: "+reason)
		return
	}

	id, mintErr := uuid.NewV7()
	if mintErr != nil {
		s.deps.Logger.Error("mint rerun run id", "error", mintErr)
		s.writeJSONError(w, http.StatusInternalServerError, "mint run id failed")
		return
	}
	runID := id.String()
	params := runParams(sourceRun.Params)
	definitions, serr := s.startParameterDefinitions(ctx, claims, ref, sourceRun.JobPath, params)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}

	cmd := &mitev1.ImperativeCommand{
		CommandId: "trigger-build-" + runID,
		Type:      mitev1.CommandTypeTriggerBuild,
		TriggerBuild: &mitev1.TriggerBuildPayload{
			RunId:                runID,
			IntentKey:            intentKey,
			JobPath:              sourceRun.JobPath,
			Parameters:           params,
			ParameterDefinitions: definitions,
			Actor:                ActorFrom(claims),
		},
	}
	home, homeErr := s.homeRef(ctx, ref, sourceRun.JobPath)
	if homeErr != nil {
		s.writeServiceError(w, homeErr)
		return
	}
	if err := s.publishStartCommand(ctx, home, cmd); err != nil {
		s.deps.Logger.Error("publish rerun", "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "publish trigger build failed")
		return
	}
	s.notifyRequestActivity(claims, requestTarget(home, ref, sourceRun.JobPath, activity.RunRequestedType,
		fmt.Sprintf("Rerun of run %s requested for %s (run %s)", sourceRun.RunID, sourceRun.JobPath, runID)))
	s.writeJSON(w, http.StatusAccepted, runActionResponse{RunID: runID, IntentKey: intentKey, State: "requested"})
}

// --- POST /runs/{run}/replay ---

// replayRunRequest is POST /runs/{run}/replay's body.
type replayRunRequest struct {
	Script string `json:"script"`
}

// replayRunMaxBodyBytes bounds the replay body the handler decodes. A
// JSON string can escape each byte of a script into six, so the bound
// sits above runScriptMaxScriptBytes, and the script bound itself answers
// 413.
const replayRunMaxBodyBytes = 8 * runScriptMaxScriptBytes

// replayRun validates the run, mints the new identity, and publishes one
// REPLAY_BUILD command. It answers a ServiceError instead of writing a
// response, so the MCP tool and the HTTP handler share one path.
//
// The key is replay:<source run>:<new run>, and the new run identifier is
// a fresh UUIDv7, never a counter: the maintenance round deletes stored
// intents, so a count would fall and repeat a key. Two replays of one
// run are therefore two builds, and the write reads no intent.
//
// The command goes to the member that holds the job's home slot, never to
// the source run's own member. A replay is a fresh build of the job, and
// a trigger on a member that is not the job's home answers NOT_HOME. It
// answers the home member's cluster and the run's tenant and job path, so
// an audit event names the cluster the command went to and the tenant.
func (s *Server) replayRun(ctx context.Context, claims *auth.Claims, runID, script string) (newRunID, intentKey string, target RequestTarget, serr *ServiceError) {
	if s.deps.RecordStore == nil || s.deps.BlobStore == nil {
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	sourceRun, ref, serr := s.runForWrite(ctx, claims, runID)
	if serr != nil {
		return "", "", RequestTarget{}, serr
	}
	if strings.TrimSpace(script) == "" {
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusBadRequest, Message: "script is required"}
	}
	if len(script) > runScriptMaxScriptBytes {
		return "", "", RequestTarget{}, &ServiceError{
			Status:  http.StatusRequestEntityTooLarge,
			Message: fmt.Sprintf("script exceeds %d bytes", runScriptMaxScriptBytes),
		}
	}
	source, err := s.runScriptSource(ctx, sourceRun)
	if err != nil {
		s.deps.Logger.Error("read run script", "runId", sourceRun.RunID, "error", err)
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusInternalServerError, Message: "read run script failed"}
	}
	if !source.Replayable {
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusConflict, Message: "run does not replay: " + source.Reason}
	}

	id, mintErr := uuid.NewV7()
	if mintErr != nil {
		s.deps.Logger.Error("mint replay run id", "error", mintErr)
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusInternalServerError, Message: "mint run id failed"}
	}
	newRunID = id.String()
	intentKey = "replay:" + sourceRun.RunID + ":" + newRunID

	params := runParams(sourceRun.Params)
	definitions, serr := s.startParameterDefinitions(ctx, claims, ref, sourceRun.JobPath, params)
	if serr != nil {
		return "", "", RequestTarget{}, serr
	}

	home, homeErr := s.homeRef(ctx, ref, sourceRun.JobPath)
	if homeErr != nil {
		return "", "", RequestTarget{}, homeErr
	}
	cmd := &mitev1.ImperativeCommand{
		CommandId: "replay-build-" + newRunID,
		Type:      mitev1.CommandTypeReplayBuild,
		ReplayBuild: &mitev1.ReplayBuildPayload{
			RunId:                newRunID,
			IntentKey:            intentKey,
			JobPath:              sourceRun.JobPath,
			SourceRunId:          sourceRun.RunID,
			Script:               script,
			ActingUser:           actingUserFrom(claims),
			Parameters:           params,
			ParameterDefinitions: definitions,
		},
	}
	if err := s.publishStartCommand(ctx, home, cmd); err != nil {
		s.deps.Logger.Error("publish replay", "runId", sourceRun.RunID, "error", err)
		return "", "", RequestTarget{}, &ServiceError{Status: http.StatusInternalServerError, Message: "publish replay build failed"}
	}
	return newRunID, intentKey, requestTarget(home, ref, sourceRun.JobPath, activity.RunReplayRequestedType,
		fmt.Sprintf("Replay of run %s requested (run %s)", sourceRun.RunID, newRunID)), nil
}

// handleReplayRun answers POST /runs/{run}/replay: it decodes the body
// and publishes one REPLAY_BUILD command. It answers 202 with the new run
// identifier and reports no outcome.
func (s *Server) handleReplayRun(w http.ResponseWriter, r *http.Request) {
	if s.deps.RecordStore == nil || s.deps.BlobStore == nil {
		s.pipelinesUnavailable(w)
		return
	}
	var req replayRunRequest
	if err := decodeJSONBody(http.MaxBytesReader(w, r.Body, replayRunMaxBodyBytes), &req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	runID, intentKey, target, serr := s.replayRun(r.Context(), claims, r.PathValue("run"), req.Script)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.notifyRequestActivity(claims, target)
	s.writeJSON(w, http.StatusAccepted, runActionResponse{RunID: runID, IntentKey: intentKey, State: "requested"})
}

// --- Scan a multibranch job: POST /pipelines/{tenant}/jobs/{job}/scan ---

// scanMultibranchRequest is the optional body of the scan route. An empty
// body names no cluster, and the tenant's one write-admitted tenant answers.
type scanMultibranchRequest struct {
	Cluster string `json:"cluster,omitempty"`
}

// scanRequestedResponse answers the scan route with the scan identifier
// the inventory row carries as lastScan.scanId.
type scanRequestedResponse struct {
	ScanID string `json:"scanId"`
	State  string `json:"state"`
}

// scanMultibranch publishes one SCAN_MULTIBRANCH command for a multibranch
// job. It resolves the tenant to one write-admitted tenant, runs the tenant
// write check, and mints a fresh UUIDv7 scan identifier. The command goes
// to the member that holds the job's home slot, so the scan runs where the
// job's builds run. It answers the cluster the command reached, the tenant,
// and the folder-qualified job path, so the caller's activity audit names
// them.
//
// The route refuses a job that cannot be scanned before it publishes. The
// plugin records the outcome of an accepted scan, and the branch inventory
// carries it.
func (s *Server) scanMultibranch(ctx context.Context, claims *auth.Claims, tenant, jobPath, cluster string) (scanID string, target RequestTarget, serr *ServiceError) {
	if s.deps.RecordStore == nil {
		return "", RequestTarget{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	refs, serr := s.resolveTenantTenants(ctx, claims, tenant)
	if serr != nil {
		return "", RequestTarget{}, serr
	}
	ref, jobPath, serr := selectWriteTenant(refs, tenant, jobPath, cluster)
	if serr != nil {
		return "", RequestTarget{}, serr
	}
	if !s.canWritePipeline(claims, ref, jobPath) {
		return "", RequestTarget{}, &ServiceError{Status: http.StatusForbidden, Message: "forbidden"}
	}
	if serr := s.scanTargetError(ctx, ref, jobPath); serr != nil {
		return "", RequestTarget{}, serr
	}

	id, mintErr := uuid.NewV7()
	if mintErr != nil {
		s.deps.Logger.Error("mint scan id", "error", mintErr)
		return "", RequestTarget{}, &ServiceError{Status: http.StatusInternalServerError, Message: "mint scan id failed"}
	}
	scanID = id.String()

	home, homeErr := s.homeRef(ctx, ref, jobPath)
	if homeErr != nil {
		return "", RequestTarget{}, homeErr
	}
	cmd := &mitev1.ImperativeCommand{
		CommandId: "scan-multibranch-" + scanID,
		Type:      mitev1.CommandTypeScanMultibranch,
		ScanMultibranch: &mitev1.ScanMultibranchPayload{
			ScanId:     scanID,
			JobPath:    jobPath,
			ActingUser: actingUserFrom(claims),
		},
	}
	if err := s.publishStartCommand(ctx, home, cmd); err != nil {
		s.deps.Logger.Error("publish scan multibranch", "job_path", jobPath, "error", err)
		return "", RequestTarget{}, &ServiceError{Status: http.StatusInternalServerError, Message: "publish scan multibranch failed"}
	}
	return scanID, requestTarget(home, ref, jobPath, activity.BranchScanRequestedType,
		fmt.Sprintf("Scan of %s requested (scan %s)", jobPath, scanID)), nil
}

// scanTargetError answers the refusal for a job a scan cannot run on, or nil
// when the scan may run. A job declared as a pipeline cannot be scanned. A
// declared multibranch or organization folder can. So can a job the inventory
// reports as a project. Any other job is refused only when the inventory is
// complete, because an incomplete inventory cannot prove the job absent.
func (s *Server) scanTargetError(ctx context.Context, ref TenantRef, jobPath string) *ServiceError {
	notScannable := &ServiceError{
		Status:  http.StatusConflict,
		Message: jobPath + " is not a multibranch project or an organization folder",
	}
	declaredKind := ""
	for _, dj := range s.catalogDeclaredJobPaths(ctx, ref) {
		if dj.Path == jobPath {
			declaredKind = dj.Kind
			break
		}
	}
	switch declaredKind {
	case "pipeline":
		return notScannable
	case "multibranch", "organizationFolder":
		return nil
	}
	inv := s.readJobInventory(ctx, ref)
	if _, ok := inv.Projects[jobPath]; ok {
		return nil
	}
	if inv.ProjectsKnown {
		return notScannable
	}
	return nil
}

// handleScanMultibranch answers POST /pipelines/{tenant}/jobs/{job}/scan. It
// answers 202 with the scan identifier and the state "requested".
func (s *Server) handleScanMultibranch(w http.ResponseWriter, r *http.Request) {
	if s.deps.RecordStore == nil {
		s.pipelinesUnavailable(w)
		return
	}
	var req scanMultibranchRequest
	if err := decodeJSONBody(http.MaxBytesReader(w, r.Body, replayRunMaxBodyBytes), &req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	scanID, target, serr := s.scanMultibranch(r.Context(), claims, r.PathValue("tenant"), r.PathValue("job"), req.Cluster)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.notifyRequestActivity(claims, target)
	s.writeJSON(w, http.StatusAccepted, scanRequestedResponse{ScanID: scanID, State: "requested"})
}

// --- The two run input routes ---

// proceedRunInputRequest is the proceed route's body: one optional
// parameters object of string values, keyed by parameter name.
type proceedRunInputRequest struct {
	Parameters map[string]string `json:"parameters,omitempty"`
}

// actingUserFrom builds the acting-user value an input command carries,
// beside ActorFrom. A nil claims answers nil, because no caller acts.
// The groups travel with the name, because the plugin rebuilds the
// submitter from them.
func actingUserFrom(claims *auth.Claims) *mitev1.ActingUser {
	if claims == nil {
		return nil
	}
	return &mitev1.ActingUser{
		Name:   ActorFrom(claims),
		Email:  claims.Email,
		Groups: claims.Groups,
	}
}

// answerRunInput resolves the run, authorizes it, builds one imperative
// command, and publishes it. commandType selects PROCEED_INPUT or
// ABORT_INPUT; parameters is nil for an abort, which carries none. The
// command goes to the run's own TenantRef: the run row already names the
// cell the build runs on, so an input answers the build in place. The
// tenant write check runs before the command is built. An empty inputID
// answers 400. A run whose record holds no build number answers 404,
// because an input exists only on a running build. It answers the run's
// own cluster, tenant, and job path, so an audit event names them.
func (s *Server) answerRunInput(ctx context.Context, claims *auth.Claims, runID, inputID string, commandType mitev1.CommandType, parameters map[string]string) (RequestTarget, *ServiceError) {
	if s.deps.RecordStore == nil {
		return RequestTarget{}, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	if inputID == "" {
		return RequestTarget{}, &ServiceError{Status: http.StatusBadRequest, Message: "input id is required"}
	}
	run, ref, serr := s.runForWrite(ctx, claims, runID)
	if serr != nil {
		return RequestTarget{}, serr
	}
	if run.BuildNumber == nil {
		return RequestTarget{}, &ServiceError{Status: http.StatusNotFound, Message: "run holds no build number"}
	}

	acting := actingUserFrom(claims)
	cmd := &mitev1.ImperativeCommand{}
	if commandType == mitev1.CommandTypeAbortInput {
		cmd.CommandId = "abort-input-" + run.RunID + "-" + inputID
		cmd.Type = mitev1.CommandTypeAbortInput
		cmd.AbortInput = &mitev1.AbortInputPayload{
			RunId:       run.RunID,
			JobPath:     run.JobPath,
			BuildNumber: *run.BuildNumber,
			InputId:     inputID,
			ActingUser:  acting,
		}
	} else {
		cmd.CommandId = "proceed-input-" + run.RunID + "-" + inputID
		cmd.Type = mitev1.CommandTypeProceedInput
		cmd.ProceedInput = &mitev1.ProceedInputPayload{
			RunId:       run.RunID,
			JobPath:     run.JobPath,
			BuildNumber: *run.BuildNumber,
			InputId:     inputID,
			Parameters:  parameters,
			ActingUser:  acting,
		}
	}
	if err := s.publishImperative(ctx, ref, cmd); err != nil {
		s.deps.Logger.Error("publish run input", "run", run.RunID, "input", inputID, "error", err)
		return RequestTarget{}, &ServiceError{Status: http.StatusInternalServerError, Message: "publish run input failed"}
	}
	eventType, verb := activity.RunInputProceededType, "proceed"
	if commandType == mitev1.CommandTypeAbortInput {
		eventType, verb = activity.RunInputAbortedType, "abort"
	}
	return requestTarget(ref, ref, run.JobPath, eventType,
		fmt.Sprintf("Run %s input %s %s requested", run.RunID, inputID, verb)), nil
}

// handleProceedRunInput answers POST /runs/{run}/inputs/{input}/proceed:
// it decodes the body and publishes one PROCEED_INPUT command.
func (s *Server) handleProceedRunInput(w http.ResponseWriter, r *http.Request) {
	if s.deps.RecordStore == nil {
		s.pipelinesUnavailable(w)
		return
	}
	var req proceedRunInputRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	target, serr := s.answerRunInput(r.Context(), claims, r.PathValue("run"), r.PathValue("input"), mitev1.CommandTypeProceedInput, req.Parameters)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.notifyRequestActivity(claims, target)
	s.writeJSON(w, http.StatusAccepted, map[string]string{"state": "requested"})
}

// handleAbortRunInput answers POST /runs/{run}/inputs/{input}/abort. The
// route takes no body, so the handler decodes none.
func (s *Server) handleAbortRunInput(w http.ResponseWriter, r *http.Request) {
	if s.deps.RecordStore == nil {
		s.pipelinesUnavailable(w)
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	target, serr := s.answerRunInput(r.Context(), claims, r.PathValue("run"), r.PathValue("input"), mitev1.CommandTypeAbortInput, nil)
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.notifyRequestActivity(claims, target)
	s.writeJSON(w, http.StatusAccepted, map[string]string{"state": "requested"})
}
