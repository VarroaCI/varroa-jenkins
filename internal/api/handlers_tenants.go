package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// tenantMetadataEntry is the Tenant metadata that the tenants API carries.
// A PUT sends ResourceVersion back as the precondition of its write.
type tenantMetadataEntry struct {
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// tenantEntry is the JSON shape for GET /tenants entries. Pipelines carries
// spec.pipelines; Placement carries status.placement; Rehydration carries
// status.rehydration. Neither status.pipelines.webhookToken nor
// status.pipelines.webhookSecret is ever mapped here: both are credentials
// (specs/tenant-model/spec.md). Controller.status.cell.rehydration is never
// mapped here either: it is the controller reconciler's own per-cell record,
// and TenantReconciler's copy onto status.rehydration is the projection this
// handler serves.
type tenantEntry struct {
	Name                string                          `json:"name"`
	Metadata            tenantMetadataEntry             `json:"metadata"`
	DisplayName         string                          `json:"displayName,omitempty"`
	Members             []string                        `json:"members,omitempty"`
	Subjects            []v1alpha1.SubjectRef           `json:"subjects,omitempty"`
	Namespaces          []string                        `json:"namespaces"`
	RoleRef             string                          `json:"roleRef,omitempty"`
	ProvisionNamespaces bool                            `json:"provisionNamespaces,omitempty"`
	Pipelines           *tenantPipelinesEntry           `json:"pipelines,omitempty"`
	ObservedGeneration  int64                           `json:"observedGeneration,omitempty"`
	GroupRef            string                          `json:"groupRef,omitempty"`
	BindingRef          string                          `json:"bindingRef,omitempty"`
	NamespaceStates     []v1alpha1.TenantNamespaceState `json:"namespaceStates,omitempty"`
	Conditions          []v1alpha1.TenantCondition      `json:"conditions,omitempty"`
	Placement           *tenantPlacementEntry           `json:"placement,omitempty"`
	Rehydration         *tenantRehydrationEntry         `json:"rehydration,omitempty"`
}

// tenantPipelinesEntry is the JSON shape of spec.pipelines, carried on both
// the request and the response. RehydrateDeadline and CronGrace keep the
// *metav1.Duration type: it marshals to and parses from a plain duration
// string on its own, so no hand-written conversion is needed here.
type tenantPipelinesEntry struct {
	Profile           string                        `json:"profile"`
	CellPool          string                        `json:"cellPool,omitempty"`
	AgentNamespace    string                        `json:"agentNamespace"`
	ServiceAccounts   []string                      `json:"serviceAccounts,omitempty"`
	ComposedBundleRef *tenantComposedBundleRefEntry `json:"composedBundleRef,omitempty"`

	RehydrateBuilds   *int32           `json:"rehydrateBuilds,omitempty"`
	RehydrateDeadline *metav1.Duration `json:"rehydrateDeadline,omitempty"`
	InterruptedRetry  string           `json:"interruptedRetry,omitempty"`
	Concurrency       string           `json:"concurrency,omitempty"`
	CronBackstop      *bool            `json:"cronBackstop,omitempty"`
	CronCatchUp       string           `json:"cronCatchUp,omitempty"`
	CronGrace         *metav1.Duration `json:"cronGrace,omitempty"`

	// Members and Standby carry the tenant's slot counts: the number of
	// active slots it runs, and the number of warm members it keeps.
	Members *int32 `json:"members,omitempty"`
	Standby *int32 `json:"standby,omitempty"`

	// Exports carries spec.pipelines.exports: the grants this tenant makes
	// of its own jobs, locks, and agent tasks to other tenants. Reading it needs
	// CanReadPipeline on the owning tenant; writing it needs the tenant's
	// pipelines:admin capability. Neither check is controller-scoped,
	// because a grant belongs to a tenant, not to a cell.
	Exports []tenantExportEntry `json:"exports,omitempty"`

	// Retention carries spec.pipelines.retention: the record-store windows
	// for this tenant's runs. Only an operator may write it, so the
	// tenant-admin path rejects a change to it the same way it rejects any
	// other change outside the exports.
	Retention *v1alpha1.TenantPipelinesRetention `json:"retention,omitempty"`

	// ConcurrencyLimits carries spec.pipelines.concurrencyLimits. A tenant
	// pipelines admin may write it, the same as exports.
	ConcurrencyLimits []v1alpha1.TenantConcurrencyLimit `json:"concurrencyLimits,omitempty"`

	// Notifications carries spec.pipelines.notifications. Changing it needs
	// the operator's own write, not the tenant's pipelines:admin grant.
	Notifications *tenantNotificationsEntry `json:"notifications,omitempty"`

	// Badge carries spec.pipelines.badge. A tenant pipelines admin may write
	// it, the same as exports.
	Badge *v1alpha1.TenantBadgeSpec `json:"badge,omitempty"`

	// Triggers carries spec.pipelines.triggers. A tenant pipelines admin may
	// write it, the same as exports.
	Triggers *v1alpha1.TenantTriggersSpec `json:"triggers,omitempty"`

	// Secrets carries spec.pipelines.secrets: references of the secrets engine,
	// and no value. A tenant pipelines admin may write it, the same as exports.
	// A change needs the secrets engine to be on.
	Secrets *v1alpha1.TenantSecretsSpec `json:"secrets,omitempty"`
}

// tenantNotificationsEntry is the JSON shape of spec.pipelines.notifications.
type tenantNotificationsEntry struct {
	Webhook *tenantWebhookEntry `json:"webhook,omitempty"`
}

// tenantWebhookEntry is the JSON shape of a completion webhook.
type tenantWebhookEntry struct {
	URL       string                   `json:"url"`
	SecretRef tenantWebhookSecretEntry `json:"secretRef"`
}

// tenantWebhookSecretEntry names the Secret and the data key that hold the
// webhook signing key.
type tenantWebhookSecretEntry struct {
	Name string `json:"name"`
	Key  string `json:"key,omitempty"`
}

// tenantExportEntry is the JSON shape of one spec.pipelines.exports entry.
// Exactly one of Job, Locks, or Tasks is set; the CRD's CEL rules enforce it.
// Tasks exists only with agent tasks on.
type tenantExportEntry struct {
	Job     string   `json:"job,omitempty"`
	Locks   []string `json:"locks,omitempty"`
	Tasks   []string `json:"tasks,omitempty"`
	Callers []string `json:"callers,omitempty"`
}

// tenantComposedBundleRefEntry is the JSON shape of
// spec.pipelines.composedBundleRef. A Tenant is cluster-scoped, so it
// carries both name and namespace with no namespace to default to.
type tenantComposedBundleRefEntry struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// tenantPlacementEntry is the JSON shape of status.placement, response-only:
// the placement pass is its only writer.
type tenantPlacementEntry struct {
	Cluster       string `json:"cluster,omitempty"`
	Cell          string `json:"cell,omitempty"`
	CellNamespace string `json:"cellNamespace,omitempty"`
	Generation    int64  `json:"generation,omitempty"`
	// Members reports every member of the tenant. The scalar fields above
	// keep describing slot 0.
	Members []tenantMemberEntry `json:"members,omitempty"`
}

// tenantMemberEntry is the JSON shape of one status.placement.members
// entry, response-only.
type tenantMemberEntry struct {
	Cell          string `json:"cell,omitempty"`
	CellNamespace string `json:"cellNamespace,omitempty"`
	Role          string `json:"role,omitempty"`
	Slot          *int32 `json:"slot,omitempty"`
	Applied       bool   `json:"applied,omitempty"`
	Stale         bool   `json:"stale,omitempty"`
	Draining      bool   `json:"draining,omitempty"`
}

// tenantRehydrationEntry is the JSON shape of status.rehydration,
// response-only: TenantReconciler is its only writer.
type tenantRehydrationEntry struct {
	Generation   int64        `json:"generation,omitempty"`
	CellInstance string       `json:"cellInstance,omitempty"`
	Records      int32        `json:"records,omitempty"`
	Truncated    bool         `json:"truncated,omitempty"`
	UnseededJobs int32        `json:"unseededJobs,omitempty"`
	Deferred     []string     `json:"deferred,omitempty"`
	Attempts     int32        `json:"attempts,omitempty"`
	LastAttempt  *metav1.Time `json:"lastAttempt,omitempty"`
}

// tenantPipelinesEntryFromSpec maps spec.pipelines onto the wire shape. It
// returns nil for a Tenant that is not a pipelines tenant.
func tenantPipelinesEntryFromSpec(p *v1alpha1.TenantPipelinesSpec) *tenantPipelinesEntry {
	if p == nil {
		return nil
	}
	e := &tenantPipelinesEntry{
		Profile:           p.Profile,
		CellPool:          p.CellPool,
		AgentNamespace:    p.AgentNamespace,
		ServiceAccounts:   p.ServiceAccounts,
		RehydrateBuilds:   p.RehydrateBuilds,
		RehydrateDeadline: p.RehydrateDeadline,
		InterruptedRetry:  p.InterruptedRetry,
		Concurrency:       p.Concurrency,
		CronBackstop:      p.CronBackstop,
		CronCatchUp:       p.CronCatchUp,
		CronGrace:         p.CronGrace,
		Members:           p.Members,
		Standby:           p.Standby,
	}
	if p.ComposedBundleRef != nil {
		e.ComposedBundleRef = &tenantComposedBundleRefEntry{
			Name:      p.ComposedBundleRef.Name,
			Namespace: p.ComposedBundleRef.Namespace,
		}
	}
	for _, exp := range p.Exports {
		e.Exports = append(e.Exports, tenantExportEntry{
			Job:     exp.Job,
			Locks:   exp.Locks,
			Tasks:   exp.Tasks,
			Callers: exp.Callers,
		})
	}
	if n := p.Notifications; n != nil && n.Webhook != nil {
		e.Notifications = &tenantNotificationsEntry{Webhook: &tenantWebhookEntry{
			URL: n.Webhook.URL,
			SecretRef: tenantWebhookSecretEntry{
				Name: n.Webhook.SecretRef.Name,
				Key:  n.Webhook.SecretRef.Key,
			},
		}}
	}
	e.Retention = p.Retention
	e.ConcurrencyLimits = p.ConcurrencyLimits
	e.Badge = p.Badge
	e.Triggers = p.Triggers
	e.Secrets = p.Secrets
	return e
}

// tenantPipelinesSpecFromEntry maps the wire shape back onto spec.pipelines.
// It returns nil when the request carries no pipelines object, so a Tenant
// with no spec.pipelines round-trips as no spec.pipelines, not an empty
// one.
func tenantPipelinesSpecFromEntry(e *tenantPipelinesEntry) *v1alpha1.TenantPipelinesSpec {
	if e == nil {
		return nil
	}
	spec := &v1alpha1.TenantPipelinesSpec{
		Profile:           strings.TrimSpace(e.Profile),
		CellPool:          e.CellPool,
		AgentNamespace:    strings.TrimSpace(e.AgentNamespace),
		RehydrateBuilds:   e.RehydrateBuilds,
		RehydrateDeadline: e.RehydrateDeadline,
		InterruptedRetry:  e.InterruptedRetry,
		Concurrency:       e.Concurrency,
		CronBackstop:      e.CronBackstop,
		CronCatchUp:       e.CronCatchUp,
		CronGrace:         e.CronGrace,
		Members:           e.Members,
		Standby:           e.Standby,
	}
	if e.ComposedBundleRef != nil {
		spec.ComposedBundleRef = &v1alpha1.ComposedBundleRef{
			Name:      e.ComposedBundleRef.Name,
			Namespace: e.ComposedBundleRef.Namespace,
		}
	}
	for _, exp := range e.Exports {
		spec.Exports = append(spec.Exports, v1alpha1.TenantExport{
			Job:     exp.Job,
			Locks:   exp.Locks,
			Tasks:   exp.Tasks,
			Callers: exp.Callers,
		})
	}
	if n := e.Notifications; n != nil && n.Webhook != nil {
		spec.Notifications = &v1alpha1.TenantNotificationsSpec{
			Webhook: &v1alpha1.TenantWebhookSpec{
				URL: strings.TrimSpace(n.Webhook.URL),
				SecretRef: v1alpha1.TenantWebhookSecretRef{
					Name: strings.TrimSpace(n.Webhook.SecretRef.Name),
					Key:  strings.TrimSpace(n.Webhook.SecretRef.Key),
				},
			},
		}
	}
	if len(e.ServiceAccounts) > 0 {
		spec.ServiceAccounts = slices.Clone(e.ServiceAccounts)
	}
	spec.Retention = e.Retention
	spec.ConcurrencyLimits = e.ConcurrencyLimits
	spec.Badge = e.Badge
	spec.Triggers = e.Triggers
	spec.Secrets = e.Secrets
	return spec
}

// validateTenantPipelines checks the spec.pipelines rules that a caller breaks
// by omission. The apiserver enforces the same rules. This check names the
// field in a 400 before the write. It returns "" for a valid or absent block.
// tenantPipelinesRefusal answers the message that refuses a pipelines entry.
// It runs the rules of validateTenantPipelines first. Then it refuses the
// namespace of the Varroa release as the agent namespace.
func (s *Server) tenantPipelinesRefusal(p *tenantPipelinesEntry, namespaces []string) string {
	if msg := validateTenantPipelines(p, namespaces); msg != "" {
		return msg
	}
	if p != nil && s.deps.OperatorNamespace != "" && strings.TrimSpace(p.AgentNamespace) == s.deps.OperatorNamespace {
		return "pipelines.agentNamespace must not be the namespace of the Varroa release"
	}
	return ""
}

func validateTenantPipelines(p *tenantPipelinesEntry, namespaces []string) string {
	if p == nil {
		return ""
	}
	if strings.TrimSpace(p.Profile) == "" {
		return "pipelines.profile is required"
	}
	if strings.TrimSpace(p.AgentNamespace) == "" {
		return "pipelines.agentNamespace is required"
	}
	if !slices.Contains(namespaces, strings.TrimSpace(p.AgentNamespace)) {
		return "pipelines.agentNamespace must be one of namespaces"
	}
	if p.Members != nil && (*p.Members < 1 || *p.Members > 16) {
		return "pipelines.members must be between 1 and 16"
	}
	if p.Standby != nil && (*p.Standby < 0 || *p.Standby > 8) {
		return "pipelines.standby must be between 0 and 8"
	}
	for i, exp := range p.Exports {
		if exp.Tasks != nil && len(exp.Tasks) == 0 {
			return fmt.Sprintf("pipelines.exports[%d].tasks must name at least one task", i)
		}
		if len(exp.Callers) == 0 {
			return fmt.Sprintf("pipelines.exports[%d].callers is required", i)
		}
	}
	if n := p.Notifications; n != nil && n.Webhook != nil {
		if strings.TrimSpace(n.Webhook.URL) == "" {
			return "pipelines.notifications.webhook.url is required"
		}
		if strings.TrimSpace(n.Webhook.SecretRef.Name) == "" {
			return "pipelines.notifications.webhook.secretRef.name is required"
		}
	}
	if msg := validateServiceAccounts(p.ServiceAccounts); msg != "" {
		return msg
	}
	if msg := validateConcurrencyLimits(p.ConcurrencyLimits); msg != "" {
		return msg
	}
	if t := p.Triggers; t != nil {
		if len(t.CommentPattern) > 256 {
			return "pipelines.triggers.commentPattern is too long"
		}
		if _, err := regexp.Compile(t.CommentPattern); err != nil {
			return "pipelines.triggers.commentPattern is invalid"
		}
	}
	if r := p.Retention; r != nil {
		if _, err := recordstore.ParseRetention(r.Runs); r.Runs != "" && err != nil {
			return "pipelines.retention.runs is invalid"
		}
		for i, job := range r.Jobs {
			if strings.TrimSpace(job.Job) == "" || strings.HasPrefix(job.Job, "/") {
				return fmt.Sprintf("pipelines.retention.jobs[%d].job is invalid", i)
			}
			if _, err := recordstore.ParseRetention(job.Runs); err != nil {
				return fmt.Sprintf("pipelines.retention.jobs[%d].runs is invalid", i)
			}
		}
	}
	return ""
}

// tenantPlacementEntryFromStatus maps status.placement onto the wire shape.
func tenantPlacementEntryFromStatus(p *v1alpha1.TenantPlacementStatus) *tenantPlacementEntry {
	if p == nil {
		return nil
	}
	out := &tenantPlacementEntry{
		Cluster:       p.Cluster,
		Cell:          p.Cell,
		CellNamespace: p.CellNamespace,
		Generation:    p.Generation,
	}
	for _, m := range p.Members {
		out.Members = append(out.Members, tenantMemberEntry{
			Cell: m.Cell, CellNamespace: m.CellNamespace, Role: m.Role,
			Slot: m.Slot, Applied: m.Applied, Stale: m.Stale, Draining: m.Draining,
		})
	}
	return out
}

// tenantRehydrationEntryFromStatus maps status.rehydration onto the wire
// shape.
func tenantRehydrationEntryFromStatus(r *v1alpha1.TenantRehydrationStatus) *tenantRehydrationEntry {
	if r == nil {
		return nil
	}
	return &tenantRehydrationEntry{
		Generation:   r.Generation,
		CellInstance: r.CellInstance,
		Records:      r.Records,
		Truncated:    r.Truncated,
		UnseededJobs: r.UnseededJobs,
		Deferred:     r.Deferred,
		Attempts:     r.Attempts,
		LastAttempt:  r.LastAttempt,
	}
}

// tenantFromCRD builds a tenantEntry from a Tenant CRD.
func tenantFromCRD(t *v1alpha1.Tenant) tenantEntry {
	return tenantEntry{
		Name:                t.Name,
		Metadata:            tenantMetadataEntry{ResourceVersion: t.ResourceVersion},
		DisplayName:         t.Spec.DisplayName,
		Members:             t.Spec.Members,
		Subjects:            t.Spec.Subjects,
		Namespaces:          t.Spec.Namespaces,
		RoleRef:             t.Spec.RoleRef,
		ProvisionNamespaces: t.Spec.ProvisionNamespaces,
		Pipelines:           tenantPipelinesEntryFromSpec(t.Spec.Pipelines),
		ObservedGeneration:  t.Status.ObservedGeneration,
		GroupRef:            t.Status.GroupRef,
		BindingRef:          t.Status.BindingRef,
		NamespaceStates:     t.Status.NamespaceStates,
		Conditions:          t.Status.Conditions,
		Placement:           tenantPlacementEntryFromStatus(t.Status.Placement),
		Rehydration:         tenantRehydrationEntryFromStatus(t.Status.Rehydration),
	}
}

// tenantView is the read of a Tenant for a client. With agent tasks off, it leaves
// out each task export whole, so a client sees no entry without a job and a lock. An
// entry with an empty list of tasks grants nothing, and no read shows it.
func (s *Server) tenantView(t *v1alpha1.Tenant) tenantEntry {
	e := tenantFromCRD(t)
	if e.Pipelines != nil {
		e.Pipelines.Exports = slices.DeleteFunc(e.Pipelines.Exports, func(x tenantExportEntry) bool {
			if len(x.Tasks) > 0 {
				return !s.deps.AgentTasks
			}
			return x.Job == "" && len(x.Locks) == 0
		})
	}
	return e
}

// HandleTenants dispatches /tenants requests:
//
//	GET    /tenants          — list tenants (admin)
//	POST   /tenants          — create tenant (admin)
func (s *Server) HandleTenants(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleListTenants(w, r)
	case http.MethodPost:
		s.handleCreateTenant(w, r)
	default:
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleListTenants(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.deps.Authorizer.IsAdmin(claims) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	ctx := r.Context()
	tenants, err := crdstore.List[v1alpha1.Tenant](ctx, s.deps.Store, "", "")
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, "failed to list tenants")
		return
	}

	result := make([]tenantEntry, 0, len(tenants))
	for _, t := range tenants {
		result = append(result, s.tenantView(t))
	}
	s.writeJSON(w, http.StatusOK, itemsEnvelope(result))
}

