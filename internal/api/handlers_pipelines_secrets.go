package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

// tenantSecretsJSON is the answer of the secrets read. It holds no role, no path,
// no address of the engine, and no message of a condition or of an event.
type tenantSecretsJSON struct {
	// Engine is one of the bus.TenantEngine states.
	Engine      string                 `json:"engine"`
	Cluster     string                 `json:"cluster"`
	Credentials []tenantCredentialJSON `json:"credentials"`
}

type tenantCredentialJSON struct {
	ID             string             `json:"id"`
	Kind           string             `json:"kind"`
	Use            string             `json:"use"`
	ReferenceValid bool               `json:"referenceValid"`
	LastUse        *secretUseJSON     `json:"lastUse,omitempty"`
	LastRefusal    *secretRefusalJSON `json:"lastRefusal,omitempty"`
}

// secretUseJSON names one read. A read for a scan has no build number. A read of the
// operator, such as a forge call, has no job path and no build number.
type secretUseJSON struct {
	At          time.Time `json:"at"`
	JobPath     string    `json:"jobPath,omitempty"`
	BuildNumber int64     `json:"buildNumber,omitempty"`
	// RunID names the run of the build. It is absent when the store no longer holds
	// the run, and when the caller may not read it.
	RunID string `json:"runId,omitempty"`
}

type secretRefusalJSON struct {
	secretUseJSON
	Reason string `json:"reason"`
	Text   string `json:"text"`
}

// handleGetTenantSecrets serves GET /pipelines/{tenant}/secrets.
func (s *Server) handleGetTenantSecrets(w http.ResponseWriter, r *http.Request) {
	body, serr := s.TenantSecrets(r.Context(), auth.ClaimsFromContext(r.Context()), r.PathValue("tenant"), r.URL.Query().Get("job"))
	if serr != nil {
		s.writeServiceError(w, serr)
		return
	}
	s.writeJSON(w, http.StatusOK, body)
}

// TenantSecrets answers the engine credentials of a tenant, with the last use and
// the last refusal of each one. The HTTP handler and the MCP tool both call it, so
// they share one body and one authorization check. job limits the two events to one
// job and the jobs below it, and it needs the tenant read check for that path.
func (s *Server) TenantSecrets(ctx context.Context, claims *auth.Claims, tenant, job string) (any, *ServiceError) {
	if s.deps.RecordStore == nil {
		return nil, &ServiceError{Status: http.StatusServiceUnavailable, Message: "record store not configured"}
	}
	ref, serr := s.resolvePipelinesTenant(ctx, claims, tenant)
	if serr != nil {
		return nil, serr
	}
	jobPath := ""
	if job != "" {
		var ok bool
		if _, jobPath, ok = s.tenantForJob(claims, []TenantRef{ref}, tenant, job); !ok {
			return nil, &ServiceError{Status: http.StatusNotFound, Message: "job not found"}
		}
	}

	declared, serr := s.tenantDeclarations(ctx, ref)
	if serr != nil {
		return nil, serr
	}
	body := tenantSecretsJSON{
		Engine:      declared.Engine,
		Cluster:     cmp.Or(ref.Cluster, s.deps.ActivityLocalCluster()),
		Credentials: make([]tenantCredentialJSON, 0, len(declared.Declarations)),
	}
	names := make([]string, 0, len(declared.Declarations))
	for _, d := range declared.Declarations {
		names = append(names, d.ID)
	}
	var uses recordstore.SecretUses
	if len(names) > 0 {
		var err error
		uses, err = s.deps.RecordStore.ListSecretUses(ctx, recordstore.SecretUseQuery{
			Cluster: body.Cluster, Tenant: ref.Tenant, ItemPath: jobPath, Names: names,
			Scope: s.deps.Authorizer.SecretUseScope(claims),
		})
		if serr := s.readerServiceError(err, "read secret uses"); serr != nil {
			return nil, serr
		}
	}
	for _, d := range declared.Declarations {
		c := tenantCredentialJSON{ID: d.ID, Kind: d.Kind, Use: d.Use, ReferenceValid: d.ReferenceValid}
		if e := s.readableSecretEvent(claims, uses[d.ID].Read); e != nil {
			use := s.secretUse(claims, ref, e, uses[d.ID].ReadRun)
			c.LastUse = &use
		}
		if e := s.readableSecretEvent(claims, uses[d.ID].Refused); e != nil {
			reason, text := secretRefusalText(e)
			c.LastRefusal = &secretRefusalJSON{secretUseJSON: s.secretUse(claims, ref, e, uses[d.ID].RefusedRun), Reason: reason, Text: text}
		}
		body.Credentials = append(body.Credentials, c)
	}
	return body, nil
}

