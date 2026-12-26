package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/controller/pluginlock"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items/lint"
)

// assembleCellState is what assembleCellContent computes for one cell tick:
// the merged items.yaml with no tenant credential, the tenant clouds to
// append to jenkins.clouds, the SYSTEM-scope credentials those clouds need,
// each tenant's pipeline-template fragment, each tenant folder's projected
// credentials, and the tenantWarnings to record. The merged items name
// each held tenant in their retain list.
type assembleCellState struct {
	ItemsYAML         string
	Clouds            []bundle.TenantCloud
	CloudCredentials  []tenantCloudCredential
	TemplateFragments []bundle.CellTemplateFragment
	FolderCredentials []bundle.CellFolderCredentials
	// Draining names the tenants whose folder the items leave out, in name order.
	Draining []string
	Warnings []v1alpha1.TenantWarning
	// SameIDUndecided is true when a Secret has the id of a declaration and the
	// plugin of the cell is not known. The Secret is then in the credentials.
	SameIDUndecided bool
}

// assembleCellContent runs the tenant items pipeline (design D7) plus
// tenant credential, folder, and cloud assembly (D8, D10, D11) for a cell.
// tenants is task 8.11a's placed-tenant listing, read once per tick. coreSet
// is the cell's resolved plugin set. templateBase is the cell's
// jenkins.yaml with the cell bundle's own pipeline templates in it; a
// tenant fragment must load against it.
//
// All projected credentials of the cell share one byte budget. Tenants are
// taken in name order, so the same inputs skip the same credentials.
//
// Each non-draining tenant's items pass every check on their own. A tenant
// that fails one is held: its folder is absent from the merged items and
// named in the manifest's retain list, so the mite keeps the folder as it
// is. The other tenants still get their push. A hold never deletes a job,
// because an absent folder in a sync manifest is otherwise deleted.
//
// A read error for a non-draining tenant's bundle fails the assembly. It
// is a fault of the API read, not of the tenant content, and a hold would
// push the tenant's cloud with no pod template and drop its templates. A
// failed read of a credential Secret fails the assembly too: the items name
// the credential, and a push without it breaks each build that needs it.
func (r *Reconciler) assembleCellContent(ctx context.Context, cr *v1alpha1.Controller, tenants []*v1alpha1.Tenant, coreSet []pluginlock.PluginEntry, templateBase string) (assembleCellState, error) {
	var (
		manifests     []*items.Manifest
		clouds        []bundle.TenantCloud
		creds         []tenantCloudCredential
		fragments     []bundle.CellTemplateFragment
		folderCrd     []bundle.CellFolderCredentials
		held          []string
		drainingNames []string
		warnings      []v1alpha1.TenantWarning
		undecided     bool
	)

	hold := func(tenant string, fault error) {
		held = append(held, tenant)
		warnings = append(warnings, v1alpha1.TenantWarning{
			Tenant:  tenant,
			Reason:  v1alpha1.TenantReasonItemsHeld,
			Message: fmt.Sprintf("tenant folder held: %v", fault),
		})
		if r.Logger != nil {
			r.Logger.Warn("cell content: tenant items fail a check; holding the tenant folder",
				"tenant", tenant, "error", fault)
		}
	}

	ordered := slices.Clone(tenants)
	slices.SortFunc(ordered, func(a, b *v1alpha1.Tenant) int { return strings.Compare(a.Name, b.Name) })
	budget := newCellCredentialBudget(cellCredentialBudgetBytes)
	var plugin declarationReader
	if r.cellHasDeclarations(cr, ordered) {
		plugin.reads, plugin.known = pluginReadsDeclarations(r.miteTransport.Snapshot(cr.Namespace, cr.Name))
		plugin.over = r.pluginLimitReached(cr, r.pluginNow())
	}

	for _, tenant := range ordered {
		if tenant.Spec.Pipelines == nil {
			// A Tenant can carry a stale entry in status.cell.tenants for one
			// tick after spec.pipelines is cleared; teardown is what
			// removes it from the list, so this is a skip, not a failure.
			continue
		}
		agentNamespace := tenant.Spec.Pipelines.AgentNamespace
		draining := tenantIsDrainingFromCell(tenant, cr)
		if draining {
			drainingNames = append(drainingNames, tenant.Name)
		}

		// A draining tenant still reads its bundle, because its cloud keeps
		// the lifted pod templates. A read fault for a draining tenant
		// lifts nothing and does not fail the cell.
		data, err := r.readTenantBundleContent(ctx, tenant)
		var notReady error
		if errors.Is(err, errTenantBundleNotReady) {
			notReady, err = err, nil
		}
		if err != nil {
			if !draining {
				return assembleCellState{}, fmt.Errorf("tenant %q: %w", tenant.Name, err)
			}
			if r.Logger != nil {
				r.Logger.Warn("cell content: draining tenant bundle unreadable; lifting no pod template",
					"tenant", tenant.Name, "error", err)
			}
			data = nil
		}
		lifted, bundleWarnings := tenantBundleCloudContent(tenant.Name, agentNamespace, data, tenant.Spec.Pipelines.ServiceAccounts)
		warnings = append(warnings, bundleWarnings...)

		// A draining tenant loses only its folder here. That is what
		// converges the voluntary move's idle test (design D4): no new
		// build can start, because the job is gone. Its cloud and cloud
		// credential stay until the tenant leaves status.cell.tenants, so
		// a build already running when the folder disappeared can still
		// provision an agent. A draining tenant is never held, because a
		// held folder would never drain.
		if !draining {
			declared := r.declaredCredentialKinds(tenant)
			if len(declared) > 0 && !plugin.reads {
				if w, ok := unservedWarning(tenant, plugin.known, plugin.over); ok {
					warnings = append(warnings, w)
				}
			}
			fragment, templateFindings := bundle.LintTenantTemplates(data["pipeline-templates.yaml"])
			// Two tenant folders never overlap, so two tenant fragments never
			// conflict: each fragment loads against the cell's own base only.
			_, fragErr := bundle.InjectPipelineTemplates(templateBase, fragment, tenant.Name)
			rerooted, err := materializeTenantManifest(tenant.Name, data, coreSet)
			if notReady != nil {
				err = notReady
			}
			if err == nil && fragErr != nil {
				err = fmt.Errorf("pipeline-templates.yaml: %w", fragErr)
			}
			if err == nil && len(templateFindings) > 0 {
				err = fmt.Errorf("pipeline template lint failed: %s", lint.Summary(templateFindings))
			}
			if err != nil {
				hold(tenant.Name, err)
			} else {
				folder := &rerooted.Items[0]

				// Projected onto a separate folder item and carried: a value
				// from a tenant Secret must not reach ResolveVars or the
				// unresolved-variable check, which run on ItemsYAML after this.
				projected := &items.Item{Kind: folder.Kind, Name: folder.Name}
				credWarnings, sameID, err := r.projectTenantCredentials(ctx, tenant.Name, agentNamespace, projected, declared, plugin)
				if err != nil {
					return assembleCellState{}, err
				}
				undecided = undecided || sameID
				warnings = append(warnings, credWarnings...)
				prop := folderCredentialsPropertyOf(projected)
				charged, budgetWarnings := budget.trim(tenant.Name, prop)
				// A library names a credential that its folder cannot see.
				// That tenant is held, and none of its content is carried,
				// so its bytes return to the budget and its skips go unreported.
				if err := checkFolderLibraryCredentials(rerooted, prop.FolderCredentials, declared); err != nil {
					budget.refund(charged)
					hold(tenant.Name, err)
				} else {
					warnings = append(warnings, budgetWarnings...)
					if len(prop.FolderCredentials) > 0 {
						folderCrd = append(folderCrd, bundle.CellFolderCredentials{Folder: folder.Name, Entries: prop.FolderCredentials})
					}

					folder.Properties = append(folder.Properties, items.Property{
						Kubernetes: &items.KubernetesFolderProperty{PermittedClouds: []string{tenant.Name}},
					})

					manifests = append(manifests, rerooted)
				}
			}

			// A tenant held for its items keeps its template fragment, so
			// the held jobs can still name a template of the tenant. A
			// fragment that does not load is dropped, because it would
			// fail the cell for every tenant. A template that fails the
			// lint is dropped from the fragment; the tenant's other
			// templates stay.
			if fragErr == nil && strings.TrimSpace(fragment) != "" {
				fragments = append(fragments, bundle.CellTemplateFragment{
					Folder:        tenant.Name,
					TemplatesYAML: fragment,
				})
			}
		}

		// The cloud names the agent Service of the slot this cell holds
		// for the tenant. A standby holds no slot, so its cloud names
		// slot 0's Service: the cloud must exist before a promotion flips
		// the selector, or a first resumed build would find no cloud to
		// provision from. A standby never launches an agent, because the
		// claim fence answers NOT_HOME for every job.
		cred, err := r.tenantCloudCredentialFor(ctx, tenant, agentNamespace)
		if err != nil {
			return assembleCellState{}, err
		}
		// A Tenant with no credential yet gets no cloud, so no build can
		// start on a cloud with no valid token. The other Tenants still
		// get theirs.
		if cred == nil {
			continue
		}
		agentEndpoint := tenantAgentEndpoint(tenant.Name, cr.Namespace, tenantSlotOnCell(tenant, cr))
		clouds = append(clouds, tenantCloudFor(tenant.Name, agentNamespace, agentEndpoint, cred.ID, lifted))
		creds = append(creds, *cred)
	}

	merged, err := items.Merge(manifests)
	if err != nil {
		return assembleCellState{}, err
	}
	sort.Strings(held)
	merged.Retain = held

	out, err := yaml.Marshal(merged)
	if err != nil {
		return assembleCellState{}, fmt.Errorf("marshal cell items: %w", err)
	}

	return assembleCellState{
		ItemsYAML:         string(out),
		Clouds:            clouds,
		CloudCredentials:  creds,
		TemplateFragments: fragments,
		FolderCredentials: folderCrd,
		Draining:          drainingNames,
		Warnings:          warnings,
		SameIDUndecided:   undecided,
	}, nil
}

