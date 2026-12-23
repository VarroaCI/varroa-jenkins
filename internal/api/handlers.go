package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/api/logbuffer"
	"github.com/varroaci/varroa-jenkins/internal/api/sse"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/identity"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/observability"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
	"github.com/varroaci/varroa-jenkins/internal/preflight"
	"github.com/varroaci/varroa-jenkins/internal/rbac"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
	"github.com/varroaci/varroa-jenkins/internal/secretredact"
)

// Server holds handler methods for the BFF API.
type Server struct {
	deps *Dependencies

	// taskWebhooks bounds the accepted webhook requests of each agent task.
	taskWebhooks taskWebhookLimiter

	// runLogTailReg is the run log stream's live-tail lease registry
	// (design D5, log-live-tail): one per process, shared across every
	// request, so many viewers of one run share one lease. Nil when
	// deps.BusConn is nil.
	runLogTailReg *runTailRegistry

	// runnerDoorServiceURL overrides the cell Jenkins Service URL builder
	// the agent WebSocket door uses for the agent-secret fetch, the
	// agent.jar stream, and the websocket proxy target (design D7/D8). Nil
	// means BuildJenkinsServiceURL, the production formula; a test
	// substitutes an httptest server's URL.
	runnerDoorServiceURL func(*v1alpha1.Controller) string

	// rerunSpawn runs the work of one accepted re-run event. Nil means a
	// goroutine. A test substitutes a function that runs the work inline.
	rerunSpawn func(func())

	// commentRefusals bounds the activity events of refused comments.
	commentRefusals commentRefusals

	// podLogRetry is the wait before the controller log stream reads a container log again.
	// Zero means podLogRetryDefault. A test sets a short wait.
	podLogRetry time.Duration

	// grantTicker answers the ticks of each grant check loop of an open event
	// stream and a function that stops them. Nil means a ticker of
	// grantRecheckInterval. A test sends each tick by hand.
	grantTicker func() (<-chan time.Time, func())
}

// NewServer creates a new API server with the given dependencies.
func NewServer(deps *Dependencies) *Server {
	s := &Server{deps: deps}
	if deps != nil && deps.BusConn != nil {
		s.runLogTailReg = newRunTailRegistry(deps.BusConn)
	}
	return s
}

// notifyActivity publishes a user-action activity event through the bus
// Publisher, the single write path for user actions. Every reader — REST
// and MCP alike — reads the published row back through deps.Backfill.
func (s *Server) notifyActivity(e activity.Event) {
	if s.deps.ActivityPublisher != nil {
		s.deps.ActivityPublisher.Publish(e)
	}
}

// meResponse is the JSON shape for GET /api/v1/me.
type meResponse struct {
	PreferredUsername string           `json:"preferredUsername,omitempty"`
	Subject           string           `json:"subject"`
	Email             string           `json:"email"`
	Name              string           `json:"name"`
	Groups            []string         `json:"groups"`
	DisplayName       string           `json:"displayName,omitempty"`
	Preferences       *userPreferences `json:"preferences,omitempty"`
	AuthMode          string           `json:"authMode"`
	LastLogin         *time.Time       `json:"lastLogin,omitempty"`
	SignedInAt        *time.Time       `json:"signedInAt,omitempty"`
}

type userPreferences struct {
	Theme          string `json:"theme,omitempty"`
	Accent         string `json:"accent,omitempty"`
	DefaultLanding string `json:"defaultLanding,omitempty"`
}

// HandleMe returns the current user from JWT claims, enriched with User CRD data.
func (s *Server) HandleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil {
		cookie, err := r.Cookie("varroa_token")
		if err != nil || cookie.Value == "" {
			s.writeJSONError(w, http.StatusUnauthorized, "not authenticated")
			return
		}
		if s.deps.Auth != nil {
			parsed, err := s.deps.Auth.Verify(r.Context(), cookie.Value)
			if err != nil {
				s.writeJSONError(w, http.StatusUnauthorized, "invalid token")
				return
			}
			claims = parsed
		}
	}

	if claims == nil {
		s.writeJSONError(w, http.StatusUnauthorized, "not authenticated")
		return
	}

	resp := meResponse{
		Subject:           claims.Subject,
		PreferredUsername: claims.PreferredUsername,
		Email:             claims.Email,
		Name:              claims.Name,
		Groups:            claims.Groups,
	}

	// Report the session source: the provider mode, or "local" for a local
	// account beside OIDC. Default to oidc when no provider is configured
	// (e.g. dev/noop mode).
	resp.AuthMode = "oidc"
	if s.deps.Auth != nil {
		resp.AuthMode = string(s.deps.Auth.Mode())
	}
	if auth.IsLocalSession(claims) {
		resp.AuthMode = string(auth.AuthModeLocal)
	}
	if !claims.IssuedAt.IsZero() {
		t := claims.IssuedAt.UTC()
		resp.SignedInAt = &t
	}

	// Enrich with User CRD if it exists. Look up by subject-derived name
	// rather than email so local users (named by username) are found.
	if s.deps.OperatorNamespace != "" {
		ctx := r.Context()
		userName := identity.UserResourceName(claims,
			auth.AuthMode(s.deps.IdentityConfig.Mode))
		if userName != "" {
			user, err := crdstore.Get[v1alpha1.User](ctx, s.deps.Store, userName, s.deps.OperatorNamespace)
			if err == nil && user != nil {
				resp.DisplayName = user.Spec.DisplayName
				if user.Status.Preferences != nil {
					resp.Preferences = &userPreferences{
						Theme:          user.Status.Preferences.Theme,
						Accent:         user.Status.Preferences.Accent,
						DefaultLanding: user.Status.Preferences.DefaultLanding,
					}
				}
				if user.Status.LastLogin != nil {
					t := user.Status.LastLogin.Time
					resp.LastLogin = &t
				}
			}
		}
	}

	s.writeJSON(w, http.StatusOK, resp)
}

// HandleLogout clears the session cookie, sets the interactive-login marker,
// and returns JSON redirect (no Location header). In OIDC mode, reads the ID
// token before clearing for provider end-session when available.
func (s *Server) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Read the current ID token before clearing the cookie (for provider
	// logout). A local session token never goes to the identity provider.
	idToken := ""
	if cookie, err := r.Cookie("varroa_token"); err == nil {
		idToken = cookie.Value
	}
	localSession := auth.IsLocalSession(auth.ClaimsFromContext(r.Context()))
	if localSession {
		idToken = ""
	}

	// Emit logout event when an authenticated user logs out.
	if claims := auth.ClaimsFromContext(r.Context()); ActorFrom(claims) != "" {
		s.notifyActivity(activity.Event{
			Type:    "logout",
			Source:  "user",
			Actor:   ActorFrom(claims),
			Message: ActorFrom(claims) + " logged out",
		})
	}

	cookieDomain := ""
	if s.deps.Auth != nil {
		cookieDomain = s.deps.Auth.CookieDomain()
	}

	s.setCookie(w, &http.Cookie{
		Name:   "varroa_token",
		Value:  "",
		Domain: cookieDomain,
		Path:   "/",
		MaxAge: -1,
	})
	s.setCookie(w, &http.Cookie{
		Name:     AssistantKeyCookie,
		Value:    "",
		Domain:   cookieDomain,
		Path:     "/api/v1",
		MaxAge:   -1,
		SameSite: http.SameSiteStrictMode,
	})

	// Determine redirect destination.
	redirectTo := "/login"
	if s.deps.Auth != nil && (s.deps.Auth.Mode() == auth.AuthModeLocal || s.deps.Auth.Mode() == auth.AuthModeLDAP) {
		redirectTo = "/"
	}

	// In OIDC mode, set interactive marker and attempt provider end-session.
	if s.deps.Auth != nil && s.deps.Auth.Mode() == auth.AuthModeOIDC {
		// Set interactive-login marker cookie (consumed by /api/v1/auth/login).
		s.setCookie(w, &http.Cookie{
			Name:   interactiveCookieName,
			Value:  "1",
			Path:   "/api/v1/auth",
			MaxAge: stateCookieMaxAge,
		})

		// Build provider end-session URL when supported.
		if validator, ok := s.validator(); ok && validator.EndSessionEndpoint() != "" && idToken != "" {
			u, err := url.Parse(validator.EndSessionEndpoint())
			if err == nil {
				q := u.Query()
				q.Set("id_token_hint", idToken)
				postLogoutURI := s.deps.DashboardURL + "/login"
				q.Set("post_logout_redirect_uri", postLogoutURI)
				u.RawQuery = q.Encode()
				redirectTo = u.String()
				// The redirect URL carries id_token_hint, so the log names the endpoint only.
				s.deps.Logger.Debug("provider end-session redirect", "endpoint", validator.EndSessionEndpoint())
			}
		}
	}

	s.writeJSON(w, http.StatusOK, map[string]string{"redirect": redirectTo})
}

// controllerResponse is the JSON shape for a controller in the list.
type controllerResponse struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Cluster   string `json:"cluster"`
	Phase     string `json:"phase"`
	Endpoint  string `json:"endpoint"`
	// Headless mirrors v1alpha1.IsHeadless. A headless controller's Endpoint
	// is always the empty string, whatever Status.Endpoint carries.
	Headless bool `json:"headless"`
	// Version is the desired Jenkins version (from spec.version); the list row
	// pairs it with the actual running JenkinsVersion to surface upgrade drift.
	Version string `json:"version,omitempty"`
	// MiteStatus fields, only set when connected.
	MiteConnected  bool   `json:"miteConnected"`
	MiteVersion    string `json:"miteVersion,omitempty"`
	JenkinsVersion string `json:"jenkinsVersion,omitempty"`
	JenkinsHealth  string `json:"jenkinsHealth,omitempty"`
	// Bundle reference (field from the CRD spec). Nil means the controller names
	// no bundle; see EffectiveBundle for what it is actually running. This field
	// stays the raw spec value because the UI writes it back — populating it with
	// the resolved value would materialize an explicit ref on the next PATCH.
	ComposedBundleRef *v1alpha1.ComposedBundleRef `json:"composedBundleRef,omitempty"`
	// EffectiveBundle is the bundle the controller is actually using, resolved.
	// Read-only.
	EffectiveBundle *effectiveBundleJSON `json:"effectiveBundle,omitempty"`
	// RoutingMode is the normalized routing mode: "subdomain" or "path".
	RoutingMode string `json:"routingMode"`
	// AppliedBundleHash is the last delivered bundle hash (for fan-out view).
	AppliedBundleHash string `json:"appliedBundleHash,omitempty"`
	// RolloutWave from the reconciliation policy (for fan-out grouping).
	RolloutWave int `json:"rolloutWave,omitempty"`
	// Attention is the single "why is this controller unhealthy" projection,
	// carried on the summary so fleet views flag a wedged controller without
	// fetching every detail. Nil when nothing needs attention.
	Attention *AttentionJSON `json:"attention,omitempty"`
	// LastSeen is the mite's last heartbeat, RFC3339 UTC. Empty means no mite
	// has ever reported: the dashboard reads staleness off the listing, so
	// omitting it here renders every row as never seen.
	LastSeen string `json:"lastSeen,omitempty"`
	// Kind mirrors v1alpha1.IsCell: "cell" or "stateful". It is always
	// present, so a client never reads the kind from an absent field.
	Kind string `json:"kind"`
	// CellPool is the varroa.dev/cell-pool label.
	CellPool string `json:"cellPool,omitempty"`
	// TenantCount is the length of Status.Cell.Tenants, never of
	// AppliedTenants: the placement pass writes the first list, and the
	// second one lags behind it.
	//
	// TenantCount, MaxTenants, and Warm are pointers because a zero count
	// and a false warm flag are real states. An omitempty value type cannot
	// tell such a state from an absent field.
	TenantCount *int32 `json:"tenantCount,omitempty"`
	// MaxTenants is the cap resolveCellCap resolves, the same helper the
	// cell usage read calls.
	MaxTenants *int32 `json:"maxTenants,omitempty"`
	// Warm is Status.Cell.Warm.
	Warm *bool `json:"warm,omitempty"`
	// CreatedAt is metadata.creationTimestamp, RFC3339 UTC. It is present
	// for every controller, not only for a cell.
	CreatedAt string `json:"createdAt"`
	// UnreadySince is Status.Cell.UnreadySince, RFC3339 UTC.
	UnreadySince string `json:"unreadySince,omitempty"`
}

// fillCellSummary stamps the cell fields of a controllers-list row. Kind
// and CreatedAt are always present. The other five stay absent for a
// controller with no cell role, which carries no pool, no tenant, and no
// cell readiness clock.
func (s *Server) fillCellSummary(cr *v1alpha1.Controller, cluster string, row *controllerResponse, caps *cellCapResolver) {
	row.Kind = controllerKind(cr)
	if cr == nil {
		return
	}
	if !cr.CreationTimestamp.IsZero() {
		row.CreatedAt = cr.CreationTimestamp.UTC().Format(time.RFC3339)
	}
	if !v1alpha1.IsCell(cr) {
		return
	}
	row.CellPool = cr.Labels[cells.LabelCellPool]
	tenants := cellPlacedTenants(cr)
	row.TenantCount = &tenants
	cap32 := caps.resolve(cluster, cr)
	row.MaxTenants = &cap32
	warm := false
	if cr.Status.Cell != nil {
		warm = cr.Status.Cell.Warm
		if cr.Status.Cell.UnreadySince != nil {
			row.UnreadySince = cr.Status.Cell.UnreadySince.UTC().Format(time.RFC3339)
		}
	}
	row.Warm = &warm
}

// controllerKind names a controller's role on the wire.
func controllerKind(cr *v1alpha1.Controller) string {
	if v1alpha1.IsCell(cr) {
		return "cell"
	}
	return "stateful"
}

// ControllerConditionJSON is one status condition of a controller. The time
// is RFC 3339 UTC and is omitted while it is zero.
type ControllerConditionJSON struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
}

// buildConditionsJSON projects the status conditions of a controller.
func buildConditionsJSON(conds []v1alpha1.ControllerCondition) []ControllerConditionJSON {
	if len(conds) == 0 {
		return nil
	}
	out := make([]ControllerConditionJSON, 0, len(conds))
	for _, c := range conds {
		j := ControllerConditionJSON{
			Type:    string(c.Type),
			Status:  string(c.Status),
			Reason:  c.Reason,
			Message: c.Message,
		}
		if !c.LastTransitionTime.IsZero() {
			j.LastTransitionTime = c.LastTransitionTime.UTC().Format(time.RFC3339)
		}
		out = append(out, j)
	}
	return out
}