// createTenantRequest is the JSON body for POST /tenants and PUT /tenants/{name}.
// POST ignores Metadata. PUT reads Metadata.ResourceVersion as the precondition
// of its write.
type createTenantRequest struct {
	Name                string                `json:"name"`
	Metadata            *tenantMetadataEntry  `json:"metadata,omitempty"`
	DisplayName         string                `json:"displayName,omitempty"`
	Members             []string              `json:"members,omitempty"`
	Subjects            []v1alpha1.SubjectRef `json:"subjects,omitempty"`
	Namespaces          []string              `json:"namespaces"`
	RoleRef             string                `json:"roleRef,omitempty"`
	ProvisionNamespaces bool                  `json:"provisionNamespaces,omitempty"`
	Pipelines           *tenantPipelinesEntry `json:"pipelines,omitempty"`
}

// tenantSpecFromRequest maps every spec field of the request onto a TenantSpec.
func tenantSpecFromRequest(req createTenantRequest) v1alpha1.TenantSpec {
	return v1alpha1.TenantSpec{
		DisplayName:         req.DisplayName,
		Members:             req.Members,
		Subjects:            req.Subjects,
		Namespaces:          req.Namespaces,
		RoleRef:             req.RoleRef,
		ProvisionNamespaces: req.ProvisionNamespaces,
		Pipelines:           tenantPipelinesSpecFromEntry(req.Pipelines),
	}
}