// errTenantBundleNotReady reports a tenant whose composedBundleRef names a
// bundle that is missing or has not materialized yet. A non-draining
// tenant is held for it: an empty folder in a sync manifest would delete
// every job the tenant already has on the cell.
var errTenantBundleNotReady = errors.New("tenant bundle is missing or not materialized")

// readTenantBundleContent reads a tenant's materialized content ConfigMap
// (design D7 step 1, tenant-isolation). An unset composedBundleRef returns
// nil data and no error, so the tenant gets an empty folder and no
// template. A missing bundle, or a bundle that has not materialized yet,
// returns nil data and an error that wraps errTenantBundleNotReady. Any
// other read error, of the bundle or of its ConfigMap, returns an error
// that does not wrap it.
func (r *Reconciler) readTenantBundleContent(ctx context.Context, tenant *v1alpha1.Tenant) (map[string]string, error) {
	ref := tenant.Spec.Pipelines.ComposedBundleRef
	if ref == nil {
		return nil, nil
	}
	name := ref.Namespace + "/" + ref.Name

	cb, err := r.getComposedBundle(ctx, ref.Name, ref.Namespace)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: %s is not found", errTenantBundleNotReady, name)
	}
	if err != nil {
		return nil, err
	}
	if cb.Status.ContentRef == "" {
		return nil, fmt.Errorf("%w: %s has no content yet", errTenantBundleNotReady, name)
	}

	data, err := r.client.GetConfigMap(ctx, cb.Status.ContentRef, cb.Namespace)
	if err != nil {
		return nil, fmt.Errorf("read tenant bundle content configmap %s: %w", cb.Status.ContentRef, err)
	}
	return data, nil
}