// logTailParam reads the optional tail query parameter of a logs request. The
// value must be an integer from 1 to 500. It answers 400 otherwise and returns
// false. Without the parameter it returns def.
func (s *Server) logTailParam(w http.ResponseWriter, r *http.Request, def int64) (int64, bool) {
	raw := r.URL.Query().Get("tail")
	if raw == "" {
		return def, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 || n > 500 {
		s.writeJSONError(w, http.StatusBadRequest, "tail must be an integer from 1 to 500")
		return 0, false
	}
	return n, true
}

// controllerDetailResponse is the JSON shape for a single controller.
type controllerDetailResponse struct {
	// Spec is the controller's full spec, projected verbatim so the UI spec
	// editor can render and diff it. Additive — the flattened fields below
	// remain for the consumers that predate the editor.
	Spec      v1alpha1.ControllerSpec `json:"spec"`
	Name      string                  `json:"name"`
	Namespace string                  `json:"namespace"`
	Cluster   string                  `json:"cluster"`
	Phase     string                  `json:"phase"`
	Endpoint  string                  `json:"endpoint"`
	// Headless mirrors v1alpha1.IsHeadless. A headless controller's Endpoint
	// is always the empty string, whatever Status.Endpoint carries.
	Headless bool   `json:"headless"`
	Version  string `json:"version"`
	// MiteStatus fields.
	// PowerState reflects spec.powerState (Running or Stopped).
	PowerState string `json:"powerState,omitempty"`
	// Hibernated reflects status.hibernated: true when the controller is parked.
	Hibernated bool `json:"hibernated,omitempty"`
	// HibernatedAt is the RFC 3339 timestamp of the last hibernation (status.hibernatedAt).
	HibernatedAt   string `json:"hibernatedAt,omitempty"`
	MiteConnected  bool   `json:"miteConnected"`
	MiteVersion    string `json:"miteVersion,omitempty"`
	JenkinsVersion string `json:"jenkinsVersion,omitempty"`
	JenkinsHealth  string `json:"jenkinsHealth,omitempty"`
	LastSeen       string `json:"lastSeen,omitempty"`
	CertExpiry     string `json:"certExpiry,omitempty"`
	// Hashes.
	DesiredStateHash string `json:"desiredStateHash,omitempty"`
	ConfigHash       string `json:"configHash,omitempty"`
	RBACHash         string `json:"rbacHash,omitempty"`
	// Reconciliation policy and pending restart.
	ReconciliationPolicy *ReconciliationPolicyJSON `json:"reconciliationPolicy,omitempty"`
	PendingRestart       *PendingRestartJSON       `json:"pendingRestart,omitempty"`
	// Plugin-roll field.
	PendingPluginRoll    *PendingPluginRollJSON `json:"pendingPluginRoll,omitempty"`
	PendingItemDeletions []PendingDeletionJSON  `json:"pendingItemDeletions,omitempty"`
	// Conditions carries every status condition, so the detail view can list
	// the problem conditions and the full set.
	Conditions       []ControllerConditionJSON `json:"conditions,omitempty"`
	FirstConnectedAt string                    `json:"firstConnectedAt,omitempty"`
	LastReconciledAt string                    `json:"lastReconciledAt,omitempty"`
	// Apply result and history.
	LastApplyResult *ApplyResultJSON  `json:"lastApplyResult,omitempty"`
	ApplyHistory    []ApplyResultJSON `json:"applyHistory,omitempty"`
	// Bundle reference (field from the CRD spec). See the note on
	// controllerSummary.ComposedBundleRef: this is the raw spec value because the
	// UI writes it back.
	ComposedBundleRef *v1alpha1.ComposedBundleRef `json:"composedBundleRef,omitempty"`
	// EffectiveBundle is the bundle the controller is actually using, resolved.
	// Read-only.
	EffectiveBundle *effectiveBundleJSON `json:"effectiveBundle,omitempty"`
	// Resource override knobs (from the CRD spec) so the UI overlay editor can
	// pre-populate when editing a controller that already has overrides.
	PodOverrides    *v1alpha1.PodOverrides    `json:"podOverrides,omitempty"`
	Probes          *v1alpha1.ProbesSpec      `json:"probes,omitempty"`
	ResourceOverlay *v1alpha1.ResourceOverlay `json:"resourceOverlay,omitempty"`
	// Observability is the normalized observability model (nil when not available).
	Observability *controllerObservabilityJSON `json:"observability,omitempty"`
	// RoutingMode is the normalized routing mode: "subdomain" or "path".
	RoutingMode string `json:"routingMode"`
	// LiveDrift is the controller's live-drift status (C9).
	LiveDrift *LiveDriftJSON `json:"liveDrift,omitempty"`
	// Rollout is the controller's rollout gate status (C10).
	Rollout *RolloutJSON `json:"rollout,omitempty"`
	// AppliedBundleHash is the ComposedBundle.ResolvedHash last delivered to this controller.
	AppliedBundleHash string `json:"appliedBundleHash,omitempty"`
	// VersionStatus projects the version-roll (A) and upgrade-guard (B) conditions
	// into a read-only surface for the UI; nil when neither condition is present.
	VersionStatus *VersionStatusJSON `json:"versionStatus,omitempty"`
	// MiteImageStatus projects the actually-running mite image and whether it
	// is stale vs. the operator-desired image; nil when never observed.
	MiteImageStatus *MiteImageStatusJSON `json:"miteImageStatus,omitempty"`
	// ProvisioningStep projects the ProvisioningStep condition: the credited
	// provisioning step that runs now. Nil when no such step runs.
	ProvisioningStep *ProvisioningStepJSON `json:"provisioningStep,omitempty"`
	// ReconcileBlocked projects whether the controller's reconcile loop is
	// currently blocked by an unresolved error (C3). Always present (never nil),
	// so it is a required field with no omitempty — matches the OpenAPI contract.
	ReconcileBlocked *ReconcileBlockedJSON `json:"reconcileBlocked"`
	// Attention is the same projection the list summary carries. Nil when
	// nothing needs attention.
	Attention *AttentionJSON `json:"attention,omitempty"`
	// PluginConflict projects ConditionPluginConflict (C4) — an existing,
	// general-purpose plugin-pin-vs-lock check surfaced here, not a new
	// detection mechanism. Nil when the condition has never been recorded.
	PluginConflict *PluginConflictJSON `json:"pluginConflict,omitempty"`
	// PluginInventory is the bounded plugin inventory summary from
	// Controller.status.pluginInventory. Nil when never classified.
	PluginInventory *PluginInventorySummaryJSON `json:"pluginInventory,omitempty"`
	// UnappliedRemovals names requested spec removals (explicit nulls) that did
	// not take effect because another field manager still owns the field. Only
	// present on the update response, and only when at least one removal was
	// blocked — an empty or absent array leaves the ordinary success path
	// unchanged.
	UnappliedRemovals []bus.UnappliedRemoval `json:"unappliedRemovals,omitempty"`
	// Kind mirrors v1alpha1.IsCell: "cell" or "stateful". Always present.
	Kind string `json:"kind"`
	// Cell projects Status.Cell. Nil for a controller with no cell role.
	Cell *CellStatusJSON `json:"cell,omitempty"`
}

// CellStatusJSON projects Controller.status.cell for the detail DTO.
//
// It declares twelve keys, and neither a rehydration nor a pendingTenants key.
// The rehydration list and the placement claim list stay inside the
// operator, so no projection and no user-interface surface may carry them.
type CellStatusJSON struct {
	Tenants                  []string                   `json:"tenants,omitempty"`
	Warm                     bool                       `json:"warm,omitempty"`
	Evacuate                 bool                       `json:"evacuate,omitempty"`
	UnreadySince             string                     `json:"unreadySince,omitempty"`
	RolledAt                 string                     `json:"rolledAt,omitempty"`
	AppliedTenants           []string                   `json:"appliedTenants,omitempty"`
	TenantWarnings           []CellTenantWarningJSON    `json:"tenantWarnings,omitempty"`
	Instance                 string                     `json:"instance,omitempty"`
	PreviousInstance         string                     `json:"previousInstance,omitempty"`
	PreviousInstanceLastSeen string                     `json:"previousInstanceLastSeen,omitempty"`
	PendingSignatures        []CellPendingSignatureJSON `json:"pendingSignatures,omitempty"`
	PendingSignaturesTotal   int32                      `json:"pendingSignaturesTotal,omitempty"`
}

// CellPendingSignatureJSON is one script signature the sandbox refused in a
// cell and no operator approved yet.
type CellPendingSignatureJSON struct {
	Signature  string                       `json:"signature"`
	Dangerous  bool                         `json:"dangerous,omitempty"`
	Requesters []CellSignatureRequesterJSON `json:"requesters,omitempty"`
}

// CellSignatureRequesterJSON names one tenant job that requested a refused
// script signature.
type CellSignatureRequesterJSON struct {
	Tenant      string `json:"tenant,omitempty"`
	JobPath     string `json:"jobPath"`
	BuildNumber int64  `json:"buildNumber,omitempty"`
	RunID       string `json:"runId,omitempty"`
}

// CellTenantWarningJSON is one non-blocking finding about a tenant on a cell.
type CellTenantWarningJSON struct {
	Tenant  string `json:"tenant"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// buildCellStatusJSON projects cr.Status.Cell. It returns nil for a
// controller with no cell role and for a cell whose status is still empty.
func buildCellStatusJSON(cr *v1alpha1.Controller) *CellStatusJSON {
	if !v1alpha1.IsCell(cr) || cr.Status.Cell == nil {
		return nil
	}
	sc := cr.Status.Cell
	out := &CellStatusJSON{
		Tenants:          sc.Tenants,
		Warm:             sc.Warm,
		Evacuate:         sc.Evacuate,
		AppliedTenants:   sc.AppliedTenants,
		Instance:         sc.Instance,
		PreviousInstance: sc.PreviousInstance,
	}
	if sc.UnreadySince != nil {
		out.UnreadySince = sc.UnreadySince.UTC().Format(time.RFC3339)
	}
	if sc.RolledAt != nil {
		out.RolledAt = sc.RolledAt.UTC().Format(time.RFC3339)
	}
	if sc.PreviousInstanceLastSeen != nil {
		out.PreviousInstanceLastSeen = sc.PreviousInstanceLastSeen.UTC().Format(time.RFC3339)
	}
	for _, w := range sc.TenantWarnings {
		out.TenantWarnings = append(out.TenantWarnings, CellTenantWarningJSON{
			Tenant:  w.Tenant,
			Reason:  w.Reason,
			Message: w.Message,
		})
	}
	for _, p := range sc.PendingSignatures {
		sig := CellPendingSignatureJSON{Signature: p.Signature, Dangerous: p.Dangerous}
		for _, r := range p.Requesters {
			sig.Requesters = append(sig.Requesters, CellSignatureRequesterJSON{
				Tenant:      r.Tenant,
				JobPath:     r.JobPath,
				BuildNumber: r.BuildNumber,
				RunID:       r.RunID,
			})
		}
		out.PendingSignatures = append(out.PendingSignatures, sig)
	}
	out.PendingSignaturesTotal = sc.PendingSignaturesTotal
	return out
}

// VersionStatusJSON is a read-only projection of the two version-related
// controller conditions (written by changes A and B) for the detail DTO.
type VersionStatusJSON struct {
	RollPending    *bool  `json:"rollPending,omitempty"`
	RollReason     string `json:"rollReason,omitempty"`
	RollMessage    string `json:"rollMessage,omitempty"`
	UpgradeBlocked *bool  `json:"upgradeBlocked,omitempty"`
	BlockedReason  string `json:"blockedReason,omitempty"`
	BlockedMessage string `json:"blockedMessage,omitempty"`
}

// buildVersionStatus projects the two version-related conditions (written by
// changes A and B) into the detail DTO. Returns nil when neither is present, so
// the field is omitted for pre-A/B controllers. It reads existing condition
// types only and introduces no new ones.
func buildVersionStatus(conds []v1alpha1.ControllerCondition) *VersionStatusJSON {
	var vs *VersionStatusJSON
	ensure := func() *VersionStatusJSON {
		if vs == nil {
			vs = &VersionStatusJSON{}
		}
		return vs
	}
	for i := range conds {
		c := conds[i]
		isTrue := c.Status == metav1.ConditionTrue
		switch c.Type {
		case v1alpha1.ConditionVersionRollPending:
			v := ensure()
			b := isTrue
			v.RollPending = &b
			v.RollReason = c.Reason
			v.RollMessage = c.Message
		case v1alpha1.ConditionVersionUpgradeBlocked:
			v := ensure()
			b := isTrue
			v.UpgradeBlocked = &b
			v.BlockedReason = c.Reason
			v.BlockedMessage = c.Message
		}
	}
	return vs
}

// MiteImageStatusJSON is a read-only projection of the mite image staleness
// condition (written by the detect-stale-mite-images change) for the detail
// DTO. Not modeled as a generic conditions array — the Controller detail DTO
// does not pass one through.
type MiteImageStatusJSON struct {
	Image *string `json:"image,omitempty"`
	Stale *bool   `json:"stale,omitempty"`
}

// ProvisioningStepJSON is a read-only projection of the ProvisioningStep
// condition. Step names the credited step: imagePull or pluginDownload.
type ProvisioningStepJSON struct {
	Step    string `json:"step"`
	Message string `json:"message"`
}

// buildProvisioningStep projects the ProvisioningStep condition. Returns nil
// unless the condition is True and its reason names a known step.
func buildProvisioningStep(conds []v1alpha1.ControllerCondition) *ProvisioningStepJSON {
	for i := range conds {
		if conds[i].Type != v1alpha1.ConditionProvisioningStep || conds[i].Status != metav1.ConditionTrue {
			continue
		}
		var step string
		switch conds[i].Reason {
		case v1alpha1.ReasonImagePullInProgress:
			step = "imagePull"
		case v1alpha1.ReasonPluginDownloadInProgress:
			step = "pluginDownload"
		default:
			return nil
		}
		return &ProvisioningStepJSON{Step: step, Message: conds[i].Message}
	}
	return nil
}

// buildMiteImageStatus projects cr.Status.MiteStatus.Image and the
// MiteImageStale condition into the detail DTO. Returns nil when the mite
// image has never been observed, so the field is omitted entirely (not
// present with empty/zero values) for a controller that has never had a Pod
// or StatefulSet resolve an image.
func buildMiteImageStatus(ms *v1alpha1.MiteStatus, conds []v1alpha1.ControllerCondition) *MiteImageStatusJSON {
	if ms == nil || ms.Image == "" {
		return nil
	}
	out := &MiteImageStatusJSON{Image: &ms.Image}
	for i := range conds {
		if conds[i].Type == v1alpha1.ConditionMiteImageStale {
			stale := conds[i].Status == metav1.ConditionTrue
			out.Stale = &stale
			break
		}
	}
	return out
}

// buildReconcileBlockedJSON projects the ConditionReconcileBlocked condition
// and LastReconcileError/LastReconcileErrorAt fields into the detail DTO.
// Always returns a non-nil *ReconcileBlockedJSON — the object itself is
// always present on the response, only its inner reason/message/since are
// conditional on blocked.
func buildReconcileBlockedJSON(cr *v1alpha1.Controller) *ReconcileBlockedJSON {
	for _, c := range cr.Status.Conditions {
		if c.Type == v1alpha1.ConditionReconcileBlocked {
			if c.Status == metav1.ConditionTrue {
				result := &ReconcileBlockedJSON{Blocked: true, Reason: c.Reason, Message: c.Message}
				if cr.Status.LastReconcileErrorAt != nil {
					s := cr.Status.LastReconcileErrorAt.Format(time.RFC3339)
					result.Since = &s
				}
				return result
			}
			return &ReconcileBlockedJSON{Blocked: false}
		}
	}
	return &ReconcileBlockedJSON{Blocked: false}
}

// PluginConflictJSON is a read-only projection of ConditionPluginConflict.
type PluginConflictJSON struct {
	Active  *bool  `json:"active,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// buildPluginConflict projects ConditionPluginConflict into the detail DTO.
// Returns nil if the condition has never been recorded on the controller.
func buildPluginConflict(conds []v1alpha1.ControllerCondition) *PluginConflictJSON {
	for i := range conds {
		if conds[i].Type == v1alpha1.ConditionPluginConflict {
			active := conds[i].Status == metav1.ConditionTrue
			return &PluginConflictJSON{
				Active:  &active,
				Reason:  conds[i].Reason,
				Message: conds[i].Message,
			}
		}
	}
	return nil
}

// PluginInventorySummaryJSON is the bounded plugin inventory summary projected
// from Controller.status.pluginInventory into the detail DTO.
type PluginInventorySummaryJSON struct {
	Hash                 string                      `json:"hash"`
	CollectedAt          string                      `json:"collectedAt,omitempty"`
	ObservedAt           string                      `json:"observedAt,omitempty"`
	Source               string                      `json:"source"`
	Stale                bool                        `json:"stale"`
	Degraded             bool                        `json:"degraded"`
	BootstrapApproximate bool                        `json:"bootstrapApproximate"`
	OptionalEdgesDropped bool                        `json:"optionalEdgesDropped"`
	Truncated            bool                        `json:"truncated"`
	Total                int                         `json:"total"`
	Counts               map[string]int              `json:"counts,omitempty"`
	Drift                []PluginInventoryDriftJSON  `json:"drift,omitempty"`
	VersionDrift         []PluginInventoryDriftJSON  `json:"versionDrift,omitempty"`
	DriftTruncated       bool                        `json:"driftTruncated"`
	PendingCollect       *PluginInventoryPendingJSON `json:"pendingCollect"`
}

// PluginInventoryDriftJSON is one row of a drift or version-drift list.
type PluginInventoryDriftJSON struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Class   string `json:"class,omitempty"`
	Verdict string `json:"verdict,omitempty"`
	Message string `json:"message,omitempty"`
}

// PluginInventoryPendingJSON is the pending-collect status projected to the DTO.
type PluginInventoryPendingJSON struct {
	CommandID string `json:"commandId"`
	IssuedAt  string `json:"issuedAt"`
}

// buildPluginInventorySummary projects Controller.status.pluginInventory
// into the detail DTO. Returns nil when never classified.
func buildPluginInventorySummary(pi *v1alpha1.PluginInventoryStatus) *PluginInventorySummaryJSON {
	if pi == nil {
		return nil
	}
	s := &PluginInventorySummaryJSON{
		Hash:                 pi.Hash,
		Source:               pi.Source,
		Stale:                pi.Stale,
		Degraded:             pi.Degraded,
		BootstrapApproximate: pi.BootstrapApproximate,
		OptionalEdgesDropped: pi.OptionalEdgesDropped,
		Truncated:            pi.Truncated,
		Total:                pi.Total,
		Counts:               pi.Counts,
		DriftTruncated:       pi.DriftTruncated,
	}
	if pi.CollectedAt != nil {
		s.CollectedAt = pi.CollectedAt.Format(time.RFC3339)
	}
	if pi.ObservedAt != nil {
		s.ObservedAt = pi.ObservedAt.Format(time.RFC3339)
	}
	for _, d := range pi.Drift {
		s.Drift = append(s.Drift, PluginInventoryDriftJSON{
			Name: d.Name, Version: d.Version, Class: d.Class, Verdict: d.Verdict, Message: d.Message,
		})
	}
	for _, d := range pi.VersionDrift {
		s.VersionDrift = append(s.VersionDrift, PluginInventoryDriftJSON{
			Name: d.Name, Version: d.Version, Class: d.Class, Verdict: d.Verdict, Message: d.Message,
		})
	}
	if pi.PendingCollect != nil {
		s.PendingCollect = &PluginInventoryPendingJSON{
			CommandID: pi.PendingCollect.CommandID,
			IssuedAt:  pi.PendingCollect.IssuedAt.Format(time.RFC3339),
		}
	}
	return s
}

// ReconciliationPolicyJSON is the JSON shape for reconciliation policy.
type ReconciliationPolicyJSON struct {
	Mode                string `json:"mode,omitempty"`
	Interval            string `json:"interval,omitempty"`
	MaxDeferSeconds     int    `json:"maxDeferSeconds,omitempty"`
	DrainTimeoutSeconds int    `json:"drainTimeoutSeconds,omitempty"`
}

// PendingRestartJSON is the JSON shape for a pending restart.
type PendingRestartJSON struct {
	DetectedAt       string   `json:"detectedAt"`
	DesiredStateHash string   `json:"desiredStateHash"`
	ContentHash      string   `json:"contentHash,omitempty"`
	Changes          []string `json:"changes,omitempty"`
}

// PendingPluginRollJSON is the JSON shape for a pending plugin roll.
type PendingPluginRollJSON struct {
	TargetChecksum string   `json:"targetChecksum"`
	Since          string   `json:"since"`
	Changes        []string `json:"changes,omitempty"`
}

// ApplySectionResultJSON is the JSON shape for one apply section result.
type ApplySectionResultJSON struct {
	Name  string `json:"name"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// ApplyResultJSON is the JSON shape for an apply result with RFC3339 timestamp.
type ApplyResultJSON struct {
	Hash      string                   `json:"hash,omitempty"`
	Timestamp string                   `json:"timestamp"`
	Succeeded bool                     `json:"succeeded"`
	Sections  []ApplySectionResultJSON `json:"sections"`
}

// PendingDeletionJSON is the JSON shape for a pending item deletion.
type PendingDeletionJSON struct {
	Path       string                       `json:"path"`
	Reason     string                       `json:"reason,omitempty"`
	DetectedAt string                       `json:"detectedAt,omitempty"`
	Approval   *PendingDeletionApprovalJSON `json:"approval,omitempty"`
}

// PendingDeletionApprovalJSON is the JSON shape for an approved delete of a
// pending item. Error is set when the mite reported the delete as failed.
type PendingDeletionApprovalJSON struct {
	CommandID  string `json:"commandId"`
	ApprovedAt string `json:"approvedAt"`
	Error      string `json:"error,omitempty"`
	FailedAt   string `json:"failedAt,omitempty"`
}

// LiveDriftJSON is the JSON shape for live-drift status.
type LiveDriftJSON struct {
	Detected       bool    `json:"detected"`
	LiveConfigHash string  `json:"liveConfigHash,omitempty"`
	DetectedAt     *string `json:"detectedAt,omitempty"`
}

// ReconcileBlockedJSON is the JSON shape for the reconcile-blocked status (C3).
type ReconcileBlockedJSON struct {
	Blocked bool    `json:"blocked"`
	Reason  string  `json:"reason,omitempty"`
	Message string  `json:"message,omitempty"`
	Since   *string `json:"since,omitempty"` // RFC3339, from LastReconcileErrorAt
}

// RolloutJSON is the JSON shape for rollout gate status.
type RolloutJSON struct {
	TargetBundleHash string   `json:"targetBundleHash,omitempty"`
	Blocked          bool     `json:"blocked"`
	Paused           bool     `json:"paused,omitempty"`
	WaitingOn        []string `json:"waitingOn,omitempty"`
	BlockedSince     *string  `json:"blockedSince,omitempty"`
}

// controllerEndpoint returns the external endpoint for a controller of cluster.
// A headless controller has no reachable external URL, so this returns the
// empty string for one, even when Status.Endpoint is set. A row of a remote
// cluster never reads the core's ProvisioningDefaults: it uses its own
// Status.Endpoint, else its explicit ingress host, else the empty string.
// The ProvisioningDefaults read uses ctx, so a cancelled request stops it.
func (s *Server) controllerEndpoint(ctx context.Context, cr *v1alpha1.Controller, cluster string) string {
	return s.endpoints(ctx).resolve(cr, cluster)
}

// endpointResolver derives controller endpoints for one request. It reads
// ProvisioningDefaults at most once, and only when a controller needs the
// root domain. It is not safe for concurrent use.
type endpointResolver struct {
	s          *Server
	ctx        context.Context
	read       bool
	rootDomain string
}

// endpoints starts a resolver bound to one request context.
func (s *Server) endpoints(ctx context.Context) *endpointResolver {
	return &endpointResolver{s: s, ctx: ctx}
}

// defaultRootDomain returns the root domain from varroa-defaults. A read that
// finds the object, or finds nothing, is cached. Any other read error is not
// cached, so the next row retries it.
func (e *endpointResolver) defaultRootDomain() string {
	if e.read {
		return e.rootDomain
	}
	d, err := crdstore.Get[v1alpha1.ProvisioningDefaults](e.ctx, e.s.deps.Store, "varroa-defaults", "")
	if err != nil && !k8serrors.IsNotFound(err) {
		return ""
	}
	e.read = true
	if d != nil {
		e.rootDomain = d.Spec.RootDomain
	}
	return e.rootDomain
}

// resolve returns the endpoint for cr of cluster. See controllerEndpoint for
// the rules. Only a local row may fall back to the core's root domain.
func (e *endpointResolver) resolve(cr *v1alpha1.Controller, cluster string) string {
	if v1alpha1.IsHeadless(cr) {
		return ""
	}
	if cr.Status.Endpoint != "" {
		return cr.Status.Endpoint
	}
	host := v1alpha1.ResolveHost(cr, "")
	if host == "" && e.s.isLocalCluster(cluster) {
		host = v1alpha1.ResolveHost(cr, e.defaultRootDomain())
	}
	return v1alpha1.ExternalURL(cr, host)
}

// listMiteReadConcurrency bounds the mite KV reads of one controllers list.
// Each read is a NATS round trip, so a serial loop costs two round trips per row.
const listMiteReadConcurrency = 16

// AssistantKeyCookie holds a user's sealed provider key. It is session-only,
// scoped to the API path, and cleared at logout.
const AssistantKeyCookie = "varroa_assistant_key"

// HandleControllers returns the list of controllers enriched with live mite status.
// Supports ?namespace= and ?cluster= query parameters.
func (s *Server) HandleControllers(w http.ResponseWriter, r *http.Request) {
	s.handleControllersFiltered(w, r, r.URL.Query().Get("cluster"))
}

// handleControllersFiltered lists controllers, optionally restricted to the
// one cluster that clusterFilter names.
func (s *Server) handleControllersFiltered(w http.ResponseWriter, r *http.Request, clusterFilter string) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	namespace := r.URL.Query().Get("namespace")
	claims := auth.ClaimsFromContext(r.Context())

	ctx := r.Context()

	// An empty filter lists every cluster. A set filter must name a known cluster.
	if _, err := ResolveCluster(ctx, s.deps.Brood, clusterFilter); err != nil {
		s.writeClusterRefusal(w, err)
		return
	}

	var allControllers []*v1alpha1.Controller
	var clusterLabels []string

	cc, clustersStatus, err := s.deps.Brood.ListAll(ctx, namespace, clusterFilter)
	if err != nil {
		s.deps.Logger.Error("list all controllers failed", "error", err)
	}
	for _, c := range cc {
		if s.deps.Authorizer != nil && s.deps.Authorizer.CanReadController(claims, rbac.ObjectTarget(c.CR)) {
			allControllers = append(allControllers, c.CR)
			clusterLabels = append(clusterLabels, c.Cluster)
		}
	}

	out := make([]controllerResponse, len(allControllers))
	caps := s.cellCaps(r.Context())
	eps := s.endpoints(ctx)
	// localIdx lists the rows whose mite state is read from the local KV. The
	// reads run after this serial pass, so the caps resolver stays serial.
	var localIdx []int
	for i, cr := range allControllers {
		cluster := clusterLabels[i]
		crResp := controllerResponse{
			Name:              cr.Name,
			Namespace:         cr.Namespace,
			Cluster:           cluster,
			Phase:             string(cr.Status.Phase),
			Endpoint:          eps.resolve(cr, cluster),
			Headless:          v1alpha1.IsHeadless(cr),
			Version:           cr.Spec.Version,
			ComposedBundleRef: cr.Spec.ComposedBundleRef,
			EffectiveBundle:   s.effectiveBundleFor(cr),
			RoutingMode:       cr.Spec.IngressSpec.RoutingMode(),
			AppliedBundleHash: cr.Status.AppliedBundleHash,
			Attention:         buildAttentionJSON(cr),
		}
		s.fillCellSummary(cr, cluster, &crResp, caps)
		if cr.Spec.ReconciliationPolicy != nil {
			crResp.RolloutWave = cr.Spec.ReconciliationPolicy.RolloutWave
		}
		// Mite telemetry lives in the local cluster's KV only — a lookup for a
		// remote row is a guaranteed-miss NATS round-trip. Remote rows use the
		// remote operator's own view from the CR status instead.
		if cluster == s.deps.Brood.LocalCluster() {
			seedPersistedMiteFacts(cr, &crResp.MiteVersion, &crResp.JenkinsVersion, &crResp.JenkinsHealth, &crResp.LastSeen)
			localIdx = append(localIdx, i)
		} else if ms := cr.Status.MiteStatus; ms != nil {
			crResp.MiteConnected = ms.Connected
			crResp.MiteVersion = ms.Version
			if ms.JenkinsVersion != "" && ms.JenkinsVersion != "NORMAL" {
				crResp.JenkinsVersion = ms.JenkinsVersion
			}
			crResp.JenkinsHealth = ms.JenkinsHealth
			if ms.LastSeen != nil {
				crResp.LastSeen = ms.LastSeen.Format("2006-01-02T15:04:05Z")
			}
		}
		out[i] = crResp
	}
	if s.deps.MiteRegistry != nil && len(localIdx) > 0 {
		sem := make(chan struct{}, listMiteReadConcurrency)
		var wg sync.WaitGroup
		for _, i := range localIdx {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int) {
				defer wg.Done()
				defer func() { <-sem }()
				cr := allControllers[i]
				s.mergeMiteStatus(cr.Name, cr.Namespace, &out[i])
			}(i)
		}
		wg.Wait()
	}

	resp := map[string]interface{}{
		"items": out,
	}
	if clustersStatus == nil {
		clustersStatus = []ClusterFanoutStatus{}
	}
	resp["clusters"] = clustersStatus

	s.writeJSON(w, http.StatusOK, resp)
}

// handleControllerDetail returns a single controller with full mite telemetry.
func (s *Server) handleControllerDetail(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanReadController(claims, s.deps.ControllerTarget(r.Context(), cluster, namespace, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	cr, err := s.getController(r.Context(), cluster, namespace, name)
	if err != nil {
		s.deps.Logger.Error("get controller failed", "cluster", cluster, "namespace", namespace, "name", name, "error", err)
		var fe *BroodError
		var unreachable *ErrClusterUnreachable
		switch {
		case errors.As(err, &unreachable):
			writeClusterRequestFailure(w, cluster, unreachable.Err)
		case errors.As(err, &fe) && fe.Code == bus.CodeNotFound,
			!errors.As(err, &fe) && strings.Contains(err.Error(), "not found"):
			s.writeJSONError(w, http.StatusNotFound, "controller not found")
		case errors.As(err, &fe):
			// Remote-cluster failure that is not a 404 (timeout, internal, …).
			s.writeJSONError(w, http.StatusBadGateway, "cluster unreachable or errored")
		default:
			s.writeJSONError(w, http.StatusInternalServerError, "failed to get controller")
		}
		return
	}

	resp := s.controllerDetail(r.Context(), cr, cluster)
	// Detail-only enrichment on top of the shared projection.
	resp.DesiredStateHash = cr.Status.DesiredStateHash
	resp.ConfigHash = cr.Status.ConfigHash
	resp.RBACHash = cr.Status.RBACHash
	resp.PodOverrides = cr.Spec.PodOverrides
	resp.ResourceOverlay = cr.Spec.ResourceOverlay
	// Version conditions (A: VersionRollPending, B: VersionUpgradeBlocked).
	resp.VersionStatus = buildVersionStatus(cr.Status.Conditions)
	// Pending restart from status.
	if cr.Status.PendingRestart != nil {
		resp.PendingRestart = &PendingRestartJSON{
			DetectedAt:       cr.Status.PendingRestart.DetectedAt.Format(time.RFC3339),
			DesiredStateHash: cr.Status.PendingRestart.DesiredStateHash,
			ContentHash:      cr.Status.PendingRestart.ContentHash,
			Changes:          cr.Status.PendingRestart.Changes,
		}
	}
	// Pending plugin roll from status.
	if cr.Status.PendingPluginRoll != nil {
		resp.PendingPluginRoll = &PendingPluginRollJSON{
			TargetChecksum: cr.Status.PendingPluginRoll.TargetChecksum,
			Since:          cr.Status.PendingPluginRoll.Since.Format(time.RFC3339),
			Changes:        cr.Status.PendingPluginRoll.Changes,
		}
	}
	// Pending item deletions from status.
	for _, d := range cr.Status.PendingItemDeletions {
		detectedAt := ""
		if !d.DetectedAt.IsZero() {
			detectedAt = d.DetectedAt.Format(time.RFC3339)
		}
		entry := PendingDeletionJSON{
			Path:       d.Path,
			Reason:     d.Reason,
			DetectedAt: detectedAt,
		}
		if a := d.Approval; a != nil {
			entry.Approval = &PendingDeletionApprovalJSON{
				CommandID:  a.CommandID,
				ApprovedAt: a.ApprovedAt.Format(time.RFC3339),
				Error:      a.Error,
			}
			if a.FailedAt != nil {
				entry.Approval.FailedAt = a.FailedAt.Format(time.RFC3339)
			}
		}
		resp.PendingItemDeletions = append(resp.PendingItemDeletions, entry)
	}
	if cr.Status.FirstConnectedAt != nil {
		resp.FirstConnectedAt = cr.Status.FirstConnectedAt.Format(time.RFC3339)
	}
	if cr.Status.LastReconciledAt != nil {
		resp.LastReconciledAt = cr.Status.LastReconciledAt.Format(time.RFC3339)
	}
	// Apply result from status.
	if cr.Status.LastApplyResult != nil {
		resp.LastApplyResult = &ApplyResultJSON{
			Hash:      cr.Status.LastApplyResult.Hash,
			Timestamp: cr.Status.LastApplyResult.Timestamp.Format(time.RFC3339),
			Succeeded: cr.Status.LastApplyResult.Succeeded,
			Sections:  mapApplySections(cr.Status.LastApplyResult.Sections),
		}
	}
	if len(cr.Status.ApplyHistory) > 0 {
		resp.ApplyHistory = make([]ApplyResultJSON, len(cr.Status.ApplyHistory))
		for i, ar := range cr.Status.ApplyHistory {
			resp.ApplyHistory[i] = ApplyResultJSON{
				Hash:      ar.Hash,
				Timestamp: ar.Timestamp.Format(time.RFC3339),
				Succeeded: ar.Succeeded,
				Sections:  mapApplySections(ar.Sections),
			}
		}
	}
	// Mite telemetry lives in the local cluster's KV only — a lookup for a
	// remote controller is a guaranteed-miss NATS round-trip. Remote
	// controllers use the remote operator's own view from the CR status
	// instead (mirrors the list handler's per-row merge above).
	if cluster == s.deps.Brood.LocalCluster() {
		seedPersistedMiteFacts(cr, &resp.MiteVersion, &resp.JenkinsVersion, &resp.JenkinsHealth, &resp.LastSeen)
		if ms := cr.Status.MiteStatus; ms != nil && ms.CertExpiry != nil {
			resp.CertExpiry = ms.CertExpiry.Format("2006-01-02")
		}
		s.mergeMiteTelemetry(cr.Name, cr.Namespace, &resp)
	} else if ms := cr.Status.MiteStatus; ms != nil {
		resp.MiteConnected = ms.Connected
		resp.MiteVersion = ms.Version
		if ms.JenkinsVersion != "" && ms.JenkinsVersion != "NORMAL" {
			resp.JenkinsVersion = ms.JenkinsVersion
		}
		resp.JenkinsHealth = ms.JenkinsHealth
		if ms.LastSeen != nil {
			resp.LastSeen = ms.LastSeen.Format("2006-01-02T15:04:05Z")
		}
		if ms.CertExpiry != nil {
			resp.CertExpiry = ms.CertExpiry.Format("2006-01-02")
		}
	}

	// Populate observability model if normalizer is available.
	if s.deps.ObsNormalizer != nil {
		annotations := s.observabilityIntentAnnotations(r.Context(), cluster, cr)
		obs := s.deps.ObsNormalizer.normalize(namespace, name, annotations)
		resp.Observability = &obs
	}

	// Serialize live-drift status.
	if cr.Status.LiveDrift != nil {
		resp.LiveDrift = &LiveDriftJSON{
			Detected:       cr.Status.LiveDrift.Detected,
			LiveConfigHash: cr.Status.LiveDrift.LiveConfigHash,
		}
		if cr.Status.LiveDrift.DetectedAt != nil {
			ts := cr.Status.LiveDrift.DetectedAt.Format(time.RFC3339)
			resp.LiveDrift.DetectedAt = &ts
		}
	}

	// Serialize rollout status.
	if cr.Status.Rollout != nil {
		resp.Rollout = &RolloutJSON{
			TargetBundleHash: cr.Status.Rollout.TargetBundleHash,
			Blocked:          cr.Status.Rollout.Blocked,
			Paused:           cr.Status.Rollout.Paused,
			WaitingOn:        cr.Status.Rollout.WaitingOn,
		}
		if cr.Status.Rollout.BlockedSince != nil {
			ts := cr.Status.Rollout.BlockedSince.Format(time.RFC3339)
			resp.Rollout.BlockedSince = &ts
		}
	}

	// Serialize applied bundle hash.
	resp.AppliedBundleHash = cr.Status.AppliedBundleHash

	s.writeJSON(w, http.StatusOK, resp)
}

// handleControllerYAML returns the controller CRD rendered as YAML.
func (s *Server) handleControllerYAML(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.deps.Authorizer.CanReadController(claims, s.deps.ControllerTarget(r.Context(), cluster, namespace, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	cr, err := s.getController(r.Context(), cluster, namespace, name)
	if err != nil {
		s.deps.Logger.Error("get controller yaml failed", "cluster", cluster, "namespace", namespace, "name", name, "error", err)
		var fe *BroodError
		var unreachable *ErrClusterUnreachable
		switch {
		case errors.As(err, &unreachable):
			writeClusterRequestFailure(w, cluster, unreachable.Err)
		case errors.As(err, &fe) && fe.Code != bus.CodeNotFound:
			s.writeJSONError(w, http.StatusBadGateway, "cluster unreachable or errored")
		default:
			s.writeJSONError(w, http.StatusNotFound, "controller not found")
		}
		return
	}

	// Strip credential and churn fields. SanitizeObject is the single
	// implementation shared with the MCP surface, so a field added to the strip
	// list is removed from both or neither.
	obj, err := SanitizeObject(cr)
	if err != nil {
		s.deps.Logger.Error("sanitize controller failed", "cluster", cluster,
			"namespace", namespace, "name", name, "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "failed to serialize controller")
		return
	}

	// Marshal with sigs.k8s.io/yaml for kubectl-compatible output.
	yamlBytes, err := yaml.Marshal(obj)
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, "yaml marshal failed")
		return
	}

	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	w.Write(yamlBytes)
}

// getController resolves a controller CR, routing remote clusters over the
// Brood bus. Local lookups stay direct so k8s error semantics are preserved.
func (s *Server) getController(ctx context.Context, cluster, namespace, name string) (*v1alpha1.Controller, error) {
	if cluster != s.deps.Brood.LocalCluster() {
		return s.deps.Brood.Get(ctx, cluster, namespace, name)
	}
	return crdstore.Get[v1alpha1.Controller](ctx, s.deps.Store, name, namespace)
}

// seedPersistedMiteFacts copies the operator's persisted view of a local
// controller's mite into a response before the live registry merge. The
// registry forgets a mite the moment it disconnects, so without this seed a
// controller that reported once reads as never seen, with no last-known
// Jenkins health or version, while a remote row in the same state shows all
// three. Liveness is deliberately not seeded: only the registry says whether
// a mite is connected right now. A live heartbeat overwrites every field.
func seedPersistedMiteFacts(cr *v1alpha1.Controller, miteVersion, jenkinsVersion, jenkinsHealth, lastSeen *string) {
	ms := cr.Status.MiteStatus
	if ms == nil {
		return
	}
	*miteVersion = ms.Version
	if ms.JenkinsVersion != "" && ms.JenkinsVersion != "NORMAL" {
		*jenkinsVersion = ms.JenkinsVersion
	}
	*jenkinsHealth = ms.JenkinsHealth
	if ms.LastSeen != nil {
		*lastSeen = ms.LastSeen.Format("2006-01-02T15:04:05Z")
	}
}

// mergeMiteStatus merges live mite data into a controllerResponse.
func (s *Server) mergeMiteStatus(name, namespace string, cr *controllerResponse) {
	if s.deps.MiteRegistry == nil {
		return
	}
	info, ok, err := s.deps.MiteRegistry.Info(namespace, name)
	if err != nil || !ok {
		return
	}
	// A silent open stream keeps its record, so a stale heartbeat does not
	// show a connected mite.
	cr.MiteConnected = !info.HeartbeatStale(time.Now())
	cr.MiteVersion = info.Version
	cr.LastSeen = info.LastHeartbeat.UTC().Format("2006-01-02T15:04:05Z")

	if snap := s.deps.MiteRegistry.Snapshot(namespace, name); snap != nil {
		// "NORMAL" is the Jenkins mode sentinel, never a valid version — drop it.
		if snap.JenkinsVersion != "" && snap.JenkinsVersion != "NORMAL" {
			cr.JenkinsVersion = snap.JenkinsVersion
		}
		if snap.JenkinsHealth != "" {
			cr.JenkinsHealth = snap.JenkinsHealth
		}
	}
}

// mergeMiteTelemetry merges full mite telemetry into a controllerDetailResponse.
func (s *Server) mergeMiteTelemetry(name, namespace string, cr *controllerDetailResponse) {
	if s.deps.MiteRegistry == nil {
		return
	}
	info, ok, err := s.deps.MiteRegistry.Info(namespace, name)
	if err != nil || !ok {
		return
	}
	cr.MiteConnected = !info.HeartbeatStale(time.Now())
	cr.MiteVersion = info.Version
	cr.LastSeen = info.LastHeartbeat.UTC().Format("2006-01-02T15:04:05Z")
	cr.CertExpiry = info.CertExpiry.Format("2006-01-02")

	if snap := s.deps.MiteRegistry.Snapshot(namespace, name); snap != nil {
		// "NORMAL" is the Jenkins mode sentinel, never a valid version — drop it.
		if snap.JenkinsVersion != "" && snap.JenkinsVersion != "NORMAL" {
			cr.JenkinsVersion = snap.JenkinsVersion
		}
		if snap.JenkinsHealth != "" {
			cr.JenkinsHealth = snap.JenkinsHealth
		}
	}
}

// handleControllerLogs serves log entries for a controller, optionally as SSE.
// When a LogBuffer is injected by tests or local wiring, it polls that ring buffer.
// Otherwise the BFF streams directly from the Kubernetes pod logs API.
// A controller on a member cluster is read through the operator of that
// cluster (Brood.ControllerLog).
func (s *Server) handleControllerLogs(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	claims := auth.ClaimsFromContext(r.Context())
	if s.writeGateRefusal(w, s.controllerStreamDecision(r.Context(), claims, cluster, namespace, name)) {
		return
	}
	follow := r.URL.Query().Get("follow") == "true"
	key := namespace + "/" + name

	// The first read of a follow stream shows the last 50 lines; a one-shot
	// read shows the last 500. The tail parameter replaces either default.
	defaultTail := podLogOneShotTail
	if follow {
		defaultTail = podLogFirstTail
	}
	tail, ok := s.logTailParam(w, r, defaultTail)
	if !ok {
		return
	}

	previous := false
	if raw := r.URL.Query().Get("previous"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			s.writeJSONError(w, http.StatusBadRequest, "previous must be true or false")
			return
		}
		previous = v
	}
	member := cluster != s.deps.Brood.LocalCluster()

	if previous {
		if follow {
			s.writeJSONError(w, http.StatusBadRequest, "previous needs a one-shot read; drop follow")
			return
		}
		var (
			entries []logbuffer.LogEntry
			err     error
		)
		if member {
			entries, err = s.fetchMemberPreviousJenkinsLog(r.Context(), cluster, namespace, name, tail)
		} else {
			entries, err = s.fetchPreviousJenkinsLog(r.Context(), namespace, name, tail)
		}
		if err != nil {
			if writeUnreachable(w, err) {
				return
			}
			if member {
				writeBroodError(w, err)
				return
			}
			s.writeJSONError(w, http.StatusInternalServerError, "could not read the previous Jenkins log")
			return
		}
		s.writeJSON(w, http.StatusOK, itemsEnvelope(entries))
		return
	}

	if !follow && member {
		entries, err := s.fetchMemberLogsOneShot(r.Context(), cluster, namespace, name, tail)
		if err != nil {
			if writeUnreachable(w, err) {
				return
			}
			writeBroodError(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, itemsEnvelope(entries))
		return
	}

	if !follow {
		// Path A: injected LogBuffer present.
		if s.deps.LogBuffer != nil {
			entries := s.deps.LogBuffer.Since(key, time.Time{})
			if entries == nil {
				entries = []logbuffer.LogEntry{}
			}
			s.writeJSON(w, http.StatusOK, itemsEnvelope(entries))
			return
		}
		// Path B: one-shot K8s tail.
		entries := s.fetchPodLogsOneShot(r.Context(), namespace, name, tail)
		s.writeJSON(w, http.StatusOK, itemsEnvelope(entries))
		return
	}

	// A follow stream closes when the gate of the controller refuses.
	w, r, stop := s.watchGrant(w, r, "controller logs", func(ctx context.Context) grantDecision {
		return s.controllerStreamDecision(ctx, claims, cluster, namespace, name)
	})
	defer stop()

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeJSONError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	if member {
		s.streamLogFrames(w, r, flusher, func(ctx context.Context, ctr string, out chan<- logbuffer.LogEntry, status chan<- logStatus) {
			s.followMemberContainerLogs(ctx, cluster, namespace, name, ctr, tail, out, status)
		})
		return
	}

	// Path A: injected LogBuffer present.
	if s.deps.LogBuffer != nil {
		s.streamFromLogBuffer(w, r, flusher, key)
		return
	}

	// Path B: stream directly from Kubernetes API.
	s.streamPodLogsSSE(w, r, flusher, namespace, name, tail)
}

// streamFromLogBuffer polls the LogBuffer for new entries and writes them as SSE
// data events. Used when tests or local wiring inject an in-memory buffer.
func (s *Server) streamFromLogBuffer(w http.ResponseWriter, r *http.Request, flusher http.Flusher, key string) {
	ctx := r.Context()
	var lastSent time.Time
	if s.deps.LogBuffer != nil {
		entries := s.deps.LogBuffer.Since(key, time.Time{})
		for _, e := range entries {
			if ctx.Err() != nil {
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", mustMarshalLog(e))
			flusher.Flush()
			if e.Timestamp.After(lastSent) {
				lastSent = e.Timestamp
			}
		}
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.deps.LogBuffer == nil {
				continue
			}
			entries := s.deps.LogBuffer.Since(key, lastSent)
			for _, e := range entries {
				if ctx.Err() != nil {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", mustMarshalLog(e))
				flusher.Flush()
				if e.Timestamp.After(lastSent) {
					lastSent = e.Timestamp
				}
			}
		}
	}
}

// controllerPodName resolves the real StatefulSet pod name for a controller.
// Pods are UID-named ("<name>-<uid8>-0"), so the bare CR name must be resolved
// through the Controller CR — mirroring DeleteControllerPod. Using "<name>-0"
// targets a non-existent pod for every UID-named controller.
func (s *Server) controllerPodName(ctx context.Context, namespace, name string) (string, error) {
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, s.deps.Store, name, namespace)
	if err != nil {
		return "", err
	}
	return controller.PodName(cr, 0), nil
}

// streamPodLogsSSE streams logs from both containers (jenkins + mite) of the
// controller's pod directly from the Kubernetes API, writing each line as an
// SSE data event. Each container read resumes after the newest line it sent,
// so a line is never sent twice. Exits when the request context is cancelled
// (client disconnect).
func (s *Server) streamPodLogsSSE(w http.ResponseWriter, r *http.Request, flusher http.Flusher, namespace, name string, firstTail int64) {
	ctx := r.Context()
	podName, err := s.controllerPodName(ctx, namespace, name)
	if err != nil {
		s.deps.Logger.Warn("resolve controller pod name failed",
			"namespace", namespace, "controller", name, "error", err)
		return
	}
	s.streamLogFrames(w, r, flusher, func(ctx context.Context, ctr string, out chan<- logbuffer.LogEntry, _ chan<- logStatus) {
		s.followContainerLogs(ctx, namespace, podName, ctr, firstTail, out)
	})
}

// streamLogFrames runs follow for the jenkins and mite containers and writes
// each entry as an SSE data frame until the request ends. A status frame
// (event "status") carries a change of a container's read state. A keepalive
// comment goes out every 30 seconds. After the request context ends, it
// writes no frame, also for an entry that waits in a channel.
func (s *Server) streamLogFrames(w http.ResponseWriter, r *http.Request, flusher http.Flusher,
	follow func(ctx context.Context, container string, out chan<- logbuffer.LogEntry, status chan<- logStatus)) {
	ctx := r.Context()
	containers := []string{overlay.JenkinsContainerName, overlay.MiteContainerName}

	lineCh := make(chan logbuffer.LogEntry, 100)
	statusCh := make(chan logStatus, 8)
	var wg sync.WaitGroup

	for _, container := range containers {
		wg.Add(1)
		go func(ctr string) {
			defer wg.Done()
			follow(ctx, ctr, lineCh, statusCh)
		}(container)
	}

	go func() {
		wg.Wait()
		close(lineCh)
	}()

	// SSE write loop. Checks write errors and emits periodic keepalive
	// comments so proxies/load balancers don't close idle connections.
	keepalive := time.NewTicker(30 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case entry, ok := <-lineCh:
			if !ok || ctx.Err() != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", mustMarshalLog(entry)); err != nil {
				return
			}
			flusher.Flush()
		case st := <-statusCh:
			if ctx.Err() != nil {
				return
			}
			js, err := json.Marshal(st)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: status\ndata: %s\n\n", js); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := fmt.Fprintf(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// fetchPreviousJenkinsLog reads the last tail lines of the previous instance of
// the jenkins container, the instance that exited last. A container with no
// previous instance has no entries.
func (s *Server) fetchPreviousJenkinsLog(ctx context.Context, namespace, name string, tail int64) ([]logbuffer.LogEntry, error) {
	podName, err := s.controllerPodName(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	lines := tail
	rc, err := s.deps.Client.StreamPodLogs(ctx, namespace, podName, corev1.PodLogOptions{
		Container:  "jenkins",
		Previous:   true,
		TailLines:  &lines,
		Timestamps: true,
	})
	if err != nil {
		if strings.Contains(err.Error(), "previous terminated container") {
			return []logbuffer.LogEntry{}, nil
		}
		return nil, err
	}
	entries := []logbuffer.LogEntry{}
	if rc == nil {
		return entries, nil
	}
	readErr := podLogLines(rc, func(line string) bool {
		entry, _ := podLogEntry("jenkins", line)
		entries = append(entries, entry)
		return true
	})
	_ = rc.Close()
	if readErr != nil {
		return nil, readErr
	}
	return entries, nil
}

// fetchPodLogsOneShot performs a one-shot fetch of recent log lines from both
// containers (jenkins + mite) of the controller's pod. The merged slice is
// sorted by timestamp; lines with equal timestamps keep the jenkins-then-mite order.
func (s *Server) fetchPodLogsOneShot(ctx context.Context, namespace, name string, tailLines int64) []logbuffer.LogEntry {
	podName, err := s.controllerPodName(ctx, namespace, name)
	if err != nil {
		s.deps.Logger.Warn("resolve controller pod name failed",
			"namespace", namespace, "controller", name, "error", err)
		// Keep the response shape consistent: callers JSON-encode this
		// directly, and the success path returns [] (never nil).
		return []logbuffer.LogEntry{}
	}
	containers := []string{"jenkins", "mite"}

	var entries []logbuffer.LogEntry
	for _, container := range containers {
		tail := tailLines
		rc, err := s.deps.Client.StreamPodLogs(ctx, namespace, podName, corev1.PodLogOptions{
			Container:  container,
			TailLines:  &tail,
			Timestamps: true,
		})
		if err != nil {
			s.deps.Logger.Warn("one-shot log fetch failed",
				"namespace", namespace, "pod", podName, "container", container, "error", err)
			continue
		}

		readErr := podLogLines(rc, func(line string) bool {
			entry, _ := podLogEntry(container, line)
			entries = append(entries, entry)
			return true
		})
		_ = rc.Close()
		if readErr != nil {
			s.deps.Logger.Warn("one-shot log read failed",
				"namespace", namespace, "pod", podName, "container", container, "error", readErr)
		}
	}

	if entries == nil {
		return []logbuffer.LogEntry{}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].Timestamp.Before(entries[j].Timestamp)
	})
	return entries
}

func mapApplySections(sections []v1alpha1.ApplySectionResult) []ApplySectionResultJSON {
	out := make([]ApplySectionResultJSON, len(sections))
	for i, s := range sections {
		out[i] = ApplySectionResultJSON{
			Name:  s.Name,
			OK:    s.OK,
			Error: s.Error,
		}
	}
	return out
}

func mustMarshalLog(e logbuffer.LogEntry) string {
	js, _ := json.Marshal(e)
	return string(js)
}

// HandleUpdatePreferences persists user UI preferences via PUT /me/preferences.
func (s *Server) HandleUpdatePreferences(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil {
		s.writeJSONError(w, http.StatusUnauthorized, "not authenticated")
		return
	}
	userName := identity.UserResourceName(claims, auth.AuthMode(s.deps.IdentityConfig.Mode))
	if userName == "" {
		s.writeJSONError(w, http.StatusUnauthorized, "not authenticated")
		return
	}

	var prefs userPreferences
	if err := json.NewDecoder(r.Body).Decode(&prefs); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}

	ctx := r.Context()
	ns := s.deps.OperatorNamespace
	if ns == "" {
		s.writeJSONError(w, http.StatusInternalServerError, "operator namespace not configured")
		return
	}

	// The User must exist. HandleMe reads these preferences from the same
	// name, so this handler never creates a User.
	_, err := crdstore.MutateStatus[v1alpha1.User](ctx, s.deps.Store, userName, ns, func(user *v1alpha1.User) (bool, error) {
		user.Status.Preferences = &v1alpha1.UserPreferences{
			Theme:          prefs.Theme,
			Accent:         prefs.Accent,
			DefaultLanding: prefs.DefaultLanding,
		}
		return true, nil
	})
	if k8serrors.IsNotFound(err) {
		s.writeJSONError(w, http.StatusNotFound, "user not found")
		return
	}
	if err != nil {
		s.deps.Logger.Error("update user preferences failed", "error", err)
		s.writeJSONError(w, http.StatusInternalServerError, "failed to save preferences")
		return
	}

	// Emit preferences update event.
	s.notifyActivity(activity.Event{
		Type:    "preferences.updated",
		Source:  "user",
		Actor:   ActorFrom(claims),
		Message: ActorFrom(claims) + " updated preferences",
	})

	s.writeJSON(w, http.StatusOK, prefs)
}

// handleReconcile triggers an on-demand reconcile for a controller.
func (s *Server) handleReconcile(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.deps.Reconciler == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "reconciler not available")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanApproveRestart(claims, s.deps.ControllerTarget(r.Context(), cluster, namespace, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	if err := s.deps.Reconciler.TriggerReconcile(r.Context(), cluster, name, namespace); err != nil {
		s.deps.Logger.Warn("trigger reconcile failed", "cluster", cluster, "controller", namespace+"/"+name, "error", err)
		s.writeActionError(w, cluster, err)
		return
	}

	// Emit reconcile trigger event when an authenticated user triggers it.
	if ActorFrom(claims) != "" {
		s.notifyActivity(activity.Event{
			Type:       "reconcile.triggered",
			Cluster:    cluster,
			Source:     "operator",
			Actor:      ActorFrom(claims),
			Controller: name,
			Namespace:  namespace,
			Message:    "manual reconcile triggered by " + ActorFrom(claims),
		})
	}

	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "triggered"})
}

// handleApproveRestart handles POST /controllers/{ns}/{name}/approve.
// Body: {"action": "reload" | "restart" | ..., "expectedContentHash": "..."}
func (s *Server) handleApproveRestart(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.deps.Reconciler == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "reconciler not available")
		return
	}

	var body struct {
		Action              string `json:"action"`
		ExpectedContentHash string `json:"expectedContentHash"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Action != "reload" && body.Action != "restart" && body.Action != "approve" && body.Action != "force" && body.Action != "force-restart" && body.Action != "plugin-roll" {
		s.writeJSONError(w, http.StatusBadRequest, "action must be 'reload', 'restart', 'approve', 'force', 'force-restart', or 'plugin-roll'")
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanApproveRestart(claims, s.deps.ControllerTarget(r.Context(), cluster, namespace, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	if err := s.deps.Reconciler.ApproveRestart(r.Context(), cluster, namespace, name, body.Action, body.ExpectedContentHash); err != nil {
		var changed *controller.PendingRestartChangedError
		if errors.As(err, &changed) {
			s.writeJSONErrorStatus(w, http.StatusConflict, changed.Error(), map[string]interface{}{"changes": changed.Changes})
			return
		}
		if errors.Is(err, controller.ErrNoPendingRestart) ||
			errors.Is(err, controller.ErrNoPendingPluginRoll) ||
			errors.Is(err, controller.ErrPluginRollChanged) {
			s.writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		s.writeActionError(w, cluster, err)
		return
	}

	// Emit approve event.
	if ActorFrom(claims) != "" {
		s.notifyActivity(activity.Event{
			Type:       "restart.approved",
			Cluster:    cluster,
			Source:     "user",
			Actor:      ActorFrom(claims),
			Controller: name,
			Namespace:  namespace,
			Message:    fmt.Sprintf("%s approved by %s", body.Action, ActorFrom(claims)),
		})
	}

	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "approved", "action": body.Action})
}

// handleApproveDeletion handles POST /controllers/{ns}/{name}/approve-deletion.
// Body: {"path": "<item-path>"}
func (s *Server) handleApproveDeletion(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.deps.Reconciler == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "reconciler not available")
		return
	}

	var body struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Path == "" {
		s.writeJSONError(w, http.StatusBadRequest, "path is required")
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanApproveDeletion(claims, s.deps.ControllerTarget(r.Context(), cluster, namespace, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	if err := s.deps.Reconciler.ApproveDeletion(r.Context(), cluster, namespace, name, body.Path); err != nil {
		if writeUnreachable(w, ActionRequestError(cluster, err)) {
			return
		}
		if strings.Contains(err.Error(), "no pending deletion") {
			s.writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		s.writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if ActorFrom(claims) != "" {
		s.notifyActivity(activity.Event{
			Type:       "deletion.approved",
			Cluster:    cluster,
			Source:     "user",
			Actor:      ActorFrom(claims),
			Controller: name,
			Namespace:  namespace,
			Message:    fmt.Sprintf("item deletion of %s approved by %s", body.Path, ActorFrom(claims)),
		})
	}

	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "approved", "path": body.Path})
}

// breakGlassTTLDefaultSeconds and the bound constants below give an admin's
// break-glass grant a bounded lifetime: long enough for one incident,
// short enough that a leaked token expires soon.
const (
	breakGlassTTLDefaultSeconds = 900
	breakGlassTTLMinSeconds     = 300
	breakGlassTTLMaxSeconds     = 3600
	breakGlassReasonMaxChars    = 256
	// jenkinsContainerPort is the jenkins container's HTTP port inside the
	// pod, the same value the operator's in-cluster Service URL uses.
	jenkinsContainerPort = 8080
)

// breakGlassRequest is the JSON body for POST .../break-glass.
type breakGlassRequest struct {
	Reason     string `json:"reason"`
	TTLSeconds *int   `json:"ttlSeconds,omitempty"`
}

// breakGlassTarget names the in-cluster Service a break-glass token reaches.
type breakGlassTarget struct {
	Service   string `json:"service"`
	Namespace string `json:"namespace"`
	Port      int    `json:"port"`
}

// breakGlassResponse is the JSON body for a granted break-glass session.
type breakGlassResponse struct {
	Token       string           `json:"token"`
	ExpiresAt   string           `json:"expiresAt"`
	Target      breakGlassTarget `json:"target"`
	LocationURL string           `json:"locationUrl"`
}

// handleBreakGlass handles POST
// /clusters/{cluster}/controllers/{ns}/{name}/break-glass. It mints a
// short-lived, per-caller Jenkins token for a headless controller's admin
// door, reachable only through a break-glass proxy, never through the
// controller's own (absent) Ingress. Every grant is audited before it is
// minted, so a missing audit path never mints a silent grant. The checks run
// in a fixed order, and the first failure answers the request:
//  1. method must be POST
//  2. the caller must hold the break-glass verb
//  3. a Jenkins token signer must be configured
//  4. an activity publisher must be configured
//  5. the target cluster must be the core cluster
//  6. the controller must exist
//  7. the controller must be headless
//  8. reason must be present and at most 256 characters
//  9. ttlSeconds, defaulted to 900, must fall between 300 and 3600
func (s *Server) handleBreakGlass(w http.ResponseWriter, r *http.Request, cluster, ns, name string) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.deps.Authorizer.CanBreakGlass(claims, s.deps.ControllerTarget(r.Context(), cluster, ns, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	if s.deps.JenkinsTokenSigner == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "per-caller identity unavailable: mite signing key not loaded")
		return
	}
	if s.deps.ActivityPublisher == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "activity publisher not available")
		return
	}

	if cluster != s.deps.Brood.LocalCluster() {
		s.writeJSONError(w, http.StatusBadRequest,
			"break-glass reaches only the core cluster: the BFF signs a token with its own operator namespace's key, which a remote cluster's plugin cannot verify")
		return
	}

	cr, err := crdstore.Get[v1alpha1.Controller](r.Context(), s.deps.Store, name, ns)
	if err != nil {
		s.writeJSONError(w, http.StatusNotFound, "controller not found")
		return
	}

	if !v1alpha1.IsHeadless(cr) {
		s.writeJSONError(w, http.StatusConflict,
			fmt.Sprintf("controller is already reachable at %s; break-glass is only for a headless controller", s.controllerEndpoint(r.Context(), cr, cluster)))
		return
	}

	var body breakGlassRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if body.Reason == "" || utf8.RuneCountInString(body.Reason) > breakGlassReasonMaxChars {
		s.writeJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("reason is required and must be at most %d characters", breakGlassReasonMaxChars))
		return
	}

	ttlSeconds := breakGlassTTLDefaultSeconds
	if body.TTLSeconds != nil {
		ttlSeconds = *body.TTLSeconds
	}
	if ttlSeconds < breakGlassTTLMinSeconds || ttlSeconds > breakGlassTTLMaxSeconds {
		s.writeJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("ttlSeconds must be between %d and %d", breakGlassTTLMinSeconds, breakGlassTTLMaxSeconds))
		return
	}
	ttl := time.Duration(ttlSeconds) * time.Second

	// Publish the audit event before minting, so a token is never issued
	// without a matching audit record.
	s.notifyActivity(activity.Event{
		Type:       "controller.breakglass.granted",
		Source:     "user",
		Severity:   "warning",
		Actor:      ActorFrom(claims),
		Cluster:    cluster,
		Namespace:  ns,
		Controller: name,
		Reason:     body.Reason,
		Message:    fmt.Sprintf("break-glass grant issued to %s: %s", ActorFrom(claims), body.Reason),
	})

	token, err := s.deps.JenkinsTokenSigner.GenerateUserJenkinsToken(name, ns, claims, ttl)
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, "failed to mint token")
		return
	}

	svcName := strings.TrimSuffix(controller.PodName(cr, 0), "-0") + "-svc"
	// The location URL is the dashboard door when the operator has a
	// dashboard origin. The in-cluster Service URL is the fallback.
	locationURL := v1alpha1.HeadlessLocationURL(s.deps.DashboardURL, cluster, ns, name)
	if locationURL == "" {
		locationURL = fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/", svcName, ns, jenkinsContainerPort)
	}
	s.writeJSON(w, http.StatusOK, breakGlassResponse{
		Token:     token,
		ExpiresAt: time.Now().Add(ttl).Format(time.RFC3339),
		Target: breakGlassTarget{
			Service:   svcName,
			Namespace: ns,
			Port:      jenkinsContainerPort,
		},
		LocationURL: locationURL,
	})
}

