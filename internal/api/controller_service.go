package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/preflight"
)

// ControllerService owns controller mutation domain logic — validation,
// preflight, apply — behind one code path for the create and update
// handlers. HTTP concerns (decode, authz, response encoding) stay in the
// handlers; the service reports failures as *ServiceError so handlers map
// them without string matching.
type ControllerService struct {
	Store             crdstore.Backend
	Client            controller.ResourceClient
	LocalCluster      string // the BFF's own cluster; path mode is valid only here
	DashboardHost     string
	OperatorNamespace string
	ManagedNamespaces string
	Logger            *slog.Logger
}

// ServiceError is a domain-rule violation with the HTTP status the handler
// must emit and the exact message body.
type ServiceError struct {
	Status  int
	Message string
	// Conflicts carries SSA field conflicts for 409 responses.
	Conflicts []bus.FieldConflict
	// Checks carries failing preflight checks for 400 responses.
	Checks []preflight.Check
	// HolderCell names the cell that still runs a fleet lock's holder,
	// for the 409 a force release answers on holder_live.
	HolderCell *FleetLockHolderCell
	// Problems lists the refused fields of an agent task, for a 422 answer.
	Problems []AgentTaskProblem
	// Code is a stable machine-readable reason, set only where a client
	// branches on the reason. It is written as the "code" body field.
	Code string
}

func (e *ServiceError) Error() string { return e.Message }

// ValidateIngress enforces the ingress rules shared by create and update:
// mode enum, path-mode locality and dashboard-host equality (create only),
// and annotation safety. controllerName is used only for log context.
// headless skips only the dashboard-host-equality check, with one WARN log
// instead of a rejection: a headless controller renders no Ingress, so its
// host never reaches an ingress controller and a mismatch has no effect.
// The mode-enum check above and path-mode locality below still apply.
func (svc *ControllerService) ValidateIngress(spec *v1alpha1.IngressSpec, forCreate bool, cluster, controllerName string, headless bool) *ServiceError {
	if spec == nil {
		return nil
	}
	if mode := spec.Mode; mode != "" && mode != "subdomain" && mode != "path" {
		return &ServiceError{Status: http.StatusBadRequest, Message: "ingressSpec.mode must be \"subdomain\" or \"path\""}
	}
	if forCreate && spec.RoutingMode() == v1alpha1.RoutingModePath {
		if cluster != svc.LocalCluster {
			return &ServiceError{Status: http.StatusBadRequest, Message: "path mode is only supported on the local cluster"}
		}
		switch {
		case headless:
			svc.Logger.Warn("controller is headless; skipping path-mode shared-host check", "host", spec.Host, "controller", controllerName)
		case svc.DashboardHost != "" && spec.Host != svc.DashboardHost:
			return &ServiceError{Status: http.StatusBadRequest, Message: fmt.Sprintf("path mode requires ingressSpec.host to equal the dashboard host %q", svc.DashboardHost)}
		case svc.DashboardHost == "":
			svc.Logger.Warn("dashboard host unknown; skipping path-mode host check", "host", spec.Host, "controller", controllerName)
		}
	}
	if err := controller.ValidateIngressAnnotations(spec.Annotations); err != nil {
		return &ServiceError{Status: http.StatusBadRequest, Message: err.Error()}
	}
	return nil
}

// ValidateBundleRef checks that a ComposedBundleRef (if set) names an
// existing local bundle. ComposedBundles are cluster-local (D6): callers
// skip this for remote targets — the target operator validates
// authoritatively.
func (svc *ControllerService) ValidateBundleRef(ctx context.Context, ref *v1alpha1.ComposedBundleRef, namespace string) *ServiceError {
	if ref == nil {
		return nil
	}
	lookupNS := ref.Namespace
	if lookupNS == "" {
		lookupNS = namespace
	}
	if _, err := crdstore.Get[v1alpha1.ComposedBundle](ctx, svc.Store, ref.Name, lookupNS); err != nil {
		svc.Logger.Warn("controller references missing composed bundle",
			"bundle", ref.Name, "namespace", lookupNS, "error", err)
		return &ServiceError{Status: http.StatusBadRequest, Message: fmt.Sprintf("composedBundle %q not found in namespace %q (set spec.composedBundleRef.namespace if it lives elsewhere)", ref.Name, lookupNS)}
	}
	return nil
}

