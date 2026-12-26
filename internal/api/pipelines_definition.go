package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/bundle/pipelinetemplate"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items/lint"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// declaredByJSON is the Defined by card's provenance data: which input of
// the composed bundle declared this job. Kind names the input's union
// branch. Every key below is complete; no other key exists.
type declaredByJSON struct {
	Kind        string              `json:"kind"`
	Name        string              `json:"name"`
	Revision    string              `json:"revision,omitempty"`
	Bundle      bundleRefJSON       `json:"bundle"`
	RepoURL     string              `json:"repoURL,omitempty"`
	Forge       string              `json:"forge,omitempty"`
	Path        string              `json:"path,omitempty"`
	OCIRef      string              `json:"ociRef,omitempty"`
	CatalogItem *catalogItemRefJSON `json:"catalogItem,omitempty"`
}

// bundleRefJSON names the ComposedBundle CR that owns a declaring input.
type bundleRefJSON struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// catalogItemRefJSON names the CatalogItem an itemRef input references,
// at the namespace it actually resolved in.
type catalogItemRefJSON struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// composedBundleContent reads one ComposedBundle and its content
// ConfigMap by name and namespace. It returns the bundle with a nil map,
// and no error, when the bundle holds no content reference or its
// ConfigMap is absent: a tenant with no catalog template still serves
// record-derived data alone. It returns a nil bundle, with no error, when
// the bundle itself is absent.
func (s *Server) composedBundleContent(ctx context.Context, bundleName, bundleNamespace string) (*v1alpha1.ComposedBundle, map[string]string, error) {
	cb, err := crdstore.Get[v1alpha1.ComposedBundle](ctx, s.deps.Store, bundleName, bundleNamespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if cb.Status.ContentRef == "" {
		return cb, nil, nil
	}

	cm, err := s.deps.Client.GetConfigMap(ctx, cb.Status.ContentRef, bundleNamespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return cb, nil, nil
		}
		return cb, nil, err
	}
	return cb, cm, nil
}

// controllerBundleContent reads ref's controller, its composed bundle, and
// the bundle's content ConfigMap. It returns nil for every value, with no
// error, when ref names no controller or the controller cannot be found. It
// returns the controller with a nil bundle and a nil map when the bundle
// cannot be found, and the controller and the bundle with a nil map when
// the ConfigMap cannot be found. A tenant with no catalog template still
// serves record-derived data alone.
func (s *Server) controllerBundleContent(ctx context.Context, ref TenantRef) (*v1alpha1.Controller, *v1alpha1.ComposedBundle, map[string]string, error) {
	if ref.Controller == "" {
		return nil, nil, nil, nil
	}
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, s.deps.Store, ref.Controller, ref.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, err
	}

	bundleName := v1alpha1.StarterBundleName
	bundleNamespace := s.deps.OperatorNamespace
	if cr.Spec.ComposedBundleRef != nil {
		bundleName = cr.Spec.ComposedBundleRef.Name
		bundleNamespace = cr.Spec.ComposedBundleRef.Namespace
		if bundleNamespace == "" {
			bundleNamespace = cr.Namespace
		}
	}

	cb, cm, err := s.composedBundleContent(ctx, bundleName, bundleNamespace)
	if err != nil {
		return cr, cb, nil, err
	}
	return cr, cb, cm, nil
}

// tenantPipelineBundleContent reads a placed Tenant's own composed bundle and
// its content ConfigMap, named by Tenant.spec.pipelines.composedBundleRef.
// A Tenant that the local store does not hold, and that ref.Cluster names
// as a member, is read live from that member, and the member reports
// whether any of its member cells holds the Tenant. A local Tenant reports the
// same hold through controller.TenantHeld. It returns a nil bundle and a nil map, with no error, when the
// Tenant, its pipelines spec, its bundle ref, or the bundle's ConfigMap
// cannot be found: a tenant with no catalog template still serves
// record-derived data alone.
func (s *Server) tenantPipelineBundleContent(ctx context.Context, ref TenantRef) (*v1alpha1.ComposedBundle, map[string]string, bool, error) {
	cb, cm, held, _, err := s.tenantPipelineBundleSource(ctx, ref)
	return cb, cm, held, err
}