// handleReprovision handles POST /controllers/{ns}/{name}/reprovision.
func (s *Server) handleReprovision(w http.ResponseWriter, r *http.Request, cluster, ns, name string) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanManageController(claims, s.deps.ControllerTarget(r.Context(), cluster, ns, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	if s.deps.Reconciler == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "reconciler not available")
		return
	}
	// Reprovision forces a full desired-state re-push to the mite (bypassing the
	// convergence short-circuit) and wakes the controller immediately.
	if err := s.deps.Reconciler.Reprovision(r.Context(), cluster, ns, name); err != nil {
		s.deps.Logger.Warn("reprovision failed", "cluster", cluster, "controller", ns+"/"+name, "error", err)
		s.writeActionError(w, cluster, err)
		return
	}

	if ActorFrom(claims) != "" {
		s.notifyActivity(activity.Event{
			Type:       "controller.reprovisioned",
			Cluster:    cluster,
			Source:     "user",
			Actor:      ActorFrom(claims),
			Controller: name,
			Namespace:  ns,
			Message:    "reprovision triggered by " + ActorFrom(claims),
		})
	}

	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "reprovisioning"})
}

// handleRestartController handles POST /controllers/{ns}/{name}/restart.
// Restart = pod delete; the StatefulSet recreates the pod. Build draining is
// the pod shutdown path's job, not this endpoint's.
func (s *Server) handleRestartController(w http.ResponseWriter, r *http.Request, cluster, ns, name string) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanManageController(claims, s.deps.ControllerTarget(r.Context(), cluster, ns, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	if err := s.deps.Brood.DeletePod(r.Context(), cluster, ns, name); err != nil {
		s.deps.Logger.Error("restart failed", "cluster", cluster, "namespace", ns, "name", name, "error", err)
		writeBroodError(w, err)
		return
	}

	if ActorFrom(claims) != "" {
		s.notifyActivity(activity.Event{
			Type:       "controller.restarted",
			Source:     "user",
			Actor:      ActorFrom(claims),
			Controller: name,
			Namespace:  ns,
			Cluster:    cluster,
			Message:    "restart triggered by " + ActorFrom(claims),
		})
	}

	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "restarting"})
}