// tenantBundleCloudContent lifts the pod templates of a tenant's
// jenkins.yaml for its cloud, with the tenant's own variables.yaml, and
// returns the lift's warnings. It also records a BundleKeysIgnored warning
// for a non-empty plugins.yaml or rbac.yaml, which a cell never applies.
// It runs for a draining tenant too.
func tenantBundleCloudContent(tenant, agentNamespace string, data map[string]string, listed []string) ([]bundle.TenantCloudTemplate, []v1alpha1.TenantWarning) {
	lift := liftTenantPodTemplates(tenant, agentNamespace, data["jenkins.yaml"], bundle.ParseVariables(data["variables.yaml"]), listed)
	warnings := lift.Warnings
	for _, key := range []string{"plugins.yaml", "rbac.yaml"} {
		if strings.TrimSpace(data[key]) != "" {
			warnings = append(warnings, v1alpha1.TenantWarning{
				Tenant:  tenant,
				Reason:  v1alpha1.TenantReasonBundleKeysIgnored,
				Message: fmt.Sprintf("tenant bundle key %q is ignored on a cell", key),
			})
		}
	}
	// A declared top-level item key that a cell does not apply is named
	// here. An undefined key or root holds the tenant instead, in
	// materializeTenantManifest. A parse fault also holds it there.
	if _, declared, err := bundle.SplitDroppedItemKeys(data); err == nil {
		for _, d := range declared {
			if d.Key == "root" {
				continue
			}
			warnings = append(warnings, v1alpha1.TenantWarning{
				Tenant:  tenant,
				Reason:  v1alpha1.TenantReasonBundleKeysIgnored,
				Message: fmt.Sprintf("tenant item manifest key %q from %s is ignored on a cell", d.Key, d.Source),
			})
		}
	}
	return lift.Templates, warnings
}

