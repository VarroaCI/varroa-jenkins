package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/pmezard/go-difflib/difflib"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
)

// previewRequest is the JSON body for POST /controllers/{ns}/{name}/preview.
type previewRequest struct {
	PodOverrides    *v1alpha1.PodOverrides    `json:"podOverrides"`
	Probes          *v1alpha1.ProbesSpec      `json:"probes"`
	ResourceOverlay *v1alpha1.ResourceOverlay `json:"resourceOverlay"`
	Baseline        string                    `json:"baseline"`
}

// previewResult is the JSON body of a preview. BaselineUsed is "live" only
// when each compared object was compared with its live state. Resources holds
// the state of each object.
type previewResult struct {
	Merged       map[string]string               `json:"merged"`
	Diff         map[string]string               `json:"diff"`
	Warnings     []warningItem                   `json:"warnings"`
	BaselineUsed string                          `json:"baselineUsed"`
	Resources    map[string]previewResourceState `json:"resources"`
}

// previewResourceState names what one object was compared with. State is one of
// the bus.PreviewState values. Message explains unreadable and notBuilt.
type previewResourceState struct {
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

type warningItem struct {
	Resource string `json:"resource"`
	Path     string `json:"path"`
	Message  string `json:"message"`
}

// handlePreviewController answers what the operator of the cluster writes for a
// draft overlay. The operator builds and compares the objects, so the BFF
// needs no right to read a workload object, and a member cluster works too.
func (s *Server) handlePreviewController(w http.ResponseWriter, r *http.Request, cluster, namespace, name string) {
	ctx := r.Context()
	claims := auth.ClaimsFromContext(ctx)
	cr, err := s.controllerOrAbsent(ctx, cluster, namespace, name)
	if err != nil {
		writeBroodError(w, err)
		return
	}

	// Normally previewing requires "update" rights on the (existing) controller.
	// But a controller that doesn't exist yet (e.g. previewed from the create
	// wizard) has nothing live to leak or mutate, so a "create" grant suffices.
	// A failed lookup already returned above, so a nil cr only ever means
	// "confirmed absent".
	authorized := s.deps.Authorizer != nil && s.deps.Authorizer.CanUpdateController(claims, s.deps.ControllerTarget(ctx, cluster, namespace, name))
	if !authorized && cr == nil && s.deps.Authorizer != nil {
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

	// Validate (patch-parse only): any parse failure → 400.
	if err := validatePreviewPatches(req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	draft, err := json.Marshal(v1alpha1.ControllerSpec{
		PodOverrides: req.PodOverrides, Probes: req.Probes, ResourceOverlay: req.ResourceOverlay,
	})
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	busReq := bus.ControllersPreviewRequest{Namespace: namespace, Name: name, Baseline: bus.PreviewBaselineLive, Draft: draft}
	if req.Baseline == bus.PreviewBaselineBase {
		busReq.Baseline = bus.PreviewBaselineBase
	}
	if cr != nil {
		busReq.UID = string(cr.UID)
	}
	resp, err := s.deps.Brood.PreviewController(ctx, cluster, busReq)
	if err != nil {
		s.deps.Logger.Error("controller preview failed", "cluster", cluster, "namespace", namespace, "name", name, "error", err)
		writeBroodError(w, err)
		return
	}
	result, err := newPreviewResult(resp.Resources)
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	ws, _ := overlay.ScanOverrides(req.PodOverrides, req.ResourceOverlay)
	for _, item := range ws {
		result.Warnings = append(result.Warnings, warningItem{Resource: item.Resource, Path: item.Path, Message: item.Message})
	}
	s.writeJSON(w, http.StatusOK, result)
}

// controllerOrAbsent reads a Controller of any cluster. It returns nil and no
// error only when the API server of that cluster confirms that the Controller
// does not exist.
func (s *Server) controllerOrAbsent(ctx context.Context, cluster, namespace, name string) (*v1alpha1.Controller, error) {
	if cluster == s.deps.Brood.LocalCluster() {
		cr, err := crdstore.Get[v1alpha1.Controller](ctx, s.deps.Store, name, namespace)
		if k8serrors.IsNotFound(err) {
			return nil, nil
		}
		return cr, err
	}
	cr, err := s.deps.Brood.Get(ctx, cluster, namespace, name)
	var refused *BroodError
	if errors.As(err, &refused) && refused.Code == bus.CodeNotFound {
		return nil, nil
	}
	if err == nil && cr == nil {
		return nil, fmt.Errorf("get controller %s/%s/%s: empty reply", cluster, namespace, name)
	}
	return cr, err
}

// newPreviewResult diffs the two sides of each object that the operator built.
func newPreviewResult(resources map[string]bus.PreviewedResource) (*previewResult, error) {
	result := &previewResult{
		Merged:       map[string]string{},
		Diff:         map[string]string{},
		Warnings:     []warningItem{},
		BaselineUsed: bus.PreviewBaselineBase,
		Resources:    map[string]previewResourceState{},
	}
	live := 0
	for key, res := range resources {
		result.Resources[key] = previewResourceState{State: res.State, Message: res.Message}
		if res.State == bus.PreviewStateNotBuilt {
			continue
		}
		diff, err := diffYAML(res.Before, res.After)
		if err != nil {
			return nil, fmt.Errorf("diff %s: %w", key, err)
		}
		result.Merged[key] = res.After
		result.Diff[key] = diff
		if res.State == bus.PreviewStateLive {
			live++
		}
	}
	if live > 0 && live == len(result.Merged) {
		result.BaselineUsed = bus.PreviewBaselineLive
	}
	return result, nil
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

// diffYAML returns the unified diff of two YAML texts with three lines of
// context. Equal texts give "".
func diffYAML(before, after string) (string, error) {
	lines := func(text string) []string { return difflib.SplitLines(strings.TrimSuffix(text, "\n")) }
	return difflib.GetUnifiedDiffString(difflib.UnifiedDiff{A: lines(before), B: lines(after), Context: 3})
}