// controllerSvc builds the service view over the server's dependencies.
func (s *Server) controllerSvc() *ControllerService {
	return &ControllerService{
		Store:             s.deps.Store,
		Client:            s.deps.Client,
		LocalCluster:      s.deps.Brood.LocalCluster(),
		DashboardHost:     s.deps.DashboardHost,
		OperatorNamespace: s.deps.OperatorNamespace,
		ManagedNamespaces: s.deps.ManagedNamespaces,
		Logger:            s.deps.Logger,
	}
}

// controllerDetail is the single projection from a Controller CR to the
// ControllerDetail response shape, shared by the detail, create, and update
// handlers (both brood and local paths). The endpoint read uses ctx.
func (s *Server) controllerDetail(ctx context.Context, cr *v1alpha1.Controller, cluster string) controllerDetailResponse {
	resp := controllerDetailResponse{
		Spec:              cr.Spec,
		Name:              cr.Name,
		Namespace:         cr.Namespace,
		Cluster:           cluster,
		Phase:             string(cr.Status.Phase),
		Endpoint:          s.controllerEndpoint(ctx, cr, cluster),
		Headless:          v1alpha1.IsHeadless(cr),
		Version:           cr.Spec.Version,
		PowerState:        cr.Spec.PowerState,
		Hibernated:        cr.Status.Hibernated,
		RoutingMode:       cr.Spec.IngressSpec.RoutingMode(),
		ComposedBundleRef: cr.Spec.ComposedBundleRef,
		EffectiveBundle:   effectiveBundleFor(cr, s.ConfigOperatorNamespace(ctx, cluster)),
		Probes:            cr.Spec.Probes,
		MiteImageStatus:   buildMiteImageStatus(cr.Status.MiteStatus, cr.Status.Conditions),
		ProvisioningStep:  buildProvisioningStep(cr.Status.Conditions),
		ReconcileBlocked:  buildReconcileBlockedJSON(cr),
		Attention:         buildAttentionJSON(cr),
		PluginRoll:        PluginRoll(cr),
		PluginConflict:    buildPluginConflict(cr.Status.Conditions),
		PluginInventory:   buildPluginInventorySummary(cr.Status.PluginInventory),
		Kind:              controllerKind(cr),
		Cell:              buildCellStatusJSON(cr),
		Conditions:        buildConditionsJSON(cr.Status.Conditions),
	}
	if cr.Status.HibernatedAt != nil {
		resp.HibernatedAt = cr.Status.HibernatedAt.Format(time.RFC3339)
	}
	if cr.Spec.ReconciliationPolicy != nil {
		interval := ""
		if cr.Spec.ReconciliationPolicy.Interval != nil {
			interval = cr.Spec.ReconciliationPolicy.Interval.Duration.String()
		}
		resp.ReconciliationPolicy = &ReconciliationPolicyJSON{
			Mode:                string(cr.Spec.ReconciliationPolicy.Mode),
			Interval:            interval,
			MaxDeferSeconds:     cr.Spec.ReconciliationPolicy.MaxDeferSeconds,
			DrainTimeoutSeconds: cr.Spec.ReconciliationPolicy.DrainTimeoutSeconds,
		}
	}
	return resp
}

// writeServiceError maps a ServiceError onto the exact HTTP shapes the
// handlers emitted before the service extraction.
func (s *Server) writeServiceError(w http.ResponseWriter, serr *ServiceError) {
	switch {
	case serr.Conflicts != nil:
		s.writeJSON(w, serr.Status, map[string]interface{}{
			"error":     serr.Message,
			"conflicts": serr.Conflicts,
		})
	case serr.Checks != nil:
		s.writeJSON(w, serr.Status, map[string]interface{}{
			"error":  serr.Message,
			"checks": serr.Checks,
		})
	case serr.HolderCell != nil:
		s.writeJSON(w, serr.Status, map[string]interface{}{
			"error":      serr.Message,
			"holderCell": serr.HolderCell,
		})
	case serr.Problems != nil:
		s.writeJSON(w, serr.Status, map[string]any{
			"error":    serr.Message,
			"code":     serr.Code,
			"problems": serr.Problems,
		})
	case serr.Code != "":
		s.writeJSON(w, serr.Status, map[string]string{
			"error": serr.Message,
			"code":  serr.Code,
		})
	default:
		s.writeJSONError(w, serr.Status, serr.Message)
	}
}