// materializeTenantManifest returns a tenant's items.yaml re-rooted under
// its folder, or the first check it fails. The item checks come from
// bundle.TenantItemsManifest: the dropped item keys, a strict parse of
// the tenant's own variables, and the cell lint rules. The plugin-set
// checks run here only, because they need the cell's coreSet. Nil data
// gives an empty folder.
func materializeTenantManifest(tenant string, data map[string]string, coreSet []pluginlock.PluginEntry) (*items.Manifest, error) {
	rerooted, err := bundle.TenantItemsManifest(tenant, data)
	if err != nil {
		return nil, err
	}
	if err := checkBranchBuildStrategiesManifest(rerooted, coreSet); err != nil {
		return nil, err
	}
	if err := checkFolderLibraryPluginsManifest(rerooted, coreSet); err != nil {
		return nil, err
	}
	if err := checkGiteaPluginManifest(rerooted, coreSet); err != nil {
		return nil, err
	}
	return rerooted, nil
}

// secretObjectReader is implemented by ResourceClient backends that read a
// whole Secret. ClientsetClient implements it. It is checked with a type
// assertion, so the ResourceClient interface does not grow.
type secretObjectReader interface {
	GetSecretObject(ctx context.Context, name, namespace string) (*corev1.Secret, error)
}

// tenantLauncherToken returns the token of the cloud identity of a tenant. It
// returns "" when the Secret is absent, belongs to another owner, or has no
// token yet. A read error other than NotFound is returned.
func (r *Reconciler) tenantLauncherToken(ctx context.Context, tenant *v1alpha1.Tenant) (string, error) {
	reader, ok := r.client.(secretObjectReader)
	if !ok {
		return "", nil
	}
	secret, err := reader.GetSecretObject(ctx, tenantLauncherTokenSecretName(tenant.Name), r.getOperatorNamespace())
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if secret == nil || !tenantOwnsObject(secret, tenant) {
		return "", nil
	}
	return string(secret.Data["token"]), nil
}