// tenantDeclarations returns the engine state and the declarations of ref. The BFF
// reads its own cluster from its cache and its store. The operator of a member
// cluster answers for that cluster, and its fault gives the state no_answer.
func (s *Server) tenantDeclarations(ctx context.Context, ref TenantRef) (bus.TenantSecretsResponse, *ServiceError) {
	notFound := &ServiceError{Status: http.StatusNotFound, Message: "tenant not found"}
	if !s.isLocalCluster(ref.Cluster) {
		if s.deps.ConfigBrood == nil {
			return bus.TenantSecretsResponse{Engine: bus.TenantEngineNoAnswer}, nil
		}
		out, err := s.deps.ConfigBrood.TenantSecrets(ctx, ref.Cluster, ref.TenantName)
		var brood *BroodError
		if errors.As(err, &brood) && brood.Code == bus.CodeNotFound {
			return bus.TenantSecretsResponse{}, notFound
		}
		if err != nil {
			s.deps.Logger.Error("read the secrets of a member tenant", "tenant", ref.TenantName, "cluster", ref.Cluster, "error", err)
			return bus.TenantSecretsResponse{Engine: bus.TenantEngineNoAnswer}, nil
		}
		return out, nil
	}

	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, s.deps.Store, ref.TenantName, "")
	if apierrors.IsNotFound(err) || (err == nil && tenant.Spec.Pipelines == nil) {
		return bus.TenantSecretsResponse{}, notFound
	}
	if err != nil {
		s.deps.Logger.Error("read tenant secrets", "tenant", ref.TenantName, "error", err)
		return bus.TenantSecretsResponse{}, &ServiceError{Status: http.StatusInternalServerError, Message: "read tenant secrets failed"}
	}
	var engines []*v1alpha1.SecretsEngine
	if s.deps.SecretsEngines != nil {
		engines = s.deps.SecretsEngines()
	}
	out := controller.TenantSecretsView(engines, tenant)
	if out.Engine == bus.TenantEngineOff {
		// The feature is on here, so a missing object is an engine that an
		// administrator must still set up. The state off is for a member.
		out.Engine = bus.TenantEngineNotReady
	}
	return out, nil
}

// readableSecretEvent returns e when the caller may read it in the activity feed.
func (s *Server) readableSecretEvent(claims *auth.Claims, e *activity.Event) *activity.Event {
	if e == nil || !s.deps.Authorizer.CanReadActivityEvent(claims, *e, s.deps.ActivityLocalCluster()) {
		return nil
	}
	return e
}

// secretUse returns the answer fields of e. The run read check decides runId,
// because a caller can read an event of a run that the run fence refuses.
func (s *Server) secretUse(claims *auth.Claims, ref TenantRef, e *activity.Event, run *recordstore.SecretRun) secretUseJSON {
	use := secretUseJSON{At: e.Timestamp, BuildNumber: e.BuildNumber}
	if e.ItemPath != ref.Tenant {
		use.JobPath = e.ItemPath
	}
	if run != nil && s.canReadRun(claims, e.Tenant, e.ItemPath, run.CreatedAt) {
		use.RunID = run.RunID
	}
	return use
}

// secretClaimRE finds the claim that the producers of a refusal write at the end of
// the message.
var secretClaimRE = regexp.MustCompile(`\(([a-z_]+)\)\.$`)

// secretRefusalText returns the reason of a refusal and its text. The text comes from
// the reason table, never from the message, which holds words of a script. HostRefused
// and an unknown reason have their text here: the event names no host, so the text of
// the table would give advice for one lookup.
func secretRefusalText(e *activity.Event) (reason, text string) {
	refusal := secrets.NewError(secrets.Reason(e.Reason))
	switch refusal.Reason {
	case secrets.ReasonLoginRefused:
		if m := secretClaimRE.FindStringSubmatch(e.Message); m != nil {
			refusal.Claim = secrets.KnownClaim(m[1])
		}
	case secrets.ReasonHostRefused:
		return e.Reason, "The credential " + e.SecretName + " is not for this host."
	}
	if text := refusal.Text(); text != "" {
		return e.Reason, text
	}
	return "Unknown", "The read failed for a cause that Varroa does not know."
}