// handleHibernate handles POST /clusters/{cluster}/controllers/{ns}/{name}/hibernate.
// It is an action route, not a spec.powerState patch: the manage permission is
// checked directly, and the request travels request-reply to the target
// cluster's operator hibernate subject.
func (s *Server) handleHibernate(w http.ResponseWriter, r *http.Request, cluster, ns, name string) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.deps.Authorizer.CanManageController(claims, s.deps.ControllerTarget(r.Context(), cluster, ns, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	if s.deps.Reconciler == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "reconciler not available")
		return
	}
	if err := s.deps.Reconciler.Hibernate(r.Context(), cluster, ns, name); err != nil {
		s.writeActionError(w, cluster, err)
		return
	}
	if ActorFrom(claims) != "" {
		s.notifyActivity(activity.Event{
			Type:       "controller.hibernated",
			Source:     "user",
			Actor:      ActorFrom(claims),
			Controller: name,
			Namespace:  ns,
			Cluster:    cluster,
			Message:    "hibernate triggered by " + ActorFrom(claims),
		})
	}
	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "hibernating"})
}

// handleWake handles POST /clusters/{cluster}/controllers/{ns}/{name}/wake.
// It is the authenticated request-reply counterpart to the tokenless traffic
// wake and travels on the target cluster's operator wake subject.
func (s *Server) handleWake(w http.ResponseWriter, r *http.Request, cluster, ns, name string) {
	if r.Method != http.MethodPost {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.deps.Authorizer.CanManageController(claims, s.deps.ControllerTarget(r.Context(), cluster, ns, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	if s.deps.Reconciler == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "reconciler not available")
		return
	}
	if err := s.deps.Reconciler.Wake(r.Context(), cluster, ns, name); err != nil {
		s.writeActionError(w, cluster, err)
		return
	}
	if ActorFrom(claims) != "" {
		s.notifyActivity(activity.Event{
			Type:       "controller.woken",
			Source:     "user",
			Actor:      ActorFrom(claims),
			Controller: name,
			Namespace:  ns,
			Cluster:    cluster,
			Message:    "wake triggered by " + ActorFrom(claims),
		})
	}
	s.writeJSON(w, http.StatusAccepted, map[string]string{"status": "waking"})
}

// writeActionError maps a controller action refusal to its HTTP status. The
// operator's "conflict" code (e.g. hibernate/wake against a Stopped controller)
// is a 409; anything the operator refused with another code keeps the same
// not_found/invalid/internal mapping the brood error writer uses. An action
// that got no reply from the operator of cluster goes through
// writeUnreachable.
func (s *Server) writeActionError(w http.ResponseWriter, cluster string, err error) {
	if writeUnreachable(w, ActionRequestError(cluster, err)) {
		return
	}
	var ae *controller.ActionError
	if !errors.As(err, &ae) {
		s.writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	switch ae.Code {
	case bus.CodeConflict:
		s.writeJSONError(w, http.StatusConflict, ae.Msg)
	case bus.CodeNotFound:
		s.writeJSONError(w, http.StatusNotFound, ae.Msg)
	case bus.CodeInvalid:
		s.writeJSONError(w, http.StatusBadRequest, ae.Msg)
	default:
		s.writeJSONError(w, http.StatusInternalServerError, ae.Msg)
	}
}

// handleSearch searches all resource kinds visible to the caller.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	resp, err := s.Search(r.Context(), claims, r.URL.Query().Get("q"), "")
	if errors.Is(err, ErrBroodNotConfigured) {
		s.writeClusterRefusal(w, err)
		return
	}
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "search unavailable")
		return
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// errSearchUnavailable means every search source failed: GET /search and
// the MCP search tool both answer that with a hard failure rather than
// an empty result, so a caller cannot mistake "nothing failed" for "no
// source could be reached".
var errSearchUnavailable = errors.New("search unavailable")

// Search runs one query across every resource kind the caller may read:
// the four live Kubernetes-backed kinds (controller, namespace, group,
// catalogitem) and, when the record store is wired, the three
// record-backed kinds (job, run, activity). It is the single
// implementation behind both GET /search and the MCP search tool, so the
// two surfaces cannot disagree about one caller's query.
//
// namespace, when set, narrows every kind that carries a namespace before
// the per-kind response cap runs, not after: a caller that asks for one
// namespace must not lose a match to five higher-ranked rows from another
// namespace. The group kind carries no namespace, so it stays unfiltered.
// GET /search passes the empty string; the MCP search tool passes its
// optional namespace argument.
//
// A record-store failure is logged and the three record kinds are
// omitted from the result; it never turns into errSearchUnavailable,
// which stays reserved for a total live-source failure, matching the
// rule before this change.
//
// The response also carries one read status per cluster. A failed
// controller read appears as an ok false row. A failed catalog-item
// read marks that cluster's row ok false as well, so a caller can tell
// which clusters returned incomplete results.
//
// A query that reads a source needs the brood. Without it, Search
// returns ErrBroodNotConfigured from ResolveCluster.
func (s *Server) Search(ctx context.Context, claims *auth.Claims, rawQuery, namespace string) (SearchResponse, error) {
	q := strings.ToLower(strings.TrimSpace(rawQuery))
	results := make([]SearchResult, 0, 20)
	if q == "" {
		return SearchResponse{Items: []SearchResult{}, Clusters: []ClusterFanoutStatus{}}, nil
	}
	if s.deps.Authorizer == nil {
		return SearchResponse{Items: []SearchResult{}, Clusters: []ClusterFanoutStatus{}}, nil
	}

	if _, err := ResolveCluster(ctx, s.deps.Brood, ""); err != nil {
		return SearchResponse{}, err
	}
	controllers, statuses, err := s.deps.Brood.ListAll(ctx, namespace, "")
	if err != nil {
		s.deps.Logger.Error("search controller fan-out failed", "error", err)
		return SearchResponse{}, errSearchUnavailable
	}
	fanout := append(make([]ClusterFanoutStatus, 0, len(statuses)), statuses...)
	for _, status := range statuses {
		if !status.OK {
			s.deps.Logger.Warn("search cluster unavailable", "cluster", status.Name, "error", status.Error)
		}
	}
	namespaces := make(map[string]SearchResult)
	for _, row := range controllers {
		c := row.CR
		if c == nil || !s.deps.Authorizer.CanReadController(claims, rbac.ObjectTarget(c)) {
			continue
		}
		if searchMatch(q, c.Name, c.Namespace, row.Cluster, "") {
			results = append(results, SearchResult{Type: "controller", Cluster: row.Cluster, Namespace: c.Namespace, Name: c.Name, Link: searchControllerLink(row.Cluster, c.Namespace, c.Name)})
		}
		if strings.Contains(strings.ToLower(c.Namespace), q) {
			key := row.Cluster + "\x00" + c.Namespace
			namespaces[key] = SearchResult{Type: "namespace", Cluster: row.Cluster, Namespace: c.Namespace, Name: c.Namespace, Link: "/controllers?cluster=" + url.QueryEscape(row.Cluster) + "&namespace=" + url.QueryEscape(c.Namespace)}
		}
	}
	results = append(results, mapSearchResults(namespaces)...)

	if s.deps.Authorizer.IsAdmin(claims) {
		groups, groupErr := crdstore.List[v1alpha1.Group](ctx, s.deps.Store, "", "")
		if groupErr != nil {
			s.deps.Logger.Warn("search groups failed", "error", groupErr)
		} else {
			for _, group := range groups {
				if searchMatch(q, group.Name, "", "", group.Spec.DisplayName) {
					results = append(results, SearchResult{Type: "group", Name: group.Name, Description: group.Spec.DisplayName, Link: "/access/groups?query=" + url.QueryEscape(group.Name)})
				}
			}
		}
	}

	if s.deps.Authorizer.CanReadCatalogItems(claims) && s.deps.ConfigBrood != nil {
		clusters, clusterErr := s.deps.Brood.Clusters(ctx)
		if clusterErr != nil {
			s.deps.Logger.Warn("search catalog clusters failed", "error", clusterErr)
			// The cluster list is unknown, so no catalog read ran for
			// any cluster. Every row already in the response is incomplete.
			for _, row := range append([]ClusterFanoutStatus{}, fanout...) {
				markClusterIncomplete(&fanout, row.Name, "catalog items: "+clusterErr.Error())
			}
		} else {
			succeeded := 0
			for _, cluster := range clusters {
				rawItems, listErr := s.deps.ConfigBrood.ListCatalogItems(ctx, cluster.Name, namespace, CatalogItemFilter{})
				if listErr != nil {
					s.deps.Logger.Warn("search catalog cluster failed", "cluster", cluster.Name, "error", listErr)
					markClusterIncomplete(&fanout, cluster.Name, "catalog items: "+listErr.Error())
					continue
				}
				succeeded++
				keep := s.deps.Authorizer.ConfigReadFilter(claims, "catalogitems", clusterOperatorNamespace(clusters, cluster.Name, s.deps.Brood.LocalCluster(), s.deps.OperatorNamespace))
				for _, raw := range rawItems {
					var item bus.CatalogItemSummary
					if json.Unmarshal(raw, &item) != nil || !keep(item.Namespace) || !searchMatch(q, item.Name, "", "", item.Description) {
						continue
					}
					results = append(results, SearchResult{Type: "catalogitem", Cluster: cluster.Name, Namespace: item.Namespace, Name: item.Name, Description: item.Description, Link: "/catalog/items/" + url.PathEscape(item.Namespace) + "/" + url.PathEscape(item.Name) + "?cluster=" + url.QueryEscape(cluster.Name)})
				}
			}
			if len(clusters) > 0 && succeeded == 0 {
				return SearchResponse{}, errSearchUnavailable
			}
		}
	}

	if s.deps.RecordStore != nil {
		results = append(results, s.searchRecords(ctx, claims, q, namespace)...)
	}

	items := rankSearchResults(results, q)
	if items == nil {
		items = []SearchResult{}
	}
	return SearchResponse{Items: items, Clusters: fanout}, nil
}

// markClusterIncomplete records a failed catalog-item read on the
// cluster's row. A row that already reads ok gains ok false and the
// message. A row that already failed keeps its message and gains the
// new one after a semicolon. A cluster with no row gets one.
func markClusterIncomplete(rows *[]ClusterFanoutStatus, name, msg string) {
	for i := range *rows {
		if (*rows)[i].Name != name {
			continue
		}
		row := &(*rows)[i]
		if row.OK {
			row.OK = false
			row.Error = msg
		} else {
			row.Error += "; " + msg
		}
		return
	}
	*rows = append(*rows, ClusterFanoutStatus{Name: name, OK: false, Error: msg})
}

// SearchResponse is the body of GET /search and the MCP search tool.
// Items holds the matches. Clusters holds one read status per cluster
// that a search read. Both fields are always non-nil.
type SearchResponse struct {
	Items    []SearchResult        `json:"items"`
	Clusters []ClusterFanoutStatus `json:"clusters"`
}

// SearchResult is one row of a search response: GET /search's "items"
// envelope and the MCP search tool's output share this shape, so the two
// surfaces answer one query the same way.
type SearchResult struct {
	Type        string `json:"type"`
	Cluster     string `json:"cluster,omitempty"`
	Namespace   string `json:"namespace,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Link        string `json:"link"`
}

func searchControllerLink(cluster, namespace, name string) string {
	return "/controllers/" + url.PathEscape(cluster) + "/" + url.PathEscape(namespace) + "/" + url.PathEscape(name)
}

// searchJobLink builds a "job" search result's link. tenant is the
// resolved tenant segment TenantRefFromRow derives from the row's tenant
// column, not the raw tenant value.
func searchJobLink(tenant, jobPath string) string {
	return "/pipelines/" + url.PathEscape(tenant) + "/" + url.PathEscape(jobPath)
}

// searchRunLink builds a "run" search result's link, the job link plus
// the run identity.
func searchRunLink(tenant, jobPath, runID string) string {
	return searchJobLink(tenant, jobPath) + "/" + url.PathEscape(runID)
}

// searchActivityLink builds an "activity" search result's link: the
// activity view, filtered to the fields that select the event.
func searchActivityLink(e activity.Event) string {
	v := url.Values{}
	if e.Cluster != "" {
		v.Set("cluster", e.Cluster)
	}
	if e.Controller != "" {
		v.Set("controller", e.Namespace+"/"+e.Controller)
	} else if e.Namespace != "" {
		v.Set("namespace", e.Namespace)
	}
	if e.Type != "" {
		v.Set("type", e.Type)
	}
	if e.Actor != "" {
		v.Set("actor", e.Actor)
	}
	return "/activity?" + v.Encode()
}

// runSearchDescription summarizes a run search row's build number and
// branch, when either is present, for the result's Description field.
func runSearchDescription(run recordstore.RunSearchResult) string {
	var parts []string
	if run.BuildNumber != nil {
		parts = append(parts, fmt.Sprintf("#%d", *run.BuildNumber))
	}
	if run.Branch != nil && *run.Branch != "" {
		parts = append(parts, *run.Branch)
	}
	return strings.Join(parts, " · ")
}

// searchRecords returns the three record-backed search results — job,
// run, and activity — matching q. It logs and returns nil on a
// record-store failure, which the caller appends as zero extra results
// rather than treating as errSearchUnavailable.
//
// namespace, when set, reaches the record store as SearchQuery.Namespace:
// every kind's SQL query ANDs an exact-namespace match onto its own
// admission clause, so the per-kind row cap applies only to that
// namespace's rows. A namespace filter applied after the query, instead
// of inside it, would let rows from another namespace that a tenant
// grant admits occupy the fetched-row slots a matching row for the
// requested namespace needs.
//
// The "job" and "run" queries also carry the caller's tenant grants
// (Tenants) and namespace grants (JobRunNamespaces): a tenant-scoped
// pipelines:read grant carries no controllers:read, so the D5 scope
// alone would never admit that row (ruling y). Tenants unions
// Resolver.TenantGrants (which enumerates existing Tenant objects) with
// every tenant name in the caller's scope-partitioned bindings, so a
// tenant-scoped binding still contributes its tenant name even when the
// Tenant it names has been deleted. A cluster-wide binding's role never
// appears in either Tenants or the D5 scope (a cluster-wide binding
// names no tenant, and the D5 scope reflects controllers:read, not
// pipelines:read), so AllTenants carries that case directly from
// perms.Global.
func (s *Server) searchRecords(ctx context.Context, claims *auth.Claims, q, namespace string) []SearchResult {
	perms := s.deps.Authorizer.EffectivePermissions(claims)
	scope := s.deps.Authorizer.ActivityScope(claims)
	query := recordstore.SearchQuery{
		Query:            q,
		Scope:            scope,
		Tenants:          tenantGrantNames(perms),
		Namespace:        namespace,
		AllTenants:       rbac.GrantsPipelinesVerb(perms.Global),
		JobRunNamespaces: jobRunNamespaces(scope, perms),
	}
	found, err := s.deps.RecordStore.SearchRecords(ctx, query)
	if err != nil {
		s.deps.Logger.Error("search record store failed", "error", err)
		return nil
	}

	var out []SearchResult
	for _, j := range found.Jobs {
		ref, refErr := TenantRefFromRow(j.Cluster, j.Namespace, j.Cell, j.Tenant)
		if refErr != nil || !s.deps.Authorizer.CanReadPipeline(claims, ref, j.JobPath) {
			continue
		}
		out = append(out, SearchResult{Type: "job", Cluster: j.Cluster, Namespace: j.Namespace, Name: j.JobPath, Link: searchJobLink(ref.TenantName, j.JobPath)})
	}
	for _, run := range found.Runs {
		createdAt, _ := recordstore.RunIDCreatedAt(run.RunID)
		if !s.canReadRun(claims, run.Tenant, run.JobPath, createdAt) {
			continue
		}
		runRef, refErr := TenantRefFromRow(run.Cluster, run.Namespace, run.Cell, run.Tenant)
		if refErr != nil {
			continue
		}
		out = append(out, SearchResult{Type: "run", Cluster: run.Cluster, Namespace: run.Namespace, Name: run.JobPath, Description: runSearchDescription(run), Link: searchRunLink(runRef.TenantName, run.JobPath, run.RunID)})
	}
	for _, e := range found.Activity {
		if !s.deps.Authorizer.CanReadActivityEvent(claims, e, s.deps.ActivityLocalCluster()) {
			continue
		}
		out = append(out, SearchResult{Type: "activity", Cluster: e.Cluster, Namespace: e.Namespace, Name: e.Message, Description: e.Type, Link: searchActivityLink(e)})
	}
	return out
}

// tenantGrantNames returns the deduped set of tenant names perms grants a
// pipelines capability on. It unions two sources: perms.Tenants (every
// grant Resolver.TenantGrants found by enumerating live Tenant objects),
// and every tenant name named in perms.Scopes whose scope's capabilities
// hold a pipelines verb. TenantGrants alone omits a tenant-scoped binding
// whose Tenant has been deleted, even though CanReadRun's binding path
// still authorizes the rows that binding grants; the second source keeps
// that tenant name in the record-store pushdown (ruling y) regardless.
func tenantGrantNames(perms rbac.PermissionScopes) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
	}
	for _, c := range perms.Tenants {
		add(c.Tenant)
	}
	for _, sc := range perms.Scopes {
		if !rbac.GrantsPipelinesVerb(sc.Capabilities) {
			continue
		}
		for _, t := range sc.Tenants {
			add(t.Name)
		}
	}
	return out
}

// jobRunNamespaces returns the deduped namespace list the "job" and
// "run" record-store queries push down (ruling y): scope's own
// Namespaces (kept for parity with a controllers:read namespace grant,
// a safe over-admission the caller's per-row check still gates), unioned
// with every namespace in the caller's scope-partitioned bindings whose
// capabilities hold a pipelines verb and whose Tenants list is empty. A
// scope with a non-empty Tenants list is already carried through
// tenantGrantNames, and a controllerSelector-scoped binding's Namespaces
// list is always empty, so neither needs a separate exclusion check.
func jobRunNamespaces(scope activity.Scope, perms rbac.PermissionScopes) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(ns string) {
		if ns == "" || seen[ns] {
			return
		}
		seen[ns] = true
		out = append(out, ns)
	}
	for _, ns := range scope.Namespaces {
		add(ns)
	}
	for _, sc := range perms.Scopes {
		if len(sc.Tenants) > 0 || !rbac.GrantsPipelinesVerb(sc.Capabilities) {
			continue
		}
		for _, ns := range sc.Namespaces {
			add(ns)
		}
	}
	return out
}

func searchMatch(q, name, namespace, cluster, description string) bool {
	return strings.Contains(strings.ToLower(name), q) || strings.Contains(strings.ToLower(namespace), q) || strings.Contains(strings.ToLower(cluster), q) || strings.Contains(strings.ToLower(description), q)
}

func mapSearchResults(items map[string]SearchResult) []SearchResult {
	results := make([]SearchResult, 0, len(items))
	for _, item := range items {
		results = append(results, item)
	}
	return results
}

func rankSearchResults(items []SearchResult, q string) []SearchResult {
	kindOrder := map[string]int{"controller": 0, "namespace": 1, "group": 2, "catalogitem": 3, "job": 4, "run": 5, "activity": 6}
	rank := func(item SearchResult) int {
		name := strings.ToLower(item.Name)
		switch {
		case name == q:
			return 0
		case strings.HasPrefix(name, q):
			return 1
		case strings.Contains(name, q):
			return 2
		default:
			return 3
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if kindOrder[items[i].Type] != kindOrder[items[j].Type] {
			return kindOrder[items[i].Type] < kindOrder[items[j].Type]
		}
		if rank(items[i]) != rank(items[j]) {
			return rank(items[i]) < rank(items[j])
		}
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})
	counts := make(map[string]int)
	out := make([]SearchResult, 0, 20)
	for _, item := range items {
		if counts[item.Type] < 5 {
			out = append(out, item)
			counts[item.Type]++
		}
	}
	return out
}

// handleActivity returns recent activity events.
func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.deps.Backfill == nil {
		s.writeJSON(w, http.StatusOK, activity.Page{Items: []activity.Event{}, RetentionMode: "off"})
		return
	}
	// Deny-by-default when the authorizer is not wired.
	if s.deps.Authorizer == nil {
		mode, days := s.deps.Backfill.Retention()
		s.writeJSON(w, http.StatusOK, activity.Page{Items: []activity.Event{}, RetentionMode: mode, RetentionDays: days})
		return
	}
	query, err := parseActivityQuery(r)
	if err != nil {
		s.writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	query.Scope = s.deps.Authorizer.ActivityScope(claims)
	query.Authorize = func(e activity.Event) bool {
		return s.deps.Authorizer.CanReadActivityEvent(claims, e, s.deps.ActivityLocalCluster())
	}
	page, err := s.deps.Backfill.Query(r.Context(), query)
	if err != nil {
		if errors.Is(err, activity.ErrInvalidCursor) {
			s.writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, activity.ErrCursorExpired) {
			s.writeJSONError(w, http.StatusGone, err.Error())
			return
		}
		if errors.Is(err, recordstore.ErrUnavailable) {
			s.writeRecordStoreUnreachable(w)
			return
		}
		s.deps.Logger.Error("activity backfill failed", "error", err)
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load activity"})
		return
	}
	if page.Items == nil {
		page.Items = []activity.Event{}
	}
	s.writeJSON(w, http.StatusOK, page)
}

// parseActivityQuery checks the request syntax only. It never reads the
// record store, so the live stream does not depend on the store.
func parseActivityQuery(r *http.Request) (activity.Query, error) {
	v := r.URL.Query()
	q := activity.Query{Cursor: v.Get("cursor"), Cluster: v.Get("cluster"), Controller: v.Get("controller"), Namespace: v.Get("namespace"), Source: v.Get("source"), Severity: v.Get("severity"), Actor: strings.TrimSpace(v.Get("actor")), Type: v.Get("type")}
	if raw := v.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 250 {
			return q, fmt.Errorf("limit must be between 1 and 250")
		}
		q.Limit = n
	}
	for raw, target := range map[string]**time.Time{"start": &q.Start, "end": &q.End} {
		if value := v.Get(raw); value != "" {
			parsed, err := time.Parse(time.RFC3339, value)
			if err != nil {
				return q, fmt.Errorf("%s must be RFC3339", raw)
			}
			*target = &parsed
		}
	}
	if q.Start != nil && q.End != nil && !q.Start.Before(*q.End) {
		return q, fmt.Errorf("start must be before end")
	}
	valid := func(value string, allowed ...string) bool {
		if value == "" {
			return true
		}
		return slices.Contains(allowed, value)
	}
	if !valid(q.Source, "operator", "mite", "jenkins", "user", "api", "mcp", "assistant", "tenant_agent") || !valid(q.Severity, "info", "warning", "error") {
		return q, fmt.Errorf("invalid activity filter")
	}
	switch v.Get("excludeRoutineSignIns") {
	case "", "false":
	case "true":
		q.ExcludeRoutineSignIns = true
	default:
		return q, fmt.Errorf("excludeRoutineSignIns must be true or false")
	}
	switch v.Get("excludeBuildEvents") {
	case "", "false":
	case "true":
		q.ExcludeBuildEvents = true
	default:
		return q, fmt.Errorf("excludeBuildEvents must be true or false")
	}
	switch v.Get("excludeRoutineEvents") {
	case "", "false":
	case "true":
		q.ExcludeRoutineEvents = true
	default:
		return q, fmt.Errorf("excludeRoutineEvents must be true or false")
	}
	return q, nil
}

// handleBroodStreamSSE serves the brood-wide SSE stream (mite connect/
// disconnect/heartbeat/snapshot plus the global activity feed across every
// controller in every namespace). Gated on CanReadGlobalActivity, the
// "no-controller-scope, global feed" rule. The stream closes when the reader
// loses that grant. The activity stream
// (handleActivityStream) carries only activity events, so brood telemetry
// is reachable only through this stream.
func (s *Server) handleBroodStreamSSE(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.deps.Authorizer.CanReadGlobalActivity(claims) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	if s.deps.Broadcaster == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "SSE not available")
		return
	}
	w, r, stop := s.watchGrant(w, r, "brood stream", func(context.Context) grantDecision {
		return grantOf(s.deps.Authorizer.CanReadGlobalActivity(claims))
	})
	defer stop()
	sse.HandleBroodStream(s.deps.Broadcaster)(w, r)
}

// handleActivityStream serves a live SSE stream of activity events.
func (s *Server) handleActivityStream(w http.ResponseWriter, r *http.Request) {
	// Parse first, so a bad request answers 400 even when the fan-out is down.
	filter, err := parseActivityQuery(r)
	if err != nil {
		s.writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.deps.Broadcaster == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "broadcaster not available")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeJSONError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// The stream closes at end: the endC timer below ends the loop. Matches
	// drops each event at or after end, so no late event is sent.
	// A stream whose end has passed sends the headers and closes at once.
	// It takes no fan-out subscription. A nil endC never fires.
	var endC <-chan time.Time
	if filter.End != nil {
		wait := time.Until(*filter.End)
		if wait <= 0 {
			w.WriteHeader(http.StatusOK)
			flusher.Flush()
			return
		}
		endTimer := time.NewTimer(wait)
		defer endTimer.Stop()
		endC = endTimer.C
	}

	// Capture authorization context at connection time. Claims are fixed
	// for the lifetime of the connection; the Authorizer (informer-backed)
	// is re-evaluated per event for role-change reactivity.
	claims := auth.ClaimsFromContext(r.Context())
	authz := s.deps.Authorizer

	// The stream subscribes to every event. Matches applies the parsed
	// filter, controller included, to each event below.
	ch := s.deps.Broadcaster.SubscribeAll()
	defer s.deps.Broadcaster.Unsubscribe("*", ch)

	// Send the headers now so the client sees the stream open before the
	// first event or keepalive ping arrives.
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	keepalive := time.NewTicker(30 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-endC:
			return
		case <-keepalive.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		case record, ok := <-ch:
			if !ok {
				return
			}
			// The activity stream carries only activity.Event records. Brood
			// telemetry on the same fan-out key goes to /stream/brood only.
			e, isEvent := record.Data.(activity.Event)
			if !isEvent {
				continue
			}
			// Per-event authorization: skip events the caller is not
			// allowed to see. Deny-by-default when authorizer is nil.
			if !s.isAuthorizedActivityEvent(claims, authz, e) {
				continue
			}
			if !activity.Matches(e, filter) {
				continue
			}
			js, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: activity\ndata: %s\n\n", js)
			flusher.Flush()
		}
	}
}

// isAuthorizedActivityEvent reports whether the caller may see the activity
// event e. Returns false when the authorizer is nil (deny-by-default).
func (s *Server) isAuthorizedActivityEvent(claims *auth.Claims, authz *Authorizer, e activity.Event) bool {
	if authz == nil {
		return false
	}
	return authz.CanReadActivityEvent(claims, e, s.deps.ActivityLocalCluster())
}

// ---------------------------------------------------------------------------
// Controller CRUD handlers
// ---------------------------------------------------------------------------

// handleCreateController handles POST /controllers/{ns}.
// The body is a K8s-style JSON object with apiVersion, kind, metadata, and spec.
// createControllerRequest wraps a Controller with an optional inline bundle spec.
type createControllerRequest struct {
	v1alpha1.Controller
	Bundle *v1alpha1.ComposedBundleSpec `json:"bundle,omitempty"`
}

// handlePreflightController handles POST /controllers/{ns}/preflight.
func (s *Server) handlePreflightController(w http.ResponseWriter, r *http.Request, cluster, namespace string) {
	ctx := r.Context()

	var req createControllerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Name == "" {
		s.writeJSONError(w, http.StatusBadRequest, "metadata.name is required")
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanCreateController(claims, namespace, req.Name) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	req.Namespace = namespace

	// The ingress rules for create (path-mode locality and dashboard-host
	// equality) live in the BFF's ValidateIngress — the operator-side preflight
	// cannot see DashboardHost — so mirror them here as a check. Otherwise
	// preflight passes green for a draft handleCreateController will 400.
	// Only emitted when the draft configures ingress at all, so the check list
	// reflects what was actually validated.
	var ingressChecks []preflight.Check
	if req.Spec.IngressSpec != nil {
		check := preflight.Check{ID: "ingress-mode", Status: "pass", Message: "ingress mode ok"}
		if serr := s.controllerSvc().ValidateIngress(req.Spec.IngressSpec, true, cluster, req.Name, v1alpha1.IsHeadless(&req.Controller)); serr != nil {
			check = preflight.Check{ID: "ingress-mode", Status: "fail", Message: serr.Message}
		}
		ingressChecks = append(ingressChecks, check)
	}

	crJSON, _ := json.Marshal(req.Controller)
	var bundleJSON json.RawMessage
	if req.Bundle != nil {
		bundleJSON, _ = json.Marshal(req.Bundle)
	}
	checks, err := s.deps.Brood.Preflight(ctx, cluster, ControllersCreateArgs{Namespace: namespace, Controller: crJSON, Bundle: bundleJSON})
	if err != nil {
		s.deps.Logger.Error("preflight via brood failed", "cluster", cluster, "namespace", namespace, "name", req.Name, "error", err)
		writeBroodErrorChecks(w, err, checks)
		return
	}
	if checks == nil {
		checks = []bus.Check{}
	}
	for _, c := range ingressChecks {
		checks = append(checks, bus.Check(c))
	}
	s.writeJSON(w, http.StatusOK, map[string]interface{}{"checks": checks})
}

// handleRenderController handles POST /controllers/{ns}/render.
func (s *Server) handleRenderController(w http.ResponseWriter, r *http.Request, cluster, namespace string) {
	ctx := r.Context()

	var req createControllerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Name == "" {
		s.writeJSONError(w, http.StatusBadRequest, "metadata.name is required")
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanCreateController(claims, namespace, req.Name) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	req.Namespace = namespace

	// Apply server-side defaults only when target == local cluster.
	if cluster == s.deps.Brood.LocalCluster() {
		defaults, _ := crdstore.Get[v1alpha1.ProvisioningDefaults](ctx, s.deps.Store, "varroa-defaults", "")
		if req.Spec.Version == "" && defaults != nil {
			req.Spec.Version = defaults.Spec.DefaultVersion
		}
		if req.Spec.Resources == nil && defaults != nil {
			req.Spec.Resources = &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{},
			}
			if defaults.Spec.DefaultCPU != "" {
				req.Spec.Resources.Requests[corev1.ResourceCPU] = resource.MustParse(defaults.Spec.DefaultCPU)
			}
			if defaults.Spec.DefaultMemory != "" {
				req.Spec.Resources.Requests[corev1.ResourceMemory] = resource.MustParse(defaults.Spec.DefaultMemory)
			}
		}
		if req.Spec.Resources != nil && defaults != nil {
			if _, ok := req.Spec.Resources.Requests[corev1.ResourceCPU]; !ok && defaults.Spec.DefaultCPU != "" {
				if req.Spec.Resources.Requests == nil {
					req.Spec.Resources.Requests = corev1.ResourceList{}
				}
				req.Spec.Resources.Requests[corev1.ResourceCPU] = resource.MustParse(defaults.Spec.DefaultCPU)
			}
			if _, ok := req.Spec.Resources.Requests[corev1.ResourceMemory]; !ok && defaults.Spec.DefaultMemory != "" {
				if req.Spec.Resources.Requests == nil {
					req.Spec.Resources.Requests = corev1.ResourceList{}
				}
				req.Spec.Resources.Requests[corev1.ResourceMemory] = resource.MustParse(defaults.Spec.DefaultMemory)
			}
		}
		if req.Spec.Persistence == nil && defaults != nil && defaults.Spec.DefaultStorage != "" {
			req.Spec.Persistence = &v1alpha1.PersistenceSpec{Size: defaults.Spec.DefaultStorage}
		}
		if (req.Spec.IngressSpec == nil || req.Spec.IngressSpec.Mode == "" || req.Spec.IngressSpec.Mode == "subdomain") &&
			(req.Spec.IngressSpec == nil || req.Spec.IngressSpec.Host == "") &&
			defaults != nil && defaults.Spec.RootDomain != "" {
			if req.Spec.IngressSpec == nil {
				req.Spec.IngressSpec = &v1alpha1.IngressSpec{}
			}
			req.Spec.IngressSpec.Host = req.Name + "." + defaults.Spec.RootDomain
		}
	}

	// Marshal the controller to YAML.
	crBytes, err := yaml.Marshal(req.Controller)
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, "failed to marshal controller")
		return
	}

	out := string(crBytes)

	// If inline bundle present, marshal it too.
	if req.Bundle != nil {
		cb := v1alpha1.ComposedBundle{
			ObjectMeta: metav1.ObjectMeta{Name: req.Name + "-bundle", Namespace: namespace},
			Spec:       *req.Bundle,
		}
		cb.APIVersion = "varroa.dev/v1alpha1"
		cb.Kind = "ComposedBundle"
		cbBytes, err := yaml.Marshal(cb)
		if err != nil {
			s.writeJSONError(w, http.StatusInternalServerError, "failed to marshal bundle")
			return
		}
		out += "\n---\n" + string(cbBytes)
	}

	w.Header().Set("Content-Type", "application/yaml")
	w.Write([]byte(out))
}

func (s *Server) handleCreateController(w http.ResponseWriter, r *http.Request, cluster, namespace string) {
	ctx := r.Context()

	var req createControllerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	cr := &req.Controller
	if cr.Name == "" {
		s.writeJSONError(w, http.StatusBadRequest, "metadata.name is required")
		return
	}

	// Validate ingress rules — path mode only when creating on local cluster.
	if serr := s.controllerSvc().ValidateIngress(cr.Spec.IngressSpec, true, cluster, cr.Name, v1alpha1.IsHeadless(cr)); serr != nil {
		s.writeServiceError(w, serr)
		return
	}

	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanCreateController(claims, namespace, cr.Name) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	cr.Namespace = namespace
	cr.APIVersion = "varroa.dev/v1alpha1"
	cr.Kind = "Controller"

	// Validate existing bundle reference with exact-namespace resolution.
	// ComposedBundles are cluster-local (D6): only check the local API when
	// the create targets this cluster — the target cluster's operator
	// validates remote refs authoritatively (CommandCRUD.HandleCreate).
	if cluster == s.deps.Brood.LocalCluster() {
		if serr := s.controllerSvc().ValidateBundleRef(ctx, cr.Spec.ComposedBundleRef, namespace); serr != nil {
			s.writeServiceError(w, serr)
			return
		}
	}

	// Route via Brood for ALL clusters (uniform mutation). The local
	// direct-apply fallback is gone: multicluster-control-plane requires local
	// mutations to transit operator.<local>.controllers.create like every
	// other cluster, and cmd/bff wires Brood unconditionally and exits on a
	// bus-connect failure — so this branch is the only production path.
	crJSON, _ := json.Marshal(cr)
	var bundleJSON json.RawMessage
	if req.Bundle != nil {
		bundleJSON, _ = json.Marshal(req.Bundle)
	}
	created, checks, err := s.deps.Brood.Create(ctx, cluster, ControllersCreateArgs{Namespace: namespace, Controller: crJSON, Bundle: bundleJSON})
	if err != nil {
		s.deps.Logger.Error("create controller via brood failed", "cluster", cluster, "namespace", namespace, "name", cr.Name, "error", err)
		writeBroodErrorChecks(w, err, checks)
		return
	}
	if ActorFrom(claims) != "" {
		s.notifyActivity(activity.Event{
			Type:       "controller.created",
			Source:     "user",
			Actor:      ActorFrom(claims),
			Controller: cr.Name,
			Namespace:  namespace,
			Cluster:    cluster,
			Message:    fmt.Sprintf("controller %s/%s created by %s", namespace, cr.Name, ActorFrom(claims)),
		})
	}
	s.writeJSON(w, http.StatusCreated, s.controllerDetail(ctx, created, cluster))
}

// handleDeleteController handles DELETE /controllers/{ns}/{name}.
func (s *Server) handleDeleteController(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	ctx := r.Context()

	claims := auth.ClaimsFromContext(r.Context())
	if !s.deps.Authorizer.CanDeleteController(claims, s.deps.ControllerTarget(r.Context(), cluster, namespace, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	if err := s.deps.Brood.Delete(ctx, cluster, namespace, name); err != nil {
		if !isNotFound(err) {
			s.deps.Logger.Error("delete controller failed", "cluster", cluster, "namespace", namespace, "name", name, "error", err)
		}
		writeBroodError(w, err)
		return
	}

	// Emit activity event.
	if claims != nil {
		s.notifyActivity(activity.Event{
			Type:       "controller.deleted",
			Source:     "user",
			Actor:      ActorFrom(claims),
			Controller: name,
			Namespace:  namespace,
			Cluster:    cluster,
			Message:    fmt.Sprintf("controller %s/%s deleted by %s", namespace, name, ActorFrom(claims)),
		})
	}

	s.writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// handleUpdateController handles PATCH /controllers/{ns}/{name}.
// Uses server-side apply (SSA) with field-manager conflict detection.
func (s *Server) handleUpdateController(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	ctx := r.Context()

	// Parse ?force=true for conflict override.
	force := r.URL.Query().Get("force") == "true"

	// Decode the patch up front so the "manage" permission can be scoped to
	// the admin-control surface (power/ingress) only.
	var patch map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	// N5: Only the "spec" top-level key is allowed in patches.
	for k := range patch {
		if k != "spec" {
			s.writeJSONError(w, http.StatusBadRequest, "patch may only contain spec")
			return
		}
	}

	claims := auth.ClaimsFromContext(r.Context())

	// "update" authorizes any patch to the Controller. "manage" is narrower: it
	// only authorizes patches limited to spec.powerState / spec.ingressSpec, so
	// an operator with manage-but-not-update cannot rewrite version, resources,
	// bundles, etc. via this generic endpoint.
	target := s.deps.ControllerTarget(r.Context(), cluster, namespace, name)
	if !s.deps.Authorizer.CanUpdateController(claims, target) {
		if !s.deps.Authorizer.CanManageController(claims, target) || !patchWithinManageScope(patch) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
	}

	// Route via Brood for all clusters (uniform mutation). The local
	// direct-apply fallback is gone: multicluster-control-plane requires local
	// mutations to transit the operator like every other cluster.
	patchJSON, _ := json.Marshal(patch)
	updated, checks, unapplied, err := s.deps.Brood.Update(ctx, cluster, namespace, name, patchJSON, "varroa-ui", force)
	if err != nil {
		s.deps.Logger.Error("patch controller via brood failed", "cluster", cluster, "namespace", namespace, "name", name, "error", err)
		var fe *BroodError
		if errors.As(err, &fe) && len(fe.Conflicts) > 0 {
			writeBroodErrorConflicts(w, err, fe.Conflicts)
		} else {
			// The patch 409 declares no checks, so only an invalid refusal keeps them.
			if fe == nil || fe.Code != bus.CodeInvalid {
				checks = nil
			}
			writeBroodErrorChecks(w, err, checks)
		}
		return
	}
	detail := s.controllerDetail(ctx, updated, cluster)
	detail.UnappliedRemovals = unapplied
	s.writeJSON(w, http.StatusOK, detail)
}

// manageScopeIngressFields are the ingressSpec subfields the "manage"
// permission may set. annotations/ingressClassName are policy-bearing knobs
// (ingress-controller behavior, cert-manager integration, snippet injection)
// applied verbatim to the live Ingress object, so changing them requires the
// broader "update" permission even though the rest of ingressSpec is
// manage-scoped.
var manageScopeIngressFields = map[string]bool{
	"host":          true,
	"mode":          true,
	"tlsSecretName": true,
}

// patchWithinManageScope reports whether a controller merge-patch only touches
// fields the "manage" permission is allowed to change: spec.powerState and the
// manage-scoped subset of spec.ingressSpec (see manageScopeIngressFields).
// Identity fields (apiVersion/kind) are tolerated since the merge ignores
// them. Any other top-level key (including metadata) or any other spec field
// requires the broader "update" permission.
func patchWithinManageScope(patch map[string]interface{}) bool {
	for k, v := range patch {
		switch k {
		case "apiVersion", "kind":
			// identity fields, ignored by the merge
		case "spec":
			spec, ok := v.(map[string]interface{})
			if !ok {
				return false
			}
			for sk, sv := range spec {
				switch sk {
				case "powerState":
				case "ingressSpec":
					if sv == nil {
						continue
					}
					ingressSpec, ok := sv.(map[string]interface{})
					if !ok {
						return false
					}
					for isk := range ingressSpec {
						if !manageScopeIngressFields[isk] {
							return false
						}
					}
				default:
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// k8sErrorToHTTP maps Kubernetes API errors to appropriate HTTP status codes.
func k8sErrorToHTTP(err error) int {
	if k8serrors.IsNotFound(err) {
		return http.StatusNotFound
	}
	if k8serrors.IsAlreadyExists(err) || k8serrors.IsConflict(err) {
		return http.StatusConflict
	}
	if k8serrors.IsInvalid(err) || k8serrors.IsBadRequest(err) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.deps.Logger.Error("JSON encode error", "error", err)
	}
}

func (s *Server) writeJSONError(w http.ResponseWriter, status int, msg string) {
	s.writeJSON(w, status, map[string]string{"error": msg})
}

// writeBroodError maps a BroodError to its HTTP status per §2.1 and
// ErrClusterUnreachable through writeUnreachable.
func writeBroodError(w http.ResponseWriter, err error) {
	writeBroodErrorChecks(w, err, nil)
}

// writeBroodErrorChecks is writeBroodError carrying the target cluster's
// preflight checks (controller create, preflight, and patch) so callers see
// WHICH check failed — the contract's "remote preflight failure returns
// target-cluster checks" scenario. The patch 409 schema declares no checks,
// so the operator attaches checks to a patch refusal only with the code invalid.
func writeBroodErrorChecks(w http.ResponseWriter, err error, checks []bus.Check) {
	body := func(msg string) map[string]interface{} {
		out := map[string]interface{}{"error": msg}
		if len(checks) > 0 {
			out["checks"] = checks
		}
		return out
	}
	var fe *BroodError
	if errors.As(err, &fe) {
		switch fe.Code {
		case bus.CodeNotFound:
			writeJSON(w, http.StatusNotFound, body(fe.Msg))
		case bus.CodeConflict:
			writeJSON(w, http.StatusConflict, body(fe.Msg))
		case bus.CodeDraining:
			writeJSON(w, http.StatusConflict, body(fe.Msg))
		case bus.CodeInvalid:
			writeJSON(w, http.StatusBadRequest, body(fe.Msg))
		default:
			writeJSON(w, http.StatusInternalServerError, body(fe.Msg))
		}
		return
	}
	if writeUnreachable(w, err) {
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

// writeBroodErrorConflicts is writeBroodError carrying SSA field conflicts
// so the caller sees WHICH fields are in conflict. Mapped to 409 Conflict.
func writeBroodErrorConflicts(w http.ResponseWriter, err error, conflicts []bus.FieldConflict) {
	msg := err.Error()
	body := map[string]interface{}{
		"error":     msg,
		"conflicts": conflicts,
	}
	writeJSON(w, http.StatusConflict, body)
}

// requireLocalCluster checks if the given cluster is the local cluster.
// If not, it writes a 501 response for the given operation and returns false.
func (s *Server) requireLocalCluster(w http.ResponseWriter, cluster, op string) bool {
	if cluster != s.deps.Brood.LocalCluster() {
		s.writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": op + " is not available for remote clusters",
		})
		return false
	}
	return true
}

// itemsEnvelope wraps a list in the uniform {"items": [...]} collection
// envelope (N6), guaranteeing items is never null: a nil slice (or nil
// interface) marshals as [] instead.
func itemsEnvelope(list interface{}) map[string]interface{} {
	if list == nil {
		return map[string]interface{}{"items": []interface{}{}}
	}
	if rv := reflect.ValueOf(list); rv.Kind() == reflect.Slice && rv.IsNil() {
		return map[string]interface{}{"items": []interface{}{}}
	}
	return map[string]interface{}{"items": list}
}

// writeK8sError logs and writes a Kubernetes API error as JSON.
func (s *Server) writeK8sError(w http.ResponseWriter, err error) {
	s.deps.Logger.Error("kubernetes error", "error", err)
	s.writeJSON(w, k8sErrorToHTTP(err), map[string]string{"error": err.Error()})
}

// ---------------------------------------------------------------------------
// Catalog handlers
// ---------------------------------------------------------------------------

// handleCatalogSources handles GET (list) on /catalogsources.
// handleComposedBundles handles GET (list) on /composedbundles.
func (s *Server) observabilityIntentAnnotations(ctx context.Context, cluster string, cr *v1alpha1.Controller) map[string]string {
	// A nil composedBundleRef resolves to the starter bundle rather than to "no
	// bundle", so returning early here would silently omit any observability
	// annotations the starter carries from a zero-config controller's model.
	bundleName, lookupNS := v1alpha1.EffectiveBundleRef(cr, s.deps.OperatorNamespace)
	if bundleName == "" {
		return map[string]string{}
	}
	cb, err := s.observabilityComposedBundle(ctx, cluster, lookupNS, bundleName)
	if err != nil || cb == nil {
		if err != nil && s.deps.Logger != nil {
			s.deps.Logger.Warn("observability bundle lookup failed",
				"cluster", cluster,
				"namespace", lookupNS,
				"controller", cr.Name,
				"bundle", bundleName,
				"error", err)
		}
		return map[string]string{}
	}

	providerValues := []string{}
	capabilityValues := []string{}
	if value := cb.GetAnnotations()[observability.AnnotationProviders]; value != "" {
		providerValues = append(providerValues, value)
	}
	if value := cb.GetAnnotations()[observability.AnnotationCapabilities]; value != "" {
		capabilityValues = append(capabilityValues, value)
	}
	for _, input := range cb.Spec.Inputs {
		if input.ItemRef == nil || input.ItemRef.Name == "" {
			continue
		}
		lookupNS := cb.Namespace
		if input.ItemRef.Namespace != "" {
			lookupNS = input.ItemRef.Namespace
		}
		item, itemErr := s.observabilityCatalogItem(ctx, cluster, lookupNS, input.ItemRef.Name)
		if itemErr != nil || item == nil {
			if itemErr != nil && s.deps.Logger != nil {
				s.deps.Logger.Warn("observability catalog item lookup failed",
					"cluster", cluster,
					"bundleNamespace", cb.Namespace,
					"bundle", cb.Name,
					"item", input.ItemRef.Name,
					"error", itemErr)
			}
			continue
		}
		if value := item.GetAnnotations()[observability.AnnotationProviders]; value != "" {
			providerValues = append(providerValues, value)
		}
		if value := item.GetAnnotations()[observability.AnnotationCapabilities]; value != "" {
			capabilityValues = append(capabilityValues, value)
		}
	}

	result := map[string]string{}
	if len(providerValues) > 0 {
		result[observability.AnnotationProviders] = strings.Join(providerValues, ",")
	}
	if len(capabilityValues) > 0 {
		result[observability.AnnotationCapabilities] = strings.Join(capabilityValues, ",")
	}
	return result
}

// observabilityComposedBundle resolves a ComposedBundle for observability-intent
// derivation. When ConfigBrood is wired it routes through it so a controller on
// a remote (hive) cluster reads its bundle over the bus (the ConfigBrood local
// branch still uses the typed core client). When ConfigBrood is nil
// (legacy/test setups) it falls back to the local typed client.
func (s *Server) observabilityComposedBundle(ctx context.Context, cluster, ns, name string) (*v1alpha1.ComposedBundle, error) {
	if s.deps.ConfigBrood == nil {
		return crdstore.Get[v1alpha1.ComposedBundle](ctx, s.deps.Store, name, ns)
	}
	raw, err := s.deps.ConfigBrood.GetComposedBundle(ctx, cluster, ns, name)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var cb v1alpha1.ComposedBundle
	if err := json.Unmarshal(raw, &cb); err != nil {
		return nil, fmt.Errorf("decode composedbundle: %w", err)
	}
	return &cb, nil
}

// observabilityCatalogItem resolves a CatalogItem for observability-intent
// derivation, mirroring observabilityComposedBundle's ConfigBrood-or-local
// routing so remote-cluster catalog items resolve over the bus.
func (s *Server) observabilityCatalogItem(ctx context.Context, cluster, ns, name string) (*v1alpha1.CatalogItem, error) {
	if s.deps.ConfigBrood == nil {
		return crdstore.Get[v1alpha1.CatalogItem](ctx, s.deps.Store, name, ns)
	}
	raw, err := s.deps.ConfigBrood.GetCatalogItem(ctx, cluster, ns, name)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var item v1alpha1.CatalogItem
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, fmt.Errorf("decode catalogitem: %w", err)
	}
	return &item, nil
}

// handleUpdateComposedBundle handles PUT /composedbundles/{ns}/{name}.
func (s *Server) handleVarroaRoles(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())

	switch r.Method {
	case http.MethodGet:
		if claims == nil || !s.deps.Authorizer.CanReadRoles(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		roles, err := crdstore.List[v1alpha1.VarroaRole](r.Context(), s.deps.Store, "", "")
		if err != nil {
			s.writeK8sError(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, itemsEnvelope(roles))

	case http.MethodPost:
		if !s.deps.Authorizer.CanCreateRole(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		var role v1alpha1.VarroaRole
		if err := json.NewDecoder(r.Body).Decode(&role); err != nil {
			s.writeJSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		role.APIVersion = "varroa.dev/v1alpha1"
		role.Kind = "VarroaRole"
		if err := crdstore.Create[v1alpha1.VarroaRole](r.Context(), s.deps.Store, &role); err != nil {
			s.writeK8sError(w, err)
			return
		}
		s.notifyAccessActivity(claims, "", AccessVarroaRole, AccessCreated, role.Name)
		s.writeJSON(w, http.StatusCreated, role)

	default:
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleVarroaRoleDispatch handles GET/PUT/DELETE on /roles/{name}.
func (s *Server) handleVarroaRoleDispatch(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if !strings.HasPrefix(path, "/roles/") {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(path, "/roles/")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}

	claims := auth.ClaimsFromContext(r.Context())

	switch r.Method {
	case http.MethodGet:
		if claims == nil || !s.deps.Authorizer.CanReadRoles(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		role, err := crdstore.Get[v1alpha1.VarroaRole](r.Context(), s.deps.Store, name, "")
		if err != nil {
			s.writeK8sError(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, role)

	case http.MethodPut:
		if !s.deps.Authorizer.CanUpdateRole(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		var role v1alpha1.VarroaRole
		if err := json.NewDecoder(r.Body).Decode(&role); err != nil {
			s.writeJSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		// The body's resourceVersion fences the write. A body without one only
		// creates, so it also needs the create verb.
		createOnly := role.ResourceVersion == ""
		if createOnly && !s.deps.Authorizer.CanCreateRole(claims) {
			s.writeJSONError(w, http.StatusForbidden, createOnlyPutForbidden)
			return
		}
		role.Name = name
		role.APIVersion = "varroa.dev/v1alpha1"
		role.Kind = "VarroaRole"
		if err := crdstore.ApplyAt[v1alpha1.VarroaRole](r.Context(), s.deps.Store, &role); err != nil {
			if k8serrors.IsConflict(err) {
				s.writeJSONError(w, http.StatusConflict, crdstore.ApplyAtConflictMessage("role", name, createOnly))
				return
			}
			s.writeK8sError(w, err)
			return
		}
		s.notifyAccessActivity(claims, "", AccessVarroaRole, AccessUpdated, role.Name)
		s.writeJSON(w, http.StatusOK, role)

	case http.MethodDelete:
		if !s.deps.Authorizer.CanDeleteRole(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		if err := crdstore.DeleteExisting[v1alpha1.VarroaRole](r.Context(), s.deps.Store, name, ""); err != nil {
			if k8serrors.IsNotFound(err) {
				s.writeJSONError(w, http.StatusNotFound, "role not found")
				return
			}
			s.writeK8sError(w, err)
			return
		}
		s.notifyAccessActivity(claims, "", AccessVarroaRole, AccessDeleted, name)
		w.WriteHeader(http.StatusNoContent)

	default:
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// ---------------------------------------------------------------------------
// VarroaRoleBinding handlers
// ---------------------------------------------------------------------------

// handleVarroaRoleBindings handles GET (list) and POST (create) on /rolebindings.
func (s *Server) handleVarroaRoleBindings(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())

	switch r.Method {
	case http.MethodGet:
		if claims == nil || !s.deps.Authorizer.CanReadRoleBindings(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		bindings, err := crdstore.List[v1alpha1.VarroaRoleBinding](r.Context(), s.deps.Store, "", "")
		if err != nil {
			s.writeK8sError(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, itemsEnvelope(bindings))

	case http.MethodPost:
		if !s.deps.Authorizer.CanCreateRoleBinding(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		var binding v1alpha1.VarroaRoleBinding
		if err := json.NewDecoder(r.Body).Decode(&binding); err != nil {
			s.writeJSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		binding.APIVersion = "varroa.dev/v1alpha1"
		binding.Kind = "VarroaRoleBinding"
		if err := crdstore.Create[v1alpha1.VarroaRoleBinding](r.Context(), s.deps.Store, &binding); err != nil {
			s.writeK8sError(w, err)
			return
		}
		s.notifyAccessActivity(claims, "", AccessVarroaRoleBinding, AccessCreated, binding.Name)
		s.writeJSON(w, http.StatusCreated, binding)

	default:
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleVarroaRoleBindingDispatch handles GET/PUT/DELETE on /rolebindings/{name}.
func (s *Server) handleVarroaRoleBindingDispatch(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if !strings.HasPrefix(path, "/rolebindings/") {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(path, "/rolebindings/")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}

	claims := auth.ClaimsFromContext(r.Context())

	switch r.Method {
	case http.MethodGet:
		if claims == nil || !s.deps.Authorizer.CanReadRoleBindings(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		binding, err := crdstore.Get[v1alpha1.VarroaRoleBinding](r.Context(), s.deps.Store, name, "")
		if err != nil {
			s.writeK8sError(w, err)
			return
		}
		s.writeJSON(w, http.StatusOK, binding)

	case http.MethodPut:
		if !s.deps.Authorizer.CanUpdateRoleBinding(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		var binding v1alpha1.VarroaRoleBinding
		if err := json.NewDecoder(r.Body).Decode(&binding); err != nil {
			s.writeJSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		// The body's resourceVersion fences the write. A body without one only
		// creates, so it also needs the create verb.
		createOnly := binding.ResourceVersion == ""
		if createOnly && !s.deps.Authorizer.CanCreateRoleBinding(claims) {
			s.writeJSONError(w, http.StatusForbidden, createOnlyPutForbidden)
			return
		}
		binding.Name = name
		binding.APIVersion = "varroa.dev/v1alpha1"
		binding.Kind = "VarroaRoleBinding"
		if err := crdstore.ApplyAt[v1alpha1.VarroaRoleBinding](r.Context(), s.deps.Store, &binding); err != nil {
			if k8serrors.IsConflict(err) {
				s.writeJSONError(w, http.StatusConflict, crdstore.ApplyAtConflictMessage("role binding", name, createOnly))
				return
			}
			s.writeK8sError(w, err)
			return
		}
		s.notifyAccessActivity(claims, "", AccessVarroaRoleBinding, AccessUpdated, binding.Name)
		s.writeJSON(w, http.StatusOK, binding)

	case http.MethodDelete:
		if !s.deps.Authorizer.CanDeleteRoleBinding(claims) {
			s.writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		if err := crdstore.DeleteExisting[v1alpha1.VarroaRoleBinding](r.Context(), s.deps.Store, name, ""); err != nil {
			if k8serrors.IsNotFound(err) {
				s.writeJSONError(w, http.StatusNotFound, "role binding not found")
				return
			}
			s.writeK8sError(w, err)
			return
		}
		s.notifyAccessActivity(claims, "", AccessVarroaRoleBinding, AccessDeleted, name)
		w.WriteHeader(http.StatusNoContent)

	default:
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// ---------------------------------------------------------------------------
// JenkinsRole handlers
// ---------------------------------------------------------------------------

// handleJenkinsRoles handles GET (list) and POST (create) on /jenkinsroles.
func (s *Server) handleMePermissions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if claims == nil {
		s.writeJSONError(w, http.StatusUnauthorized, "not authenticated")
		return
	}
	perms := s.deps.Authorizer.EffectivePermissions(claims)
	s.writeJSON(w, http.StatusOK, perms)
}

// handleControllerDiff handles GET /controllers/{ns}/{name}/diff.
func (s *Server) handleControllerDiff(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	if r.Method != http.MethodGet {
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.requireLocalCluster(w, cluster, "diff") {
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.deps.Authorizer.CanReadController(claims, s.deps.ControllerTarget(r.Context(), cluster, namespace, name)) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	ctx := r.Context()
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, s.deps.Store, name, namespace)
	if err != nil {
		s.writeJSONError(w, http.StatusNotFound, "controller not found")
		return
	}

	// Resolve incoming content from the bundle mirroring the operator's
	// resolveBundleForController as closely as the BFF context allows.
	type content struct {
		Jcasc   string `json:"jcasc"`
		Items   string `json:"items"`
		Plugins string `json:"plugins"`
	}
	incoming := content{}

	// A nil composedBundleRef resolves to the built-in starter bundle, exactly as
	// it does in the reconciler. Skipping resolution here would show an empty
	// incoming configuration for a zero-config controller that is in fact running
	// the starter — the diff would claim Varroa intends to apply nothing.
	if s.deps.Client != nil {
		bundleName, bundleNS := v1alpha1.EffectiveBundleRef(cr, s.deps.OperatorNamespace)
		cb, cbErr := crdstore.Get[v1alpha1.ComposedBundle](ctx, s.deps.Store, bundleName, bundleNS)
		if cbErr == nil && cb != nil && cb.Status.ContentRef != "" {
			data, cmErr := s.deps.Client.GetConfigMap(ctx, cb.Status.ContentRef, cb.Namespace)
			if cmErr == nil {
				jcasc := data["jenkins.yaml"]
				items := data["items.yaml"]
				plugins := data["plugins.yaml"]

				vars := make(bundle.Variables)
				if varYAML := data["variables.yaml"]; varYAML != "" {
					for _, line := range strings.Split(varYAML, "\n") {
						line = strings.TrimSpace(line)
						if line == "" || strings.HasPrefix(line, "#") {
							continue
						}
						parts := strings.SplitN(line, ":", 2)
						if len(parts) == 2 {
							vars[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
						}
					}
				}
				// Inject varroa_controller_* vars (subset available to BFF).
				vars["varroa_controller_name"] = name
				vars["varroa_controller_namespace"] = namespace
				vars["varroa_controller_version"] = cr.Spec.Version
				// The endpoint mirrors the operator's own baseEndpoint: the
				// in-cluster Service URL, keyed off the UID-named prefix, not
				// the bare CR name.
				svcName := strings.TrimSuffix(controller.PodName(cr, 0), "-0") + "-svc"
				endpoint := fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", svcName, namespace, jenkinsContainerPort)
				vars["varroa_controller_endpoint"] = endpoint
				// A headless controller has no external URL and no path
				// prefix, whatever its ingressSpec says: the operator renders
				// no Ingress for it, and the diff must mirror that.
				headless := v1alpha1.IsHeadless(cr)
				extURL := ""
				pathPref := ""
				if cr.Spec.IngressSpec != nil && !headless {
					host := cr.Spec.IngressSpec.Host
					if host != "" {
						if cr.Spec.IngressSpec.RoutingMode() == v1alpha1.RoutingModePath {
							pathPref = v1alpha1.PathPrefix(namespace, name)
							extURL = "https://" + host + pathPref
						} else {
							extURL = "https://" + host
						}
						vars["varroa_controller_external_url"] = extURL
						vars["varroa_controller_path_prefix"] = pathPref
					}
				}

				if jcasc != "" {
					jcasc = bundle.ResolveVars(jcasc, vars)
					// Inject the location URL under the same three-way rule
					// provisioning applies: a headless controller always gets
					// the in-cluster endpoint, since it has no external URL.
					// A non-headless controller in path mode gets the
					// external URL. A non-headless controller in subdomain
					// mode gets no injection here — a pre-existing gap this
					// diff site carries independently of the headless rule.
					switch {
					case headless:
						locationURL := v1alpha1.HeadlessLocationURL(s.deps.DashboardURL, cluster, namespace, name)
						if locationURL == "" {
							locationURL = endpoint + "/"
						}
						injected, _, _ := bundle.InjectLocationURL(jcasc, locationURL)
						if injected != "" {
							jcasc = injected
						}
					case pathPref != "" && extURL != "":
						injected, _, _ := bundle.InjectLocationURL(jcasc, extURL+"/")
						if injected != "" {
							jcasc = injected
						}
					}
				}
				if items != "" {
					items = bundle.ResolveVars(items, vars)
				}

				incoming.Jcasc = jcasc
				incoming.Items = items
				// Build plugin list: parse plugins.yaml as YAML entries, respect
				// PluginSpec override, format as artifactId:version lines.
				var pluginLines []string
				if cr.Spec.PluginSpec != nil && len(cr.Spec.PluginSpec.Entries) > 0 {
					for _, e := range cr.Spec.PluginSpec.Entries {
						line := e.ArtifactId
						if e.Version != "" {
							line += ":" + e.Version
						}
						pluginLines = append(pluginLines, line)
					}
				} else if plugins != "" {
					// Parse plugins.yaml: YAML list of {id, artifactId, version} entries.
					entries := parsePluginYAML(plugins)
					for _, e := range entries {
						line := e.artifact
						if e.version != "" {
							line += ":" + e.version
						}
						pluginLines = append(pluginLines, line)
					}
				}
				incoming.Plugins = strings.Join(pluginLines, "\n")
			}
		}
	}

	// Fetch applied content from the mite.
	var applied *content
	appliedUnavailable := false
	if s.deps.MiteRegistry != nil {
		resp, fetchErr := s.deps.MiteRegistry.FetchLastApplied(ctx, namespace, name)
		if fetchErr != nil {
			appliedUnavailable = true
		} else if resp != nil {
			applied = &content{
				Jcasc:   resp.JcascYaml,
				Items:   resp.ItemsYaml,
				Plugins: resp.PluginsTxt,
			}
		}
	}

	// No caller gets a credential value through this read. The mite
	// already redacts its answer; this pass covers a mite that does not
	// yet redact, and the incoming side, which can carry a literal value
	// from the bundle or its variables. Both sides use the same rules, so
	// a redacted value never shows as a difference.
	incoming.Jcasc = secretredact.JCasC(incoming.Jcasc)
	incoming.Items = secretredact.Items(incoming.Items)
	if applied != nil {
		applied.Jcasc = secretredact.JCasC(applied.Jcasc)
		applied.Items = secretredact.Items(applied.Items)
	}

	s.writeJSON(w, http.StatusOK, map[string]interface{}{
		"incoming":           incoming,
		"applied":            applied,
		"appliedUnavailable": appliedUnavailable,
	})
}

// parsePluginYAML parses a plugins.yaml string (YAML list of plugin entries
// with id/artifactId and version fields) into simple artifact:version pairs.
func parsePluginYAML(yamlContent string) []pluginEntry {
	var raw []map[string]interface{}
	if err := yaml.Unmarshal([]byte(yamlContent), &raw); err != nil {
		return nil
	}
	var out []pluginEntry
	for _, e := range raw {
		artifact, _ := e["id"].(string)
		if a, ok := e["artifactId"].(string); ok && a != "" {
			artifact = a
		}
		if artifact == "" {
			continue
		}
		version, _ := e["version"].(string)
		out = append(out, pluginEntry{artifact: artifact, version: version})
	}
	return out
}

type pluginEntry struct {
	artifact string
	version  string
}

// previewRequest is the JSON body for POST /controllers/{ns}/{name}/preview.
type previewRequest struct {
	PodOverrides    *v1alpha1.PodOverrides    `json:"podOverrides"`
	Probes          *v1alpha1.ProbesSpec      `json:"probes"`
	ResourceOverlay *v1alpha1.ResourceOverlay `json:"resourceOverlay"`
	Baseline        string                    `json:"baseline"`
}

func (s *Server) handlePreviewController(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	if !s.requireLocalCluster(w, cluster, "preview") {
		return
	}
	claims := auth.ClaimsFromContext(r.Context())
	cr, crErr := crdstore.Get[v1alpha1.Controller](r.Context(), s.deps.Store, name, namespace)
	if crErr != nil && !k8serrors.IsNotFound(crErr) {
		s.writeJSONError(w, http.StatusInternalServerError, crErr.Error())
		return
	}
	crExists := crErr == nil && cr != nil

	// Normally previewing requires "update" rights on the (existing) controller.
	// But a controller that doesn't exist yet (e.g. previewed from the create
	// wizard) has nothing live to leak or mutate, so a "create" grant suffices.
	// A transient/non-NotFound lookup error above already returns 500 rather
	// than falling through here, so crExists=false only ever means "confirmed
	// absent".
	authorized := s.deps.Authorizer != nil && s.deps.Authorizer.CanUpdateController(claims, s.deps.ControllerTarget(r.Context(), cluster, namespace, name))
	if !authorized && !crExists && s.deps.Authorizer != nil {
		authorized = s.deps.Authorizer.CanCreateController(claims, namespace, name)
	}
	if !authorized {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	var req previewRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid body: %s", err))
		return
	}
	if req.Baseline == "" {
		req.Baseline = "live"
	}

	// Validate (patch-parse only): any parse failure → 400.
	if err := validatePreviewPatches(req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("%s", err))
		return
	}

	// Build base resources (live or skeleton).
	stsGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	svcGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
	ingGVR := schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}

	// Use the controller CR (fetched above for authorization) for Service/Ingress naming.
	var prefix string
	if crExists {
		// PodName = "<prefix>-0", so strip the "-0" suffix.
		prefix = strings.TrimSuffix(controller.PodName(cr, 0), "-0")
	} else {
		// No CR — use the name as StatefulSet name, skip service/ingress naming.
		prefix = name
	}
	svcName := prefix + "-svc"
	ingressName := prefix + "-ingress"

	// Result accumulator.
	result := struct {
		Merged       map[string]string `json:"merged"`
		Diff         map[string]string `json:"diff"`
		Warnings     []warningItem     `json:"warnings"`
		BaselineUsed string            `json:"baselineUsed"`
	}{
		Merged:       make(map[string]string),
		Diff:         make(map[string]string),
		BaselineUsed: "base",
	}

	useLive := req.Baseline != "base"

	// --- StatefulSet ---
	stsResult := s.previewResource(r.Context(), previewResourceArgs{
		gvr:       stsGVR,
		name:      name,
		namespace: namespace,
		useLive:   useLive,
		skeleton:  &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": map[string]interface{}{"name": name, "namespace": namespace}}},
	})

	// StatefulSet gets both podOverrides and raw overlay.
	stsPatch, _ := overlay.CompilePodOverrides(req.PodOverrides, overlay.JenkinsContainerName)
	if len(stsPatch) > 0 {
		var err error
		stsResult.merged, err = overlay.Merge(stsResult.merged, stsPatch, appsv1.StatefulSet{})
		if err != nil {
			stsResult.err = err
		}
	}
	if req.ResourceOverlay != nil && req.ResourceOverlay.StatefulSet != "" {
		var err error
		stsResult.merged, err = overlay.Merge(stsResult.merged, []byte(req.ResourceOverlay.StatefulSet), appsv1.StatefulSet{})
		if err != nil {
			stsResult.err = err
		}
	}

	// Emit the StatefulSet when there is a live base OR the request targets it via
	// podOverrides / a statefulSet overlay (so create-flow previews with no live
	// object still show the override's effect).
	hasStsOverlay := len(stsPatch) > 0 || (req.ResourceOverlay != nil && req.ResourceOverlay.StatefulSet != "")
	if stsResult.err == nil && (stsResult.hasContent || hasStsOverlay) {
		result.Merged["statefulSet"] = mustMarshalYAML(stsResult.merged.Object)
		result.Diff["statefulSet"] = diffYAML(stsResult.baseYAML, result.Merged["statefulSet"])
		if stsResult.usedLive {
			result.BaselineUsed = "live"
		}
	}

	// --- Service ---
	svcResult := s.previewResource(r.Context(), previewResourceArgs{
		gvr:       svcGVR,
		name:      svcName,
		namespace: namespace,
		useLive:   useLive,
		skeleton:  &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Service", "metadata": map[string]interface{}{"name": svcName, "namespace": namespace}}},
	})
	hasSvcOverlay := req.ResourceOverlay != nil && req.ResourceOverlay.Service != ""
	if svcResult.hasContent || hasSvcOverlay {
		if hasSvcOverlay {
			var err error
			svcResult.merged, err = overlay.Merge(svcResult.merged, []byte(req.ResourceOverlay.Service), corev1.Service{})
			if err != nil {
				svcResult.err = err
			}
		}
		if svcResult.err == nil {
			result.Merged["service"] = mustMarshalYAML(svcResult.merged.Object)
			result.Diff["service"] = diffYAML(svcResult.baseYAML, result.Merged["service"])
			if svcResult.usedLive {
				result.BaselineUsed = "live"
			}
		}
	}

	// --- Ingress ---
	ingResult := s.previewResource(r.Context(), previewResourceArgs{
		gvr:       ingGVR,
		name:      ingressName,
		namespace: namespace,
		useLive:   useLive,
		skeleton:  &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "networking.k8s.io/v1", "kind": "Ingress", "metadata": map[string]interface{}{"name": ingressName, "namespace": namespace}}},
	})
	hasIngOverlay := req.ResourceOverlay != nil && req.ResourceOverlay.Ingress != ""
	if ingResult.hasContent || hasIngOverlay {
		if hasIngOverlay {
			var err error
			ingResult.merged, err = overlay.Merge(ingResult.merged, []byte(req.ResourceOverlay.Ingress), &networkingv1.Ingress{})
			if err != nil {
				ingResult.err = err
			}
		}
		if ingResult.err == nil {
			result.Merged["ingress"] = mustMarshalYAML(ingResult.merged.Object)
			result.Diff["ingress"] = diffYAML(ingResult.baseYAML, result.Merged["ingress"])
			if ingResult.usedLive {
				result.BaselineUsed = "live"
			}
		}
	}

	// Warnings.
	ws, _ := overlay.ScanOverrides(req.PodOverrides, req.ResourceOverlay)
	for _, w := range ws {
		result.Warnings = append(result.Warnings, warningItem{
			Resource: w.Resource,
			Path:     w.Path,
			Message:  w.Message,
		})
	}

	s.writeJSON(w, http.StatusOK, result)
}

type warningItem struct {
	Resource string `json:"resource"`
	Path     string `json:"path"`
	Message  string `json:"message"`
}

type previewResourceArgs struct {
	gvr       schema.GroupVersionResource
	name      string
	namespace string
	useLive   bool
	skeleton  *unstructured.Unstructured
}

type previewResourceResult struct {
	merged     *unstructured.Unstructured
	baseYAML   string
	hasContent bool
	usedLive   bool
	err        error
}

func (s *Server) previewResource(ctx context.Context, args previewResourceArgs) previewResourceResult {
	result := previewResourceResult{
		merged: args.skeleton,
	}

	if args.useLive {
		live, err := s.deps.Client.GetLiveResource(ctx, args.gvr, args.name, args.namespace)
		if err == nil && live != nil {
			result.merged = live
			result.usedLive = true
			result.hasContent = true
		}
	}

	// If we ended up with a skeleton (no live or base requested), mark it as
	// having content only if we want to show it (i.e. when there's an overlay).
	// We set hasContent to true only when we have a live object; otherwise the
	// caller checks this flag + whether there's an overlay.
	result.baseYAML = mustMarshalYAML(result.merged.Object)

	// Deep-copy the base for merging.
	baseJSON, _ := json.Marshal(result.merged.Object)
	var baseCopy map[string]interface{}
	_ = json.Unmarshal(baseJSON, &baseCopy)
	result.merged = &unstructured.Unstructured{Object: baseCopy}

	return result
}

// validatePreviewPatches runs ParsePatch on each non-empty overlay field and
// on the compiled podOverrides patch.
func validatePreviewPatches(req previewRequest) error {
	if req.ResourceOverlay != nil {
		if req.ResourceOverlay.StatefulSet != "" {
			if err := overlay.ParsePatch([]byte(req.ResourceOverlay.StatefulSet), appsv1.StatefulSet{}); err != nil {
				return fmt.Errorf("resourceOverlay.statefulSet: %s", err)
			}
		}
		if req.ResourceOverlay.Service != "" {
			if err := overlay.ParsePatch([]byte(req.ResourceOverlay.Service), corev1.Service{}); err != nil {
				return fmt.Errorf("resourceOverlay.service: %s", err)
			}
		}
		if req.ResourceOverlay.Ingress != "" {
			if err := overlay.ParsePatch([]byte(req.ResourceOverlay.Ingress), &networkingv1.Ingress{}); err != nil {
				return fmt.Errorf("resourceOverlay.ingress: %s", err)
			}
		}
	}
	if req.PodOverrides != nil {
		poPatch, err := overlay.CompilePodOverrides(req.PodOverrides, overlay.JenkinsContainerName)
		if err != nil {
			return fmt.Errorf("compile podOverrides: %s", err)
		}
		if len(poPatch) > 0 {
			if err := overlay.ParsePatch(poPatch, appsv1.StatefulSet{}); err != nil {
				return fmt.Errorf("podOverrides: %s", err)
			}
		}
	}
	return nil
}

// mustMarshalYAML marshals v to YAML, returning an empty string on error.
func mustMarshalYAML(v interface{}) string {
	b, err := yaml.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// diffYAML returns a simple line-based diff of two YAML strings. If both are
// equal, returns "".
func diffYAML(base, merged string) string {
	if base == merged {
		return ""
	}
	// Simple line-based diff: prefix with +/-.
	baseLines := strings.Split(base, "\n")
	mergedLines := strings.Split(merged, "\n")
	// If the last line is empty, drop it for cleaner output.
	if len(baseLines) > 0 && baseLines[len(baseLines)-1] == "" {
		baseLines = baseLines[:len(baseLines)-1]
	}
	if len(mergedLines) > 0 && mergedLines[len(mergedLines)-1] == "" {
		mergedLines = mergedLines[:len(mergedLines)-1]
	}

	var buf strings.Builder
	baseSet := make(map[string]int)
	for _, l := range baseLines {
		baseSet[l]++
	}

	// Mark lines that are only in merged, remove from baseSet when found.
	mergedSet := make(map[string]int)
	for _, l := range mergedLines {
		mergedSet[l]++
	}

	i, j := 0, 0
	for i < len(baseLines) || j < len(mergedLines) {
		if i < len(baseLines) && j < len(mergedLines) && baseLines[i] == mergedLines[j] {
			if baseLines[i] != "" {
				buf.WriteString(" " + baseLines[i] + "\n")
			}
			i++
			j++
		} else if j < len(mergedLines) && (i >= len(baseLines) || baseSet[mergedLines[j]] == 0) {
			mergedSet[mergedLines[j]]--
			buf.WriteString("+" + mergedLines[j] + "\n")
			j++
		} else if i < len(baseLines) && (j >= len(mergedLines) || mergedSet[baseLines[i]] == 0) {
			baseSet[baseLines[i]]--
			buf.WriteString("-" + baseLines[i] + "\n")
			i++
		} else {
			if baseLines[i] != "" {
				buf.WriteString(" " + baseLines[i] + "\n")
			}
			baseSet[baseLines[i]]--
			mergedSet[baseLines[i]]--
			i++
			j++
		}
	}
	return buf.String()
}

// effectiveBundleJSON reports which ComposedBundle a controller is actually
// using, which is not always what its spec names: a nil spec.composedBundleRef
// resolves to the operator-seeded starter bundle.
//
// It is deliberately a separate field from composedBundleRef rather than a
// resolved value written into it. The dashboard PATCHes composedBundleRef to
// attach and detach bundles, so overwriting it with a resolved value would make
// the next save materialize an explicit reference to the starter — turning a
// zero-config controller into a pinned one behind the user's back.
type effectiveBundleJSON struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// BuiltIn is true when the controller resolved to the built-in starter
	// bundle rather than one it names. The UI needs this to say "using the
	// built-in starter" instead of "no bundle attached".
	BuiltIn bool `json:"builtIn"`
}

// effectiveBundleFor builds the read-only effective-bundle view for a controller.
func (s *Server) effectiveBundleFor(cr *v1alpha1.Controller) *effectiveBundleJSON {
	name, ns := v1alpha1.EffectiveBundleRef(cr, s.deps.OperatorNamespace)
	if name == "" {
		return nil
	}
	return &effectiveBundleJSON{
		Name:      name,
		Namespace: ns,
		BuiltIn:   cr.Spec.ComposedBundleRef == nil,
	}
}