func (s *Server) handleCreateTenant(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.deps.Authorizer.IsAdmin(claims) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	var req createTenantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Name == "" {
		s.writeJSONError(w, http.StatusBadRequest, "name is required")
		return
	}

	// Validate: at least one namespace.
	if len(req.Namespaces) == 0 {
		s.writeJSONError(w, http.StatusBadRequest, "at least one namespace is required")
		return
	}

	// Validate: roleRef must not be "admin".
	if req.RoleRef == "admin" {
		s.writeJSONError(w, http.StatusBadRequest, "roleRef 'admin' is not permitted on a Tenant")
		return
	}
	if msg := s.tenantPipelinesRefusal(req.Pipelines, req.Namespaces); msg != "" {
		s.writeJSONError(w, http.StatusBadRequest, msg)
		return
	}

	tenant := &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name: req.Name,
		},
		Spec: tenantSpecFromRequest(req),
	}
	if msg := s.tenantSecretsRefusal(v1alpha1.TenantSpec{}, tenant.Spec); msg != "" {
		s.writeJSONError(w, http.StatusBadRequest, msg)
		return
	}
	if msg := s.keepTaskExports(v1alpha1.TenantSpec{}, &tenant.Spec); msg != "" {
		s.writeJSONError(w, http.StatusBadRequest, msg)
		return
	}

	ctx := r.Context()
	if err := crdstore.Create[v1alpha1.Tenant](ctx, s.deps.Store, tenant); err != nil {
		if apierrors.IsAlreadyExists(err) {
			s.writeJSONError(w, http.StatusConflict, "tenant already exists")
			return
		}
		if k8sErrorToHTTP(err) == http.StatusBadRequest {
			s.writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeJSONError(w, http.StatusInternalServerError, "failed to create tenant")
		return
	}

	s.notifyObjectActivity(claims, "", ObjectTenant, AccessCreated, req.Name)
	s.writeJSON(w, http.StatusCreated, map[string]string{"name": req.Name})
}