// tenantPipelineBundleSource is tenantPipelineBundleContent with one more
// value. The fourth value names the cluster that holds the Tenant. It is
// empty when the local store holds the Tenant, and ref.Cluster when the
// member path ran. holder names the cluster that holds cb, so its
// CatalogItems and its cell are read on that cluster.
func (s *Server) tenantPipelineBundleSource(ctx context.Context, ref TenantRef) (*v1alpha1.ComposedBundle, map[string]string, bool, string, error) {
	if ref.TenantName == "" {
		return nil, nil, false, "", nil
	}
	tenant, err := crdstore.Get[v1alpha1.Tenant](ctx, s.deps.Store, ref.TenantName, "")
	if err != nil {
		if k8serrors.IsNotFound(err) {
			if !s.isLocalCluster(ref.Cluster) {
				cb, cm, held, err := s.memberTenantBundleContent(ctx, ref)
				return cb, cm, held, ref.Cluster, err
			}
			return nil, nil, false, "", nil
		}
		return nil, nil, false, "", err
	}
	if tenant.Spec.Pipelines == nil || tenant.Spec.Pipelines.ComposedBundleRef == nil {
		return nil, nil, false, "", nil
	}
	bundleRef := tenant.Spec.Pipelines.ComposedBundleRef
	cb, cm, err := s.composedBundleContent(ctx, bundleRef.Name, bundleRef.Namespace)
	if err != nil || cm == nil || !s.isLocalCluster(ref.Cluster) {
		return cb, cm, false, "", err
	}
	held, err := controller.TenantHeld(ctx, s.deps.Store, tenant)
	return cb, cm, held, "", err
}

// memberTenantBundleContent reads a Tenant that only a member cluster holds,
// over that member's bundles.tenantcontent subject. A member that holds no
// such Tenant answers a nil bundle, a nil map, and held false, with no error.
func (s *Server) memberTenantBundleContent(ctx context.Context, ref TenantRef) (*v1alpha1.ComposedBundle, map[string]string, bool, error) {
	if s.deps.ConfigBrood == nil {
		return nil, nil, false, nil
	}
	cb, content, held, err := s.deps.ConfigBrood.GetTenantBundleContent(ctx, ref.Cluster, ref.TenantName)
	var be *BroodError
	if errors.As(err, &be) && be.Code == bus.CodeNotFound {
		return nil, nil, false, nil
	}
	return cb, content, held, err
}