// tenantLauncherCredentialID returns the credential id of a cloud that uses
// the token of the cloud identity. The id holds the first eight hex
// characters of the SHA-256 hash of the token, and never the token itself.
// The kubernetes plugin keeps its client for ten minutes and knows it by the
// credential id. The id therefore changes with the token.
func tenantLauncherCredentialID(tenant, token string) string {
	sum := sha256.Sum256([]byte(token))
	return tenantLauncherName(tenant) + "-" + hex.EncodeToString(sum[:4])
}

// tenantCloudCredentialFor returns the SYSTEM-scope credential of a tenant
// cloud (design D4, D5). The token of the cloud identity wins, and its
// credential id follows the token. With no such token, the old token of
// varroa-agent-<tenant> is used, with its old id. It returns nil, with no
// error, when neither token exists. An API read error fails the assembly, and
// the cell keeps its last pushed state.
func (r *Reconciler) tenantCloudCredentialFor(ctx context.Context, tenant *v1alpha1.Tenant, agentNamespace string) (*tenantCloudCredential, error) {
	launcher, err := r.tenantLauncherToken(ctx, tenant)
	if err != nil {
		return nil, fmt.Errorf("tenant %q: read the token Secret %q: %w", tenant.Name, tenantLauncherTokenSecretName(tenant.Name), err)
	}
	if launcher != "" {
		return &tenantCloudCredential{ID: tenantLauncherCredentialID(tenant.Name, launcher), Secret: launcher}, nil
	}
	oldName := tenantAgentTokenSecretName(tenant.Name)
	data, err := r.client.GetSecret(ctx, oldName, agentNamespace)
	// Forbidden is the answer for a namespace that the operator does not manage.
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tenant %q: read the token Secret %q: %w", tenant.Name, oldName, err)
	}
	if len(data["token"]) == 0 {
		return nil, nil
	}
	return &tenantCloudCredential{ID: tenantCloudCredentialID(tenant.Name), Secret: string(data["token"])}, nil
}

// recordCellTenantWarnings rebuilds cr.Status.Cell.TenantWarnings' entries
// for reasons BundleKeysIgnored, PodTemplateSkipped, CredentialSkipped, and
// ItemsHeld
// from fresh, leaving every other reason's entries (e.g.
// HibernationIgnored) untouched (design D4: "Both reconcilers rebuild their
// whole list each tick").
func recordCellTenantWarnings(cr *v1alpha1.Controller, fresh []v1alpha1.TenantWarning) {
	if cr.Status.Cell == nil {
		cr.Status.Cell = &v1alpha1.CellStatus{}
	}
	cr.Status.Cell.TenantWarnings = replaceTenantWarnings(cr.Status.Cell.TenantWarnings,
		v1alpha1.TenantReasonBundleKeysIgnored, filterTenantWarnings(fresh, v1alpha1.TenantReasonBundleKeysIgnored))
	cr.Status.Cell.TenantWarnings = replaceTenantWarnings(cr.Status.Cell.TenantWarnings,
		v1alpha1.TenantReasonPodTemplateSkipped, filterTenantWarnings(fresh, v1alpha1.TenantReasonPodTemplateSkipped))
	cr.Status.Cell.TenantWarnings = replaceTenantWarnings(cr.Status.Cell.TenantWarnings,
		v1alpha1.TenantReasonCredentialSkipped, filterTenantWarnings(fresh, v1alpha1.TenantReasonCredentialSkipped))
	cr.Status.Cell.TenantWarnings = replaceTenantWarnings(cr.Status.Cell.TenantWarnings,
		v1alpha1.TenantReasonItemsHeld, filterTenantWarnings(fresh, v1alpha1.TenantReasonItemsHeld))
}