// HandleTenantDispatch dispatches /tenants/{name} requests:
//
//	GET    /tenants/{name} — get tenant detail (admin, or CanReadPipeline on the tenant)
//	PUT    /tenants/{name} — update tenant (admin, or the tenant's pipelines:admin capability);
//	                         metadata.resourceVersion fences the write
//	DELETE /tenants/{name} — delete tenant (admin)
func (s *Server) HandleTenantDispatch(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/tenants/")
	if name == "" {
		s.writeJSONError(w, http.StatusBadRequest, "tenant name required")
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.handleGetTenant(w, r, name)
	case http.MethodPut:
		s.handleUpdateTenant(w, r, name)
	case http.MethodDelete:
		s.handleDeleteTenant(w, r, name)
	default:
		s.writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// canReadTenant reports whether claims may read the Tenant named name: full
// administrative access, or CanReadPipeline on the Tenant's own pipelines
// tenant, with an empty job path (specs/tenant-model). A Tenant name never
// contains "/", so TenantRefFromTenant always classifies it as a Tenant
// tenant.
func (s *Server) canReadTenant(claims *auth.Claims, name string) bool {
	if s.deps.Authorizer.IsAdmin(claims) {
		return true
	}
	ref, err := TenantRefFromTenant(name)
	if err != nil {
		return false
	}
	return s.deps.Authorizer.CanReadPipeline(claims, ref, "")
}

// canWriteTenant reports whether claims may write the Tenant named name: full
// administrative access, or the tenant's pipelines:admin capability, which
// reaches only the fields that tenantSpecEqualExceptTenantOwned leaves out.
// Neither check is controller-scoped, because a grant belongs to a tenant, not
// to a cell.
func (s *Server) canWriteTenant(claims *auth.Claims, name string) bool {
	if s.deps.Authorizer.IsAdmin(claims) {
		return true
	}
	ref, err := TenantRefFromTenant(name)
	if err != nil {
		return false
	}
	return s.deps.Authorizer.canAccessPipeline(claims, ref.Tenant, ref.Folder, "", "admin")
}

func (s *Server) handleGetTenant(w http.ResponseWriter, r *http.Request, name string) {
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.canReadTenant(claims, name) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	ctx := r.Context()
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, s.deps.Store, name, "")
	if err != nil {
		s.writeJSONError(w, http.StatusNotFound, "tenant not found")
		return
	}

	s.writeJSON(w, http.StatusOK, s.tenantView(tenant))
}

func (s *Server) handleUpdateTenant(w http.ResponseWriter, r *http.Request, name string) {
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.canWriteTenant(claims, name) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	var req createTenantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Validate: at least one namespace.
	if len(req.Namespaces) == 0 {
		s.writeJSONError(w, http.StatusBadRequest, "at least one namespace is required")
		return
	}

	// Validate: roleRef must not be "admin".
	if req.RoleRef == "admin" {
		s.writeJSONError(w, http.StatusBadRequest, "roleRef 'admin' is not permitted on a Tenant")
		return
	}
	if msg := s.tenantPipelinesRefusal(req.Pipelines, req.Namespaces); msg != "" {
		s.writeJSONError(w, http.StatusBadRequest, msg)
		return
	}

	ctx := r.Context()
	isAdmin := s.deps.Authorizer.IsAdmin(claims)
	version := ""
	if req.Metadata != nil {
		version = req.Metadata.ResourceVersion
	}
	// A body without a version only creates.
	createOnly := version == ""
	spec := tenantSpecFromRequest(req)

	stored, err := crdstore.Get[v1alpha1.Tenant](ctx, s.deps.Store, name, "")
	switch {
	case apierrors.IsNotFound(err):
		stored = nil
	case err != nil:
		s.writeJSONError(w, http.StatusInternalServerError, "failed to read tenant")
		return
	}

	var tenant *v1alpha1.Tenant
	switch {
	case stored == nil && !isAdmin:
		// Only an administrator creates a Tenant.
		s.writeJSONError(w, http.StatusNotFound, "tenant not found")
		return
	case stored == nil && createOnly:
		tenant = &v1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       spec,
		}
	case stored == nil || stored.ResourceVersion != version:
		// The version check runs before the tenant-owned field check, so a
		// stale body answers 409 and never 403.
		s.writeJSONError(w, http.StatusConflict, crdstore.ApplyAtConflictMessage("tenant", name, createOnly))
		return
	default:
		if !isAdmin && !tenantSpecEqualExceptTenantOwned(stored.Spec, spec) {
			// A tenant pipelines admin may change only spec.pipelines.exports,
			// concurrency limits, badge, triggers, and secrets. Every other field
			// stays as stored, or the write is refused, so the tenant right never
			// reaches members, roleRef, namespaces, or placement.
			s.writeJSONError(w, http.StatusForbidden, "a tenant pipelines admin may change only exports, concurrency limits, badge, triggers, and secrets")
			return
		}
		// The copy keeps the stored labels, annotations, owner references,
		// and finalizers. The body carries every spec field, so it replaces
		// the stored spec whole. ApplyAt writes only the checked version.
		tenant = stored.DeepCopy()
		tenant.Spec = spec
	}

	var before v1alpha1.TenantSpec
	if stored != nil {
		before = stored.Spec
	}
	if msg := s.tenantSecretsRefusal(before, spec); msg != "" {
		s.writeJSONError(w, http.StatusBadRequest, msg)
		return
	}
	if msg := s.keepTaskExports(before, &tenant.Spec); msg != "" {
		s.writeJSONError(w, http.StatusBadRequest, msg)
		return
	}

	if err := crdstore.ApplyAt[v1alpha1.Tenant](ctx, s.deps.Store, tenant); err != nil {
		if apierrors.IsConflict(err) {
			s.writeJSONError(w, http.StatusConflict, crdstore.ApplyAtConflictMessage("tenant", name, createOnly))
			return
		}
		if k8sErrorToHTTP(err) == http.StatusBadRequest {
			s.writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeJSONError(w, http.StatusInternalServerError, "failed to update tenant")
		return
	}

	s.notifyObjectActivity(claims, "", ObjectTenant, AccessUpdated, name)
	s.writeJSON(w, http.StatusOK, map[string]string{"name": name})
}

func (s *Server) handleDeleteTenant(w http.ResponseWriter, r *http.Request, name string) {
	claims := auth.ClaimsFromContext(r.Context())
	if s.deps.Authorizer == nil || !s.deps.Authorizer.IsAdmin(claims) {
		s.writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}

	ctx := r.Context()
	if err := crdstore.DeleteExisting[v1alpha1.Tenant](ctx, s.deps.Store, name, ""); err != nil {
		if apierrors.IsNotFound(err) {
			s.writeJSONError(w, http.StatusNotFound, "tenant not found")
			return
		}
		s.writeJSONError(w, http.StatusInternalServerError, "failed to delete tenant")
		return
	}

	s.notifyObjectActivity(claims, "", ObjectTenant, AccessDeleted, name)
	w.WriteHeader(http.StatusNoContent)
}

// tenantSecretsRefusal answers the message that refuses a change of the
// declarations while the secrets engine is off. It answers "" with the engine on,
// and for a write that repeats the stored block. An empty block is not equal to no
// block. The removal of spec.pipelines removes the block too.
func (s *Server) tenantSecretsRefusal(stored, next v1alpha1.TenantSpec) string {
	if s.deps.SecretsEngine || equality.Semantic.DeepEqual(tenantSecrets(stored), tenantSecrets(next)) {
		return ""
	}
	return "pipelines.secrets cannot change while the secrets engine is off: secretsEngine.enabled of the chart is false"
}

// tenantSecrets answers spec.pipelines.secrets, or nil.
func tenantSecrets(spec v1alpha1.TenantSpec) *v1alpha1.TenantSecretsSpec {
	if spec.Pipelines == nil {
		return nil
	}
	return spec.Pipelines.Secrets
}

// keepTaskExports puts the stored task exports into next while agent tasks are off,
// because a read of the client did not show them. Each one goes to its stored
// place, so a write of another field changes no export. It answers the message that
// refuses a write with other task exports than the stored ones. With agent tasks
// on, the body decides alone. The removal of spec.pipelines would remove the exports
// too, so it is refused while there are any.
func (s *Server) keepTaskExports(stored v1alpha1.TenantSpec, next *v1alpha1.TenantSpec) string {
	if s.deps.AgentTasks {
		return ""
	}
	sent, kept := taskExports(next), taskExports(&stored)
	if next.Pipelines == nil {
		if len(kept) > 0 {
			return "pipelines cannot be removed while agent tasks are off: it holds exports of agent tasks, and agentTasks.enabled of the chart is false"
		}
		return ""
	}
	if len(sent) > 0 {
		if equality.Semantic.DeepEqual(sent, kept) {
			return ""
		}
		return "pipelines.exports[].tasks cannot change while agent tasks are off: agentTasks.enabled of the chart is false"
	}
	if len(kept) == 0 {
		return ""
	}
	for i, exp := range stored.Pipelines.Exports {
		if len(exp.Tasks) > 0 {
			next.Pipelines.Exports = slices.Insert(next.Pipelines.Exports, min(i, len(next.Pipelines.Exports)), exp)
		}
	}
	return ""
}

// taskExports answers the entries of spec.pipelines.exports that name agent tasks.
func taskExports(spec *v1alpha1.TenantSpec) []v1alpha1.TenantExport {
	if spec.Pipelines == nil {
		return nil
	}
	var out []v1alpha1.TenantExport
	for _, exp := range spec.Pipelines.Exports {
		if len(exp.Tasks) > 0 {
			out = append(out, exp)
		}
	}
	return out
}

// tenantSpecEqualExceptTenantOwned reports whether a and b differ only in
// the tenant-owned fields: spec.pipelines.exports, spec.pipelines.concurrencyLimits,
// spec.pipelines.badge, spec.pipelines.triggers, and spec.pipelines.secrets. Both
// specs are copied before those fields are cleared, so neither argument changes.
// An empty list is equal to an absent list, because a read leaves an empty list out.
func tenantSpecEqualExceptTenantOwned(a, b v1alpha1.TenantSpec) bool {
	strip := func(in v1alpha1.TenantSpec) v1alpha1.TenantSpec {
		var out v1alpha1.TenantSpec
		in.DeepCopyInto(&out)
		if out.Pipelines != nil {
			out.Pipelines.Exports = nil
			out.Pipelines.ConcurrencyLimits = nil
			out.Pipelines.Badge = nil
			out.Pipelines.Triggers = nil
			out.Pipelines.Secrets = nil
			// A read leaves an empty notifications block out.
			if n := out.Pipelines.Notifications; n != nil && n.Webhook == nil {
				out.Pipelines.Notifications = nil
			}
		}
		return out
	}
	return equality.Semantic.DeepEqual(strip(a), strip(b))
}

// validateServiceAccounts checks spec.pipelines.serviceAccounts. It returns ""
// for a valid or absent list. A name with the agent prefix belongs to the
// agent ServiceAccount of another Tenant, so it is refused.
func validateServiceAccounts(names []string) string {
	if len(names) > 16 {
		return "pipelines.serviceAccounts must have at most 16 entries"
	}
	for i, name := range names {
		if len(validation.IsDNS1123Subdomain(name)) > 0 || strings.HasPrefix(name, "varroa-agent-") {
			return fmt.Sprintf("pipelines.serviceAccounts[%d] is invalid", i)
		}
		if slices.Contains(names[:i], name) {
			return fmt.Sprintf("pipelines.serviceAccounts[%d] is a duplicate", i)
		}
	}
	return ""
}

// concurrencyLimitNamePattern is the DNS label a limit name must match.
var concurrencyLimitNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// validateConcurrencyLimits checks each limit of spec.pipelines.concurrencyLimits.
// It returns "" for a valid or absent list.
func validateConcurrencyLimits(limits []v1alpha1.TenantConcurrencyLimit) string {
	seen := map[string]bool{}
	for i, l := range limits {
		if len(l.Name) > 63 || !concurrencyLimitNamePattern.MatchString(l.Name) {
			return fmt.Sprintf("pipelines.concurrencyLimits[%d].name is invalid", i)
		}
		if seen[l.Name] {
			return fmt.Sprintf("pipelines.concurrencyLimits[%d].name is a duplicate", i)
		}
		seen[l.Name] = true
		if len(l.Jobs) == 0 {
			return fmt.Sprintf("pipelines.concurrencyLimits[%d].jobs is required", i)
		}
		for _, g := range l.Jobs {
			if strings.TrimSpace(g) == "" || strings.HasPrefix(g, "/") {
				return fmt.Sprintf("pipelines.concurrencyLimits[%d].jobs holds an invalid glob", i)
			}
		}
		if l.Max < 1 {
			return fmt.Sprintf("pipelines.concurrencyLimits[%d].max must be at least 1", i)
		}
	}
	return ""
}