// tenantController returns ref's controller, or nil when it does not
// exist. A non-empty holder names the cluster that holds the Tenant (see
// tenantPipelineBundleSource), and the cell is read from that cluster
// through Brood.Get. A member read that fails with an error other than
// not-found is logged and answers nil, so the definition keeps its other
// fields. A local read error is returned.
func (s *Server) tenantController(ctx context.Context, ref TenantRef, holder string) (*v1alpha1.Controller, error) {
	if ref.Controller == "" {
		return nil, nil
	}
	if holder != "" {
		if s.deps.Brood == nil {
			return nil, nil
		}
		cr, err := s.deps.Brood.Get(ctx, holder, ref.Namespace, ref.Controller)
		if err == nil {
			return cr, nil
		}
		var be *BroodError
		if k8serrors.IsNotFound(err) || (errors.As(err, &be) && be.Code == bus.CodeNotFound) {
			return nil, nil
		}
		s.deps.Logger.Warn("member cell read failed", "cluster", holder, "cell", ref.Controller, "error", err)
		return nil, nil //nolint:nilerr // the failed read is logged above; the definition keeps its other fields
	}
	cr, err := crdstore.Get[v1alpha1.Controller](ctx, s.deps.Store, ref.Controller, ref.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return cr, nil
}

// controllerItemManifest reads and parses the items.yaml that declares
// ref's jobs. A placed Tenant (ref.Folder set) reads its own tenant bundle.
// It runs bundle.TenantItemsManifest (the dropped-key, strict-parse,
// re-root, and cell-lint checks) and the template lint, as the cell does.
// It declares no job when either check fails, or when the tenant's cell
// records an ItemsHeld hold for the tenant on any member cell (see
// controller.TenantHeld). The
// plugin-set, template fragment, and credential checks run only on the
// cell, and the read follows them through that hold. The gate
// is ref.Folder, so a placed Tenant with no local controller is covered. A synthetic
// single-controller tenant (ref.Folder empty) reads its controller's
// bundle and parses it leniently. It returns the bundle it read, and a
// nil manifest, with no error, when the controller, the bundle, or an
// items.yaml key cannot be found, or when the manifest fails to parse: a
// tenant with no declared item still serves record-derived data alone.
// tenantItemManifest also returns the cluster that holds the Tenant.
func (s *Server) controllerItemManifest(ctx context.Context, ref TenantRef) (*v1alpha1.Controller, *v1alpha1.ComposedBundle, *items.Manifest, error) {
	cr, cb, _, manifest, err := s.tenantItemManifest(ctx, ref)
	return cr, cb, manifest, err
}

// tenantItemManifest is controllerItemManifest with one more value: the
// cluster that holds the Tenant (see tenantPipelineBundleSource). It is empty
// for a local Tenant and for a synthetic single-controller tenant.
func (s *Server) tenantItemManifest(ctx context.Context, ref TenantRef) (*v1alpha1.Controller, *v1alpha1.ComposedBundle, string, *items.Manifest, error) {
	var (
		cr     *v1alpha1.Controller
		cb     *v1alpha1.ComposedBundle
		cm     map[string]string
		held   bool
		holder string
		err    error
	)
	if ref.Folder != "" {
		// A placed Tenant never reads the cell's bundle. The cell is read
		// on the cluster that holds the Tenant, for its version and for the
		// cell's hold on the Tenant.
		cb, cm, held, holder, err = s.tenantPipelineBundleSource(ctx, ref)
		if err != nil {
			return nil, cb, holder, nil, err
		}
		cr, err = s.tenantController(ctx, ref, holder)
		if err != nil {
			return nil, cb, holder, nil, err
		}
	} else {
		cr, cb, cm, err = s.controllerBundleContent(ctx, ref)
	}
	if err != nil {
		return cr, cb, holder, nil, err
	}
	if cm == nil {
		return cr, cb, holder, nil, nil
	}
	content, ok := cm["items.yaml"]
	if !ok || content == "" {
		return cr, cb, holder, nil, nil
	}
	if ref.Folder != "" {
		// The hold comes from tenantPipelineBundleSource: for a local Tenant
		// through controller.TenantHeld, for a member Tenant through the
		// tenantcontent reply.
		if held {
			s.deps.Logger.Debug("the cell holds the tenant; declaring no job", "tenant", ref.TenantName)
			return cr, cb, holder, nil, nil
		}
		manifest, err := bundle.TenantItemsManifest(ref.Folder, cm)
		if err == nil {
			_, templateFindings := bundle.LintTenantTemplates(cm["pipeline-templates.yaml"])
			if len(templateFindings) > 0 {
				err = fmt.Errorf("pipeline template lint failed: %s", lint.Summary(templateFindings))
			}
		}
		if err != nil {
			// The tenant's items or templates fail a cell check, so the
			// read declares no job. The cell runs the same checks and
			// records the same fault as a hold.
			s.deps.Logger.Debug("tenant items fail a cell check; declaring no job", "tenant", ref.TenantName, "error", err)
			return cr, cb, holder, nil, nil //nolint:nilerr // the failed check is logged above; the read declares no job
		}
		return cr, cb, holder, manifest, nil
	}
	manifest, err := items.Parse(content)
	if err != nil {
		// An items.yaml that fails to parse leaves the pipeline surface
		// without a definition rather than failing the read: the
		// bundle-validation gate is the place that rejects a bad manifest.
		return cr, cb, holder, nil, nil //nolint:nilerr // best-effort enrichment, see comment above
	}
	return cr, cb, holder, manifest, nil
}

// controllerPipelineTemplates reads and parses the composed bundle
// pipeline-templates.yaml that delivers ref's templates. A placed Tenant
// (ref.Folder set) reads its own tenant bundle, per design D13 and the
// tenant-isolation delta: a cell's own bundle never delivers a tenant's
// templates. A synthetic single-controller tenant (ref.Folder empty)
// reads ref's controller's own bundle. It returns a nil slice, with no
// error, when the bundle or the key cannot be found: a job with no
// catalog template still serves record-derived data alone.
func (s *Server) controllerPipelineTemplates(ctx context.Context, ref TenantRef) ([]pipelinetemplate.Document, error) {
	var cm map[string]string
	var err error
	if ref.Folder != "" {
		_, cm, _, err = s.tenantPipelineBundleContent(ctx, ref)
	} else {
		_, _, cm, err = s.controllerBundleContent(ctx, ref)
	}
	if err != nil || cm == nil {
		return nil, err
	}
	content, ok := cm["pipeline-templates.yaml"]
	if !ok || content == "" {
		return nil, nil
	}
	var wrapper struct {
		Templates []pipelinetemplate.Document `yaml:"templates"`
	}
	if err := yaml.Unmarshal([]byte(content), &wrapper); err != nil {
		// A malformed pipeline-templates.yaml is already reported by the
		// bundle-validation gate at composition time.
		return nil, nil //nolint:nilerr // best-effort enrichment, see comment above
	}
	return wrapper.Templates, nil
}

// markerContainerPath returns the declared path of a multibranch item
// whose project factory is the marker factory, and whose branches include
// jobPath, together with the fixed marker path from design D6. It reports
// false when jobPath names no such branch: the marker chooses the
// template per branch, so no items-engine entry names a branch job
// directly.
func (s *Server) markerContainerPath(ctx context.Context, ref TenantRef, jobPath string) (string, bool) {
	_, _, manifest, err := s.controllerItemManifest(ctx, ref)
	if err != nil || manifest == nil {
		return "", false
	}
	for _, ip := range manifest.Flatten() {
		if ip.Item.Kind != "multibranch" {
			continue
		}
		if ip.Item.ProjectFactory == nil || ip.Item.ProjectFactory.VarroaMarker == nil {
			continue
		}
		if strings.HasPrefix(jobPath, ip.Path+"/") {
			return pipelinetemplate.MarkerPath, true
		}
	}
	return "", false
}

// catalogItemOn reads the CatalogItem name in ns on cluster. An empty
// cluster reads the local store. A not-found item answers nil with no error.
func (s *Server) catalogItemOn(ctx context.Context, cluster, ns, name string) (*v1alpha1.CatalogItem, error) {
	if cluster == "" {
		ci, err := crdstore.Get[v1alpha1.CatalogItem](ctx, s.deps.Store, name, ns)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
		return ci, nil
	}
	if s.deps.ConfigBrood == nil {
		return nil, nil
	}
	raw, err := s.deps.ConfigBrood.GetCatalogItem(ctx, cluster, ns, name)
	if err != nil {
		var be *BroodError
		if errors.As(err, &be) && be.Code == bus.CodeNotFound {
			return nil, nil
		}
		return nil, err
	}
	var ci v1alpha1.CatalogItem
	if err := json.Unmarshal(raw, &ci); err != nil {
		return nil, fmt.Errorf("decode member catalog item: %w", err)
	}
	return &ci, nil
}

// declaredItem is the bundle item that defines one job, as
// findDeclaredItem resolves it. Item is nil when no item defines the job.
type declaredItem struct {
	Item *items.Item
	// Path is the job path of Item itself.
	Path string
	// Generated is true when Item does not declare the job but generates it
	// (see generatingItem). The job then takes no kind, trigger,
	// parameter, or template from Item.
	Generated bool
	// DeclaredBy is the bundle input that declared Item. It is resolved
	// only when the definition of Item renders.
	DeclaredBy *declaredByJSON
}

// findDeclaredItem returns the item that defines jobPath, from ref's
// controller's composed bundle. An item that declares jobPath itself wins.
// Without one, the declared item that generates jobPath answers. It also
// returns the bundle input that declared the item. It resolves that input
// only when the item's definition renders, so an item with no definition
// carries no provenance.
func (s *Server) findDeclaredItem(ctx context.Context, ref TenantRef, jobPath string) (*v1alpha1.Controller, declaredItem, error) {
	cr, cb, holder, manifest, err := s.tenantItemManifest(ctx, ref)
	if err != nil || manifest == nil {
		return cr, declaredItem{}, err
	}
	byPath := map[string]items.ItemPath{}
	for _, ip := range manifest.Flatten() {
		byPath[ip.Path] = ip
	}
	ip, ok := byPath[jobPath]
	generated := false
	if !ok {
		ip, ok = generatingItem(byPath, jobPath)
		generated = ok
	}
	if !ok {
		return cr, declaredItem{}, nil
	}
	item := ip.Item
	out := declaredItem{Item: &item, Path: ip.Path, Generated: generated}
	if declaredDefinition(&item, generated) != nil {
		out.DeclaredBy = s.resolveDeclaredInput(ctx, holder, cb, ref, ip.Path)
	}
	return cr, out, nil
}

// generatingItem answers the declared item that generates jobPath. A
// multibranch item generates its branch, change request, and tag jobs. An
// organization folder generates its repository projects and their branch
// jobs. Only the parent and the grandparent of jobPath are tested, because
// a branch job name holds no slash.
func generatingItem(byPath map[string]items.ItemPath, jobPath string) (items.ItemPath, bool) {
	parent, ok := parentJobPath(jobPath)
	if !ok {
		return items.ItemPath{}, false
	}
	if ip, declared := byPath[parent]; declared {
		switch ip.Item.Kind {
		case "multibranch", "organizationFolder":
			return ip, true
		}
		return items.ItemPath{}, false
	}
	grandparent, ok := parentJobPath(parent)
	if !ok {
		return items.ItemPath{}, false
	}
	if ip, declared := byPath[grandparent]; declared && ip.Item.Kind == "organizationFolder" {
		return ip, true
	}
	return items.ItemPath{}, false
}

// parentJobPath answers the folder part of a job path. It reports false
// for a top-level job.
func parentJobPath(jobPath string) (string, bool) {
	idx := strings.LastIndex(jobPath, "/")
	if idx <= 0 {
		return "", false
	}
	return jobPath[:idx], true
}

// declaredDefinition builds the definition row for a declared item. A job
// that an organization folder generates reads a Jenkinsfile from a
// repository that a scan found, and the folder names no repository. Its
// row is a jenkinsfile source with no repository; the job detail fills
// the repository from a run.
func declaredDefinition(item *items.Item, generated bool) *pipelineDefinitionJSON {
	if def := buildPipelineDefinition(item); def != nil {
		return def
	}
	if generated && item != nil && item.Kind == "organizationFolder" {
		return &pipelineDefinitionJSON{Source: "jenkinsfile"}
	}
	return nil
}

// resolveDeclaredInput determines which input of cb declared jobPath.
// Called only after the merged manifest already resolved jobPath to an
// item whose definition renders (buildPipelineDefinition returned
// non-nil), so it performs no manifest walk of its own — it examines
// cb.Spec.Inputs, already in memory on the fetched cb, plus a bounded
// number of CatalogItem reads for itemRef candidates. Returns nil when
// cb is nil (bundle not found) or when no input resolves.
func (s *Server) resolveDeclaredInput(ctx context.Context, holder string, cb *v1alpha1.ComposedBundle, ref TenantRef, jobPath string) *declaredByJSON {
	if cb == nil {
		return nil
	}
	bundleRef := bundleRefJSON{Namespace: cb.Namespace, Name: cb.Name}

	for i, input := range cb.Spec.Inputs {
		if input.ItemRef == nil {
			continue
		}
		var summary v1alpha1.InputSummaryEntry
		if i < len(cb.Status.InputSummary) {
			summary = cb.Status.InputSummary[i]
		}
		if summary.Namespace == "" {
			// An entry with no namespace means the input is unresolved,
			// so it cannot be the declarer.
			continue
		}
		catalogItem, err := s.catalogItemOn(ctx, holder, summary.Namespace, input.ItemRef.Name)
		if err != nil {
			// A transient read error is terminal for the whole
			// resolution: it must never let step 2 name a git/OCI input
			// in this itemRef's place.
			s.deps.Logger.Warn("declared-input itemRef read failed", "jobPath", jobPath, "cluster", holder, "item", input.ItemRef.Name, "error", err)
			return nil
		}
		if catalogItem == nil {
			continue // deleted since the last reconcile: not this one
		}
		if catalogItem.Spec.Type != v1alpha1.CatalogItemItem {
			continue
		}
		manifest, err := items.Parse(catalogItem.Status.Content)
		if err != nil {
			continue // malformed content: not a match, not a failure of this call
		}
		// The merge drops each input's root key. Clear Root here, so the
		// paths compare in the merged path space.
		manifest.Root = ""
		if ref.Folder != "" {
			manifest, err = items.ReRoot(manifest, ref.Folder)
			if err != nil {
				// ReRoot cannot fail once Root is clear. A failure here is
				// unexpected, so answer no declarer.
				s.deps.Logger.Warn("declared-input itemRef re-root failed", "jobPath", jobPath, "item", input.ItemRef.Name, "error", err)
				return nil
			}
		}
		for _, ip := range manifest.Flatten() {
			if ip.Path != jobPath {
				continue
			}
			return &declaredByJSON{
				Kind:     "itemRef",
				Name:     input.ItemRef.Name,
				Revision: revisionForInput(cb, i, input.ItemRef.Name),
				Bundle:   bundleRef,
				CatalogItem: &catalogItemRefJSON{
					Name:      input.ItemRef.Name,
					Namespace: summary.Namespace,
				},
			}
		}
	}

	for i, input := range cb.Spec.Inputs {
		switch {
		case input.GitSource != nil:
			return &declaredByJSON{
				Kind:     "gitSource",
				Name:     input.GitSource.RepoURL,
				RepoURL:  input.GitSource.RepoURL,
				Path:     input.GitSource.Path,
				Revision: revisionForInput(cb, i, ""),
				Bundle:   bundleRef,
			}
		case input.OCISource != nil:
			return &declaredByJSON{
				Kind:     "ociSource",
				Name:     input.OCISource.Ref,
				OCIRef:   input.OCISource.Ref,
				Path:     input.OCISource.Path,
				Revision: revisionForInput(cb, i, ""),
				Bundle:   bundleRef,
			}
		}
	}
	return nil
}

// observedInputEntry reads ComposedBundle.status.observedRevisions for
// input index i, falling back to the itemRefName key when itemRefName is
// non-empty and the index key is empty. The status of another generation
// can hold the entry of an earlier input at that index, so it gives "".
func observedInputEntry(cb *v1alpha1.ComposedBundle, i int, itemRefName string) string {
	if cb.Status.ObservedGeneration != cb.Generation {
		return ""
	}
	rev := cb.Status.ObservedRevisions[strconv.Itoa(i)]
	if rev == "" && itemRefName != "" {
		rev = cb.Status.ObservedRevisions[itemRefName]
	}
	return rev
}

// revisionForInput returns the resolved revision of input index i, or ""
// when the entry is the operator's ItemMissingRevision sentinel, which is
// not a revision.
func revisionForInput(cb *v1alpha1.ComposedBundle, i int, itemRefName string) string {
	rev := observedInputEntry(cb, i, itemRefName)
	if rev == controller.ItemMissingRevision {
		return ""
	}
	return rev
}

// declaredJob is one job path a composed bundle declares, with the item
// kind the manifest gives it. Only "pipeline", "multibranch", and
// "organizationFolder" reach a caller. Every other declared kind is dropped
// before this value is built.
type declaredJob struct {
	Path string
	Kind string
}

// catalogDeclaredJobPaths lists every pipeline, multibranch, and
// organization folder item path ref's controller's composed bundle declares. Design D8: the job list is
// the union of the record store's job summaries and the jobs the catalog
// declares, because a job that has never run holds no record-store row.
func (s *Server) catalogDeclaredJobPaths(ctx context.Context, ref TenantRef) []declaredJob {
	_, _, manifest, err := s.controllerItemManifest(ctx, ref)
	if err != nil || manifest == nil {
		return nil
	}
	var jobs []declaredJob
	for _, ip := range manifest.Flatten() {
		switch ip.Item.Kind {
		case "pipeline", "multibranch", "organizationFolder":
			jobs = append(jobs, declaredJob{Path: ip.Path, Kind: ip.Item.Kind})
		}
	}
	return jobs
}

// runTemplatePayload reads the four template-resolution keys design D14
// adds to a run's payload column. A run with no resolved template carries
// none of them.
type runTemplatePayload struct {
	TemplateName    string `json:"template_name"`
	TemplateVersion string `json:"template_version"`
	MarkerPath      string `json:"marker_path"`
	MarkerRevision  string `json:"marker_revision"`
}

// runTemplatePayloadOf reads the four template-resolution keys out of a
// run's payload column. The recorder stores each event's whole envelope
// under its kind key, so the keys sit at
// payload -> 'run.started' -> 'payload' and
// payload -> 'run.completed' -> 'payload', never at the top level.
//
// It answers the started copy when that copy names a template or a
// marker, and the completed copy otherwise. The completed event carries
// the same keys, so a run whose start event the store never recorded
// still reads as template-defined, and the replay refusal holds. An
// absent or undecodable path answers the zero value, which names no
// template.
func runTemplatePayloadOf(payload json.RawMessage) runTemplatePayload {
	if len(payload) == 0 {
		return runTemplatePayload{}
	}
	var doc struct {
		Started struct {
			Payload runTemplatePayload `json:"payload"`
		} `json:"run.started"`
		Completed struct {
			Payload runTemplatePayload `json:"payload"`
		} `json:"run.completed"`
	}
	if json.Unmarshal(payload, &doc) != nil {
		return runTemplatePayload{}
	}
	if started := doc.Started.Payload; started.TemplateName != "" || started.MarkerPath != "" {
		return started
	}
	return doc.Completed.Payload
}

// runSourcePayload reads the script path a run's source column records.
// The stored envelope writes snake_case keys, so this type tags the key
// the envelope carries, not a response DTO's camelCase.
type runSourcePayload struct {
	DefinitionPath string `json:"definition_path,omitempty"`
}

// lastRunDefinitionPath returns the Jenkinsfile's path within its own
// repository, as the job's last run recorded it. It returns "" when the
// run is absent, carries no source, or carries malformed JSON.
func lastRunDefinitionPath(lastRun *recordstore.Run) string {
	if lastRun == nil || len(lastRun.Source) == 0 {
		return ""
	}
	var src runSourcePayload
	if err := json.Unmarshal(lastRun.Source, &src); err != nil {
		return ""
	}
	return src.DefinitionPath
}

// buildPipelineTemplateInfo builds design D12's Template row. An
// items-declared job's data comes from the items engine and the resolved
// catalog template. A marker-defined job's data comes from its most
// recent run when one resolved a template, or from the declared marker
// factory before its first run. It returns nil for a job with no catalog
// template at all.
func (s *Server) buildPipelineTemplateInfo(ctx context.Context, ref TenantRef, jobPath string, item *items.Item, lastRun *recordstore.Run) *pipelineTemplateInfoJSON {
	if item != nil && item.Definition != nil && item.Definition.VarroaTemplate != nil {
		vt := item.Definition.VarroaTemplate
		info := &pipelineTemplateInfoJSON{Name: vt.Template, Version: vt.TemplateVersion, Source: "items"}
		delivered, err := s.controllerPipelineTemplates(ctx, ref)
		if err == nil {
			if doc, rerr := pipelinetemplate.ResolveTemplate(delivered, vt.Template, vt.TemplateVersion); rerr == nil {
				info.Version = doc.Spec.Version
			}
		}
		return info
	}

	var payload runTemplatePayload
	if lastRun != nil {
		payload = runTemplatePayloadOf(lastRun.Payload)
	}
	if payload.TemplateName != "" || payload.MarkerPath != "" {
		info := &pipelineTemplateInfoJSON{
			Name:           payload.TemplateName,
			Version:        payload.TemplateVersion,
			MarkerPath:     payload.MarkerPath,
			MarkerRevision: payload.MarkerRevision,
			Source:         "marker",
		}
		if payload.TemplateName != "" && lastRun.BuildNumber != nil {
			info.AsOfBuild = *lastRun.BuildNumber
		}
		return info
	}

	if markerPath, ok := s.markerContainerPath(ctx, ref, jobPath); ok {
		return &pipelineTemplateInfoJSON{MarkerPath: markerPath, Source: "marker"}
	}
	return nil
}

// buildPipelineDefinition converts one declared item into the definition
// row design D8's Defined by card shows. It returns nil when the item
// declares no SCM source, no inline script, and no template, so the row stays absent rather than
// showing an empty repository.
func buildPipelineDefinition(item *items.Item) *pipelineDefinitionJSON {
	if item == nil {
		return nil
	}
	repo := ""
	if item.Definition != nil && item.Definition.CpsScmFlowDefinition != nil {
		repo = gitRemoteURL(item.Definition.CpsScmFlowDefinition.SCM.GitSCM)
	}
	if repo == "" && item.Kind == "multibranch" {
		repo = multibranchRemoteURL(item.SourcesList)
	}
	if repo != "" {
		return &pipelineDefinitionJSON{Source: "jenkinsfile", JenkinsfileRepo: repo}
	}
	// An item that carries its script inline has no repository to name.
	// The card still states where the script lives, so the row never
	// reads as missing data.
	if item.Definition != nil && item.Definition.Script != "" {
		return &pipelineDefinitionJSON{Source: "inline"}
	}
	// A template renders the script; the template row names it, and the
	// definition still carries the profile the job runs on.
	if item.Definition != nil && item.Definition.VarroaTemplate != nil {
		return &pipelineDefinitionJSON{Source: "template"}
	}
	return nil
}

// gitRemoteURL returns the first configured remote URL of a GitSCM
// definition, or the empty string when none is configured.
func gitRemoteURL(scm *items.GitSCM) string {
	if scm == nil || len(scm.UserRemoteConfigs) == 0 {
		return ""
	}
	return scm.UserRemoteConfigs[0].UserRemoteConfig.URL
}

// multibranchRemoteURL returns the first branch source's remote URL,
// checking both the official-spec branchSource form and the legacy
// top-level git/github form.
func multibranchRemoteURL(sources []items.BranchSourceEntry) string {
	url, _ := multibranchRemote(sources)
	return url
}

// multibranchRemote returns the first branch source's remote URL and the
// forge that hosts it. The forge is "github" or "gitea" for a GitHub or
// Gitea source, and the empty string for a plain git source.
func multibranchRemote(sources []items.BranchSourceEntry) (url, forge string) {
	for _, src := range sources {
		if src.Git != nil && src.Git.Remote != "" {
			return src.Git.Remote, ""
		}
		if src.GitHub != nil && src.GitHub.RepositoryURL != "" {
			return src.GitHub.RepositoryURL, "github"
		}
		if git := src.BranchSource.Source.Git; git != nil && git.Remote != "" {
			return git.Remote, ""
		}
		if gh := src.BranchSource.Source.GitHub; gh != nil && gh.RepositoryURL != "" {
			return gh.RepositoryURL, "github"
		}
		if g := src.BranchSource.Source.Gitea; g != nil && g.ServerURL != "" {
			return strings.TrimRight(g.ServerURL, "/") + "/" + g.RepoOwner + "/" + g.Repository, "gitea"
		}
	}
	return "", ""
}

// buildPipelineTriggers converts one declared item's trigger declarations
// into design D8's Triggers card. It returns nil when the item declares
// none, so the card omits the row rather than showing every field false.
func buildPipelineTriggers(item *items.Item) *pipelineTriggersJSON {
	if item == nil {
		return nil
	}
	var all []items.Trigger
	all = append(all, item.Triggers...)
	concurrencyLimited := false
	for _, p := range item.Properties {
		if p.PipelineTriggers != nil {
			all = append(all, p.PipelineTriggers.Triggers...)
		}
		if p.DisableConcurrentBuilds != nil {
			concurrencyLimited = true
		}
	}

	t := &pipelineTriggersJSON{}
	found := false
	for _, trig := range all {
		switch {
		case trig.Cron != nil:
			t.Schedule = trig.Cron.Spec
			found = true
		case trig.PollSCM != nil:
			t.Schedule = trig.PollSCM.EffectiveSpec()
			found = true
		case trig.GitHubPush != nil:
			t.Push = true
			found = true
		case trig.GenericTrigger != nil:
			// The token is the job's webhook secret. Never read or return it.
			t.Webhook = true
			found = true
		}
	}
	if item.Kind == "multibranch" {
		if push, pr := multibranchDiscoveryTraits(item.SourcesList); push || pr {
			t.Push, t.PullRequest = push, pr
			found = true
		}
	}
	if concurrencyLimited {
		t.Concurrency = 1
		found = true
	}
	if !found {
		return nil
	}
	return t
}

// multibranchDiscoveryTraits reports whether any branch source declares
// GitHub branch or pull-request discovery.
func multibranchDiscoveryTraits(sources []items.BranchSourceEntry) (push, pullRequest bool) {
	for _, src := range sources {
		if g := src.BranchSource.Source.Gitea; g != nil {
			for _, trait := range items.EffectiveGiteaTraits(g.Traits) {
				if trait.GiteaBranchDiscovery != nil {
					push = true
				}
				if trait.GiteaPullRequestDiscovery != nil || trait.GiteaForkDiscovery != nil {
					pullRequest = true
				}
			}
			continue
		}
		gh := src.GitHub
		if gh == nil {
			gh = src.BranchSource.Source.GitHub
		}
		if gh == nil {
			continue
		}
		for _, trait := range gh.Traits {
			if trait.GitHubBranchDiscovery != nil {
				push = true
			}
			if trait.GitHubPullRequestDiscovery != nil || trait.GitHubForkDiscovery != nil {
				pullRequest = true
			}
		}
	}
	return push, pullRequest
}

// buildPipelineParameters converts one declared item's parameter
// definitions into design D8's JSON-Schema-ready form: string to string,
// boolean to boolean, and choice to string with enum. It reads both the
// item's direct parameters and its parameters property, because a
// pipeline job commonly declares them through the property form.
func buildPipelineParameters(item *items.Item) []pipelineParameterJSON {
	if item == nil {
		return nil
	}
	var all []items.Parameter
	all = append(all, item.Parameters...)
	for _, p := range item.Properties {
		if p.Parameters != nil {
			all = append(all, p.Parameters.ParameterDefinitions...)
		}
	}
	var out []pipelineParameterJSON
	for _, p := range all {
		switch {
		case p.String != nil:
			out = append(out, pipelineParameterJSON{
				Name:         p.String.Name,
				Description:  p.String.Description,
				Kind:         "string",
				Schema:       map[string]any{"type": "string"},
				DefaultValue: p.String.DefaultValue,
			})
		case p.Choice != nil:
			out = append(out, pipelineParameterJSON{
				Name:        p.Choice.Name,
				Description: p.Choice.Description,
				Kind:        "choice",
				Schema:      map[string]any{"type": "string", "enum": p.Choice.Choices},
			})
		case p.BooleanParam != nil:
			out = append(out, pipelineParameterJSON{
				Name:         p.BooleanParam.Name,
				Description:  p.BooleanParam.Description,
				Kind:         "boolean",
				Schema:       map[string]any{"type": "boolean"},
				DefaultValue: strconv.FormatBool(p.BooleanParam.DefaultValue),
			})
		}
	}
	return out
}