// dropKeptTenants removes each tenant that appliedTenantsAfterItemsApply
// keeps from status.cell.appliedTenants: the held tenants and the tenants
// that own a refused item. updateCellInstance calls it when the cell's pod
// changes. The new pod starts with an empty home and holds no folder for
// these tenants. A later walk adds a refused tenant back only when all of
// its items apply.
func dropKeptTenants(cell *v1alpha1.CellStatus) {
	kept := heldTenants(cell)
	for tenant := range refusedTenants(cell) {
		kept[tenant] = true
	}
	if len(kept) == 0 {
		return
	}
	remaining := cell.AppliedTenants[:0:0]
	for _, tenant := range cell.AppliedTenants {
		if !kept[tenant] {
			remaining = append(remaining, tenant)
		}
	}
	cell.AppliedTenants = sortedTenantCopy(remaining)
}

// heldTenants answers the tenants that have an ItemsHeld entry.
func heldTenants(cell *v1alpha1.CellStatus) map[string]bool {
	held := make(map[string]bool)
	for _, w := range cell.TenantWarnings {
		if w.Reason == v1alpha1.TenantReasonItemsHeld {
			held[w.Tenant] = true
		}
	}
	return held
}

// refusedTenants answers the tenants that have an ItemsApplyFailed entry.
func refusedTenants(cell *v1alpha1.CellStatus) map[string]bool {
	refused := make(map[string]bool)
	for _, w := range cell.TenantWarnings {
		if w.Reason == v1alpha1.TenantReasonItemsApplyFailed {
			refused[w.Tenant] = true
		}
	}
	return refused
}

// appliedTenantsAfterItemsApply answers status.cell.appliedTenants after an
// items apply that walked every item. The walk can refuse some items and
// still complete. A held tenant keeps its previous state. A held tenant that
// was applied still has its folder on the cell, so it must not read as
// drained. A held tenant that was never applied has no folder, so it must not
// read as applied. The held set is the ItemsHeld entries, which the same
// resolve that produced the desired state wrote.
//
// A tenant that owns a refused item keeps its previous state too. Its earlier
// folder stays on the cell, and a new folder is not complete. A refused path
// that no tenant owns changes no tenant.
//
// A draining tenant is never applied: the pushed desired state has no folder
// for it, and status.cell.drainingTenants names it.
func appliedTenantsAfterItemsApply(cell *v1alpha1.CellStatus, refusedPaths []string) []string {
	kept := heldTenants(cell)
	for tenant := range partitionJobPathsByTenant(refusedPaths, cell.Tenants) {
		kept[tenant] = true
	}
	applied := make([]string, 0, len(cell.Tenants))
	for _, tenant := range cell.Tenants {
		if slices.Contains(cell.DrainingTenants, tenant) {
			continue
		}
		if !kept[tenant] || slices.Contains(cell.AppliedTenants, tenant) {
			applied = append(applied, tenant)
		}
	}
	return sortedTenantCopy(applied)
}

// filterTenantWarnings returns the subset of in with the given reason.
func filterTenantWarnings(in []v1alpha1.TenantWarning, reason string) []v1alpha1.TenantWarning {
	var out []v1alpha1.TenantWarning
	for _, w := range in {
		if w.Reason == reason {
			out = append(out, w)
		}
	}
	return out
}

// recordCellDrainingTenants writes the draining set of the pushed desired
// state. Call it only where status.desiredStateHash takes the pushed hash.
// A controller that is not a cell keeps no draining set. The set needs no
// truncation: it is a subset of status.cell.tenants, which holds at most 64
// items. A draining tenant dropped from it would enter AppliedTenants on the
// next items walk.
func recordCellDrainingTenants(status *v1alpha1.ControllerStatus, cell bool, draining []string) {
	if !cell {
		return
	}
	if status.Cell == nil {
		if len(draining) == 0 {
			return
		}
		status.Cell = &v1alpha1.CellStatus{}
	}
	status.Cell.DrainingTenants = sortedTenantCopy(draining)
}
