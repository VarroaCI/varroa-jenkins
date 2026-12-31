package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// CatalogItemFilter narrows ListCatalogItems results: Type and Source are
// exact matches on the summary's Type/SourceRef; Q is a case-insensitive
// substring match over name, display name, description, and tags. Empty
// fields are unset; set fields combine with AND.
type CatalogItemFilter struct {
	Type   string
	Source string
	Q      string
}

// Timeout constants for ConfigBrood operations (DP3 execution split).
const (
	configListTimeout         = 3 * time.Second
	configGetTimeout          = 3 * time.Second
	configCreateUpdateTimeout = 30 * time.Second
	configDeleteTimeout       = 10 * time.Second
	configPauseResumeTimeout  = 10 * time.Second
	configSyncTimeout         = 10 * time.Second
	configComposeTimeout      = 60 * time.Second
)

// ConfigBrood is the abstract interface for config CRUD across clusters (§3).
// Reads (list/get) go direct-k8s for local and bus for remote.
// Mutations and compose go over the bus uniformly for all clusters.
type ConfigBrood interface {
	// --- ComposedBundles ---
	ListComposedBundles(ctx context.Context, cluster, ns string) ([]json.RawMessage, error)
	GetComposedBundle(ctx context.Context, cluster, ns, name string) (json.RawMessage, error)
	CreateComposedBundle(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error)
	UpdateComposedBundle(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error)
	DeleteComposedBundle(ctx context.Context, cluster, ns, name string) error
	PauseComposedBundle(ctx context.Context, cluster, ns, name string, paused bool) error
	ComposeBundle(ctx context.Context, cluster, ns string, spec json.RawMessage) (*bus.BundleComposePreview, error)

	// --- CatalogItems (read-only) ---
	ListCatalogItems(ctx context.Context, cluster, ns string, filter CatalogItemFilter) ([]json.RawMessage, error)
	GetCatalogItem(ctx context.Context, cluster, ns, name string) (json.RawMessage, error)

	// --- CatalogSources ---
	ListCatalogSources(ctx context.Context, cluster, ns string) ([]json.RawMessage, error)
	GetCatalogSource(ctx context.Context, cluster, ns, name string) (json.RawMessage, error)
	CreateCatalogSource(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error)
	UpdateCatalogSource(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error)
	DeleteCatalogSource(ctx context.Context, cluster, ns, name string) error
	SyncCatalogSource(ctx context.Context, cluster string, req bus.CatalogSyncRequest) error
	// CatalogDoor asks the operator of cluster to check a webhook token. Each
	// refusal answers the same not_found BroodError.
	CatalogDoor(ctx context.Context, cluster, ns, name, token string) (bus.CatalogDoorResponse, error)
	// CatalogWebhook reads the webhook address of a source. The reply holds the
	// door token, so the caller applies catalogsources:update first.
	CatalogWebhook(ctx context.Context, cluster, ns, name string) (bus.CatalogWebhookResponse, error)

	// --- JenkinsRoles (cluster-scoped) ---
	ListJenkinsRoles(ctx context.Context, cluster string) ([]json.RawMessage, error)
	GetJenkinsRole(ctx context.Context, cluster, name string) (json.RawMessage, error)
	CreateJenkinsRole(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error)
	UpdateJenkinsRole(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error)
	DeleteJenkinsRole(ctx context.Context, cluster, name string) error

	// --- JenkinsRoleBindings (cluster-scoped) ---
	ListJenkinsRoleBindings(ctx context.Context, cluster string) ([]json.RawMessage, error)
	GetJenkinsRoleBinding(ctx context.Context, cluster, name string) (json.RawMessage, error)
	CreateJenkinsRoleBinding(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error)
	UpdateJenkinsRoleBinding(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error)
	DeleteJenkinsRoleBinding(ctx context.Context, cluster, name string) error

	// --- ProvisioningDefaults + JenkinsVersionProfiles (cluster-scoped) ---
	GetProvisioningDefaults(ctx context.Context, cluster, name string) (json.RawMessage, error)
	UpdateProvisioningDefaults(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error)
	ListVersionProfiles(ctx context.Context, cluster string) ([]json.RawMessage, error)
	GetVersionProfile(ctx context.Context, cluster, name string) (json.RawMessage, error)
	CreateVersionProfile(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error)
	UpdateVersionProfile(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error)
	DeleteVersionProfile(ctx context.Context, cluster, name string) error
	ViewVersionProfiles(ctx context.Context, cluster string) ([]bus.VersionProfileView, error)

	// --- CellPools (cluster-scoped; member clusters only) ---
	// The caller reads and scales the local cluster's pools on its own
	// store, so each method refuses the local cluster.
	ListCellPools(ctx context.Context, cluster string) ([]v1alpha1.CellPool, error)
	GetCellPool(ctx context.Context, cluster, name string) (*v1alpha1.CellPool, error)
	ScaleCellPool(ctx context.Context, cluster string, req bus.CellPoolScaleRequest) (*v1alpha1.CellPool, error)

	// --- Cell grants (member clusters only) ---
	// CellGrants asks a member's operator for the grants of each tenant of
	// one cell. It refuses the local cluster.
	CellGrants(ctx context.Context, cluster string, tenants []string) ([]bus.CellTenantGrants, error)

	// --- Cell lint (member clusters only) ---
	// CellLint asks a member's operator to lint text on one of its cells.
	// It refuses the local cluster. A reply with Phase or LinterError set
	// returns with a nil error, so the caller maps it to a status.
	CellLint(ctx context.Context, cluster string, req bus.CellLintRequest) (bus.CellLintResponse, error)

	// --- Member-placed Tenant bundles (member clusters only) ---
	// GetTenantBundleContent reads a Tenant that only a member cluster holds.
	// It refuses the local cluster, whose Tenants the caller reads on its own store.
	// held is true while the member cell holds the Tenant's items.
	GetTenantBundleContent(ctx context.Context, cluster, tenant string) (cb *v1alpha1.ComposedBundle, content map[string]string, held bool, err error)

	// --- Member-placed Tenant webhook door (member clusters only) ---
	// TenantDoor asks a member's operator to check a door token and to answer
	// what the door needs for one delivery. It refuses the local cluster. A
	// wrong token and an unknown Tenant both answer a not_found BroodError.
	TenantDoor(ctx context.Context, cluster, tenant, token string) (bus.TenantDoorResponse, error)

	// --- Member-placed Tenant secrets (member clusters only) ---
	// TenantSecrets asks a member's operator for the engine state and the
	// declarations of a Tenant. It answers inside 2 seconds and refuses the
	// local cluster. A member that does not answer gives the engine state
	// no_answer, and one without the feature gives off, both with a nil error.
	// An unknown Tenant answers a not_found BroodError.
	TenantSecrets(ctx context.Context, cluster, tenant string) (bus.TenantSecretsResponse, error)
}

// busConfigBrood implements ConfigBrood over the NATS bus (with direct k8s
// for local reads).
type busConfigBrood struct {
	localCluster string
	conn         *bus.Conn
	client       controller.ResourceClient
	store        crdstore.Backend
	logger       *slog.Logger

	// request is the injectable NATS request function; defaults to conn.Request.
	// Override in tests to avoid needing a live NATS connection.
	request func(subject string, data []byte, timeout time.Duration) ([]byte, error)

	// requestWithCtx is the context-aware request seam. NewBusConfigBrood wires
	// it to conn.RequestWithContext. When nil, requestCtx runs request on a
	// goroutine.
	requestWithCtx func(ctx context.Context, subject string, data []byte, timeout time.Duration) ([]byte, error)
}

// NewBusConfigBrood creates a new bus-backed ConfigBrood.
func NewBusConfigBrood(localCluster string, conn *bus.Conn, client controller.ResourceClient, store crdstore.Backend, logger *slog.Logger) ConfigBrood {
	return &busConfigBrood{
		localCluster:   localCluster,
		conn:           conn,
		client:         client,
		store:          store,
		logger:         logger.With("component", "bus_config_brood"),
		requestWithCtx: connRequestWithContext(conn),
		request: func(subject string, data []byte, timeout time.Duration) ([]byte, error) {
			resp, err := conn.Request(subject, data, timeout)
			if err != nil {
				return nil, err
			}
			return resp.Data, nil
		},
	}
}

// requestCtx sends a read. It ends when ctx ends.
func (f *busConfigBrood) requestCtx(ctx context.Context, subject string, data []byte, timeout time.Duration) ([]byte, error) {
	return requestWithFallback(ctx, f.requestWithCtx, f.request, subject, data, timeout)
}

// readTo sends a read request. It ends when ctx ends and returns a
// `request cancelled` error. A list walk reports that error as a
// `list cancelled` error instead.
func (f *busConfigBrood) readTo(ctx context.Context, subject string, req any, timeout time.Duration) ([]byte, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	resp, err := f.requestCtx(ctx, subject, data, timeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &BroodError{Code: bus.CodeInternal, Msg: "request cancelled"}
		}
		return nil, &ErrClusterUnreachable{Cluster: clusterOfSubject(subject), Err: err}
	}
	return resp, nil
}

func (f *busConfigBrood) requestTo(subject string, req any, timeout time.Duration) ([]byte, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	resp, err := f.request(subject, data, timeout)
	if err != nil {
		return nil, &ErrClusterUnreachable{Cluster: clusterOfSubject(subject), Err: err}
	}
	return resp, nil
}

// clusterOfSubject returns the target cluster of an operator.<cluster>.*
// subject: the second dot-separated token.
func clusterOfSubject(subject string) string {
	parts := strings.SplitN(subject, ".", 3)
	if len(parts) < 3 {
		return subject
	}
	return parts[1]
}

func (f *busConfigBrood) codeToErr(code, msg string) error {
	if code == "" {
		return nil
	}
	return &BroodError{Code: code, Msg: msg}
}

// isLocal returns true when the target cluster is the BFF's own cluster.
func (f *busConfigBrood) isLocal(cluster string) bool {
	return cluster == f.localCluster
}

// --- Read methods: local = direct k8s, remote = bus ---

// listConfigPages reads every page of a config list from one member. what
// names the list in decode errors. A failed page fails the whole list, and
// the pages read before it are discarded.
func (f *busConfigBrood) listConfigPages(ctx context.Context, subject, ns, what string) ([]json.RawMessage, error) {
	var items []json.RawMessage
	err := readRemotePages(ctx, func(after string) (string, error) {
		req := bus.ConfigListRequest{Namespace: ns, After: after}
		respData, err := f.readTo(ctx, subject, req, configListTimeout)
		if err != nil {
			return "", err
		}
		var resp bus.ConfigListResponse
		if err := json.Unmarshal(respData, &resp); err != nil {
			return "", fmt.Errorf("list %s decode: %w", what, err)
		}
		if resp.Code != "" {
			return "", f.codeToErr(resp.Code, resp.Error)
		}
		items = append(items, resp.Items...)
		return resp.Next, nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (f *busConfigBrood) ListComposedBundles(ctx context.Context, cluster, ns string) ([]json.RawMessage, error) {
	if f.isLocal(cluster) {
		items, err := crdstore.List[v1alpha1.ComposedBundle](ctx, f.store, ns, "")
		if err != nil {
			return nil, err
		}
		raw := make([]json.RawMessage, len(items))
		for i, cr := range items {
			r, err := json.Marshal(cr)
			if err != nil {
				return nil, fmt.Errorf("marshal bundle: %w", err)
			}
			raw[i] = r
		}
		return raw, nil
	}
	items, err := f.listConfigPages(ctx, bus.OperatorBundlesSubject(cluster, "list"), ns, "bundles")
	return items, err
}

func (f *busConfigBrood) GetComposedBundle(ctx context.Context, cluster, ns, name string) (json.RawMessage, error) {
	if f.isLocal(cluster) {
		cr, err := crdstore.Get[v1alpha1.ComposedBundle](ctx, f.store, name, ns)
		if err != nil {
			return nil, err
		}
		return json.Marshal(cr)
	}
	req := bus.ConfigGetRequest{Namespace: ns, Name: name}
	respData, err := f.readTo(ctx, bus.OperatorBundlesSubject(cluster, "get"), req, configGetTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigGetResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("get bundle decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) ListCatalogItems(ctx context.Context, cluster, ns string, filter CatalogItemFilter) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if f.isLocal(cluster) {
		crds, err := crdstore.List[v1alpha1.CatalogItem](ctx, f.store, ns, "")
		if err != nil {
			return nil, err
		}
		items = make([]json.RawMessage, len(crds))
		for i, cr := range crds {
			r, err := json.Marshal(controller.ProjectCatalogItemSummary(cr))
			if err != nil {
				return nil, fmt.Errorf("marshal catalogitem: %w", err)
			}
			items[i] = r
		}
	} else {
		var err error
		items, err = f.listConfigPages(ctx, bus.OperatorCatalogSubject(cluster, "itemlist"), ns, "items")
		if err != nil {
			return nil, err
		}
	}
	if filter == (CatalogItemFilter{}) {
		return items, nil
	}
	kept := make([]json.RawMessage, 0, len(items))
	for i, raw := range items {
		var summary bus.CatalogItemSummary
		if err := json.Unmarshal(raw, &summary); err != nil {
			return nil, fmt.Errorf("catalog item index %d namespace %q: invalid summary: %w", i, ns, err)
		}
		if (filter.Type == "" || summary.Type == filter.Type) &&
			(filter.Source == "" || summary.SourceRef == filter.Source) &&
			(filter.Q == "" || matchCatalogItemQ(summary, filter.Q)) {
			kept = append(kept, raw)
		}
	}
	return kept, nil
}

func matchCatalogItemQ(summary bus.CatalogItemSummary, q string) bool {
	q = strings.ToLower(q)
	fields := make([]string, 0, 3+len(summary.Tags))
	fields = append(fields, summary.Name, summary.DisplayName, summary.Description)
	fields = append(fields, summary.Tags...)
	for _, field := range fields {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	return false
}

func (f *busConfigBrood) GetCatalogItem(ctx context.Context, cluster, ns, name string) (json.RawMessage, error) {
	if f.isLocal(cluster) {
		cr, err := crdstore.Get[v1alpha1.CatalogItem](ctx, f.store, name, ns)
		if err != nil {
			return nil, err
		}
		return json.Marshal(cr)
	}
	req := bus.ConfigGetRequest{Namespace: ns, Name: name}
	respData, err := f.readTo(ctx, bus.OperatorCatalogSubject(cluster, "itemget"), req, configGetTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigGetResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("get item decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) ListCatalogSources(ctx context.Context, cluster, ns string) ([]json.RawMessage, error) {
	if f.isLocal(cluster) {
		items, err := crdstore.List[v1alpha1.CatalogSource](ctx, f.store, ns, "")
		if err != nil {
			return nil, err
		}
		raw := make([]json.RawMessage, len(items))
		for i, cr := range items {
			r, err := json.Marshal(cr)
			if err != nil {
				return nil, fmt.Errorf("marshal catalogsource: %w", err)
			}
			raw[i] = r
		}
		return raw, nil
	}
	items, err := f.listConfigPages(ctx, bus.OperatorCatalogSubject(cluster, "sourcelist"), ns, "sources")
	return items, err
}

func (f *busConfigBrood) GetCatalogSource(ctx context.Context, cluster, ns, name string) (json.RawMessage, error) {
	if f.isLocal(cluster) {
		cr, err := crdstore.Get[v1alpha1.CatalogSource](ctx, f.store, name, ns)
		if err != nil {
			return nil, err
		}
		return json.Marshal(cr)
	}
	req := bus.ConfigGetRequest{Namespace: ns, Name: name}
	respData, err := f.readTo(ctx, bus.OperatorCatalogSubject(cluster, "sourceget"), req, configGetTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigGetResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("get source decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) ListJenkinsRoles(ctx context.Context, cluster string) ([]json.RawMessage, error) {
	if f.isLocal(cluster) {
		items, err := crdstore.List[v1alpha1.JenkinsRole](ctx, f.store, "", "")
		if err != nil {
			return nil, err
		}
		raw := make([]json.RawMessage, len(items))
		for i, cr := range items {
			r, err := json.Marshal(cr)
			if err != nil {
				return nil, fmt.Errorf("marshal jenkinsrole: %w", err)
			}
			raw[i] = r
		}
		return raw, nil
	}
	items, err := f.listConfigPages(ctx, bus.OperatorRbacSubject(cluster, "rolelist"), "", "roles")
	return items, err
}

func (f *busConfigBrood) GetJenkinsRole(ctx context.Context, cluster, name string) (json.RawMessage, error) {
	if f.isLocal(cluster) {
		cr, err := crdstore.Get[v1alpha1.JenkinsRole](ctx, f.store, name, "")
		if err != nil {
			return nil, err
		}
		return json.Marshal(cr)
	}
	req := bus.ConfigGetRequest{Name: name}
	respData, err := f.readTo(ctx, bus.OperatorRbacSubject(cluster, "roleget"), req, configGetTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigGetResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("get role decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) ListJenkinsRoleBindings(ctx context.Context, cluster string) ([]json.RawMessage, error) {
	if f.isLocal(cluster) {
		items, err := crdstore.List[v1alpha1.JenkinsRoleBinding](ctx, f.store, "", "")
		if err != nil {
			return nil, err
		}
		raw := make([]json.RawMessage, len(items))
		for i, cr := range items {
			r, err := json.Marshal(cr)
			if err != nil {
				return nil, fmt.Errorf("marshal jenkinsrolebinding: %w", err)
			}
			raw[i] = r
		}
		return raw, nil
	}
	items, err := f.listConfigPages(ctx, bus.OperatorRbacSubject(cluster, "bindinglist"), "", "bindings")
	return items, err
}

func (f *busConfigBrood) GetJenkinsRoleBinding(ctx context.Context, cluster, name string) (json.RawMessage, error) {
	if f.isLocal(cluster) {
		cr, err := crdstore.Get[v1alpha1.JenkinsRoleBinding](ctx, f.store, name, "")
		if err != nil {
			return nil, err
		}
		return json.Marshal(cr)
	}
	req := bus.ConfigGetRequest{Name: name}
	respData, err := f.readTo(ctx, bus.OperatorRbacSubject(cluster, "bindingget"), req, configGetTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigGetResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("get binding decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) GetProvisioningDefaults(ctx context.Context, cluster, name string) (json.RawMessage, error) {
	if f.isLocal(cluster) {
		cr, err := crdstore.Get[v1alpha1.ProvisioningDefaults](ctx, f.store, name, "")
		if err != nil {
			return nil, err
		}
		return json.Marshal(cr)
	}
	req := bus.ConfigGetRequest{Name: name}
	respData, err := f.readTo(ctx, bus.OperatorProvisioningDefaultsSubject(cluster, "get"), req, configGetTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigGetResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("get provisioningdefaults decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) ListVersionProfiles(ctx context.Context, cluster string) ([]json.RawMessage, error) {
	if f.isLocal(cluster) {
		items, err := crdstore.List[v1alpha1.JenkinsVersionProfile](ctx, f.store, "", "")
		if err != nil {
			return nil, err
		}
		raw := make([]json.RawMessage, len(items))
		for i, cr := range items {
			r, err := json.Marshal(cr)
			if err != nil {
				return nil, fmt.Errorf("marshal jenkinsversionprofile: %w", err)
			}
			raw[i] = r
		}
		return raw, nil
	}
	items, err := f.listConfigPages(ctx, bus.OperatorVersionProfilesSubject(cluster, "list"), "", "versionprofiles")
	return items, err
}

func (f *busConfigBrood) GetVersionProfile(ctx context.Context, cluster, name string) (json.RawMessage, error) {
	if f.isLocal(cluster) {
		cr, err := crdstore.Get[v1alpha1.JenkinsVersionProfile](ctx, f.store, name, "")
		if err != nil {
			return nil, err
		}
		return json.Marshal(cr)
	}
	req := bus.ConfigGetRequest{Name: name}
	respData, err := f.readTo(ctx, bus.OperatorVersionProfilesSubject(cluster, "get"), req, configGetTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigGetResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("get versionprofile decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) ViewVersionProfiles(ctx context.Context, cluster string) ([]bus.VersionProfileView, error) {
	var views []bus.VersionProfileView
	err := readRemotePages(ctx, func(after string) (string, error) {
		req := bus.ConfigListRequest{After: after}
		respData, err := f.readTo(ctx, bus.OperatorVersionProfilesSubject(cluster, "view"), req, configListTimeout)
		if err != nil {
			return "", err
		}
		var resp bus.VersionProfileViewResponse
		if err := json.Unmarshal(respData, &resp); err != nil {
			return "", fmt.Errorf("view versionprofiles decode: %w", err)
		}
		if resp.Code != "" {
			return "", f.codeToErr(resp.Code, resp.Error)
		}
		for _, raw := range resp.Profiles {
			var view bus.VersionProfileView
			if err := json.Unmarshal(raw, &view); err != nil {
				return "", fmt.Errorf("view versionprofiles decode item: %w", err)
			}
			views = append(views, view)
		}
		return resp.Next, nil
	})
	if err != nil {
		return nil, err
	}
	return views, nil
}

// --- Mutation methods: all go over the bus uniformly ---

func (f *busConfigBrood) UpdateProvisioningDefaults(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorProvisioningDefaultsSubject(cluster, "update"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("update provisioningdefaults decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) CreateVersionProfile(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorVersionProfilesSubject(cluster, "create"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("create versionprofile decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) UpdateVersionProfile(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorVersionProfilesSubject(cluster, "update"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("update versionprofile decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) DeleteVersionProfile(ctx context.Context, cluster, name string) error {
	req := bus.ConfigDeleteRequest{Name: name}
	respData, err := f.requestTo(bus.OperatorVersionProfilesSubject(cluster, "delete"), req, configDeleteTimeout)
	if err != nil {
		return err
	}
	var resp bus.ConfigDeleteResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return fmt.Errorf("delete versionprofile decode: %w", err)
	}
	return f.codeToErr(resp.Code, resp.Error)
}

func (f *busConfigBrood) CreateComposedBundle(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Namespace: ns, Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorBundlesSubject(cluster, "create"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("create bundle decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) UpdateComposedBundle(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Namespace: ns, Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorBundlesSubject(cluster, "update"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("update bundle decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) DeleteComposedBundle(ctx context.Context, cluster, ns, name string) error {
	req := bus.ConfigDeleteRequest{Namespace: ns, Name: name}
	respData, err := f.requestTo(bus.OperatorBundlesSubject(cluster, "delete"), req, configDeleteTimeout)
	if err != nil {
		return err
	}
	var resp bus.ConfigDeleteResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return fmt.Errorf("delete bundle decode: %w", err)
	}
	return f.codeToErr(resp.Code, resp.Error)
}

func (f *busConfigBrood) PauseComposedBundle(ctx context.Context, cluster, ns, name string, paused bool) error {
	subject := bus.OperatorBundlesSubject(cluster, "pause")
	if !paused {
		subject = bus.OperatorBundlesSubject(cluster, "resume")
	}
	req := bus.BundlePauseRequest{Namespace: ns, Name: name, Paused: paused}
	respData, err := f.requestTo(subject, req, configPauseResumeTimeout)
	if err != nil {
		return err
	}
	var resp bus.BundlePauseResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return fmt.Errorf("pause bundle decode: %w", err)
	}
	return f.codeToErr(resp.Code, resp.Error)
}

func (f *busConfigBrood) CreateCatalogSource(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Namespace: ns, Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorCatalogSubject(cluster, "sourcecreate"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("create source decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) UpdateCatalogSource(ctx context.Context, cluster, ns, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Namespace: ns, Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorCatalogSubject(cluster, "sourceupdate"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("update source decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) DeleteCatalogSource(ctx context.Context, cluster, ns, name string) error {
	req := bus.ConfigDeleteRequest{Namespace: ns, Name: name}
	respData, err := f.requestTo(bus.OperatorCatalogSubject(cluster, "sourcedelete"), req, configDeleteTimeout)
	if err != nil {
		return err
	}
	var resp bus.ConfigDeleteResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return fmt.Errorf("delete source decode: %w", err)
	}
	return f.codeToErr(resp.Code, resp.Error)
}

func (f *busConfigBrood) SyncCatalogSource(ctx context.Context, cluster string, req bus.CatalogSyncRequest) error {
	respData, err := f.requestTo(bus.OperatorCatalogSubject(cluster, "sourcesync"), req, configSyncTimeout)
	if err != nil {
		return err
	}
	var resp bus.CatalogSyncResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return fmt.Errorf("sync source decode: %w", err)
	}
	return f.codeToErr(resp.Code, resp.Error)
}

func (f *busConfigBrood) CatalogDoor(ctx context.Context, cluster, ns, name, token string) (bus.CatalogDoorResponse, error) {
	respData, err := f.readTo(ctx, bus.OperatorCatalogSubject(cluster, "sourcedoor"),
		bus.CatalogDoorRequest{Namespace: ns, Name: name, Token: token}, configGetTimeout)
	if err != nil {
		return bus.CatalogDoorResponse{}, err
	}
	var resp bus.CatalogDoorResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return bus.CatalogDoorResponse{}, fmt.Errorf("catalog door decode: %w", err)
	}
	return resp, f.codeToErr(resp.Code, resp.Error)
}

func (f *busConfigBrood) CatalogWebhook(ctx context.Context, cluster, ns, name string) (bus.CatalogWebhookResponse, error) {
	respData, err := f.readTo(ctx, bus.OperatorCatalogSubject(cluster, "sourcewebhook"),
		bus.CatalogWebhookRequest{Namespace: ns, Name: name}, configGetTimeout)
	if err != nil {
		return bus.CatalogWebhookResponse{}, err
	}
	var resp bus.CatalogWebhookResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return bus.CatalogWebhookResponse{}, fmt.Errorf("catalog webhook decode: %w", err)
	}
	return resp, f.codeToErr(resp.Code, resp.Error)
}

func (f *busConfigBrood) CreateJenkinsRole(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorRbacSubject(cluster, "rolecreate"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("create role decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) UpdateJenkinsRole(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorRbacSubject(cluster, "roleupdate"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("update role decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) DeleteJenkinsRole(ctx context.Context, cluster, name string) error {
	req := bus.ConfigDeleteRequest{Name: name}
	respData, err := f.requestTo(bus.OperatorRbacSubject(cluster, "roledelete"), req, configDeleteTimeout)
	if err != nil {
		return err
	}
	var resp bus.ConfigDeleteResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return fmt.Errorf("delete role decode: %w", err)
	}
	return f.codeToErr(resp.Code, resp.Error)
}

func (f *busConfigBrood) CreateJenkinsRoleBinding(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorRbacSubject(cluster, "bindingcreate"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("create binding decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) UpdateJenkinsRoleBinding(ctx context.Context, cluster, name string, obj json.RawMessage) (json.RawMessage, error) {
	req := bus.ConfigApplyRequest{Name: name, Object: obj}
	respData, err := f.requestTo(bus.OperatorRbacSubject(cluster, "bindingupdate"), req, configCreateUpdateTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.ConfigApplyResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("update binding decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Item, nil
}

func (f *busConfigBrood) DeleteJenkinsRoleBinding(ctx context.Context, cluster, name string) error {
	req := bus.ConfigDeleteRequest{Name: name}
	respData, err := f.requestTo(bus.OperatorRbacSubject(cluster, "bindingdelete"), req, configDeleteTimeout)
	if err != nil {
		return err
	}
	var resp bus.ConfigDeleteResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return fmt.Errorf("delete binding decode: %w", err)
	}
	return f.codeToErr(resp.Code, resp.Error)
}

// ComposeBundle goes over the bus uniformly for all clusters with 60s timeout.
func (f *busConfigBrood) ComposeBundle(ctx context.Context, cluster, ns string, spec json.RawMessage) (*bus.BundleComposePreview, error) {
	req := bus.BundleComposeRequest{Namespace: ns, Spec: spec}
	respData, err := f.readTo(ctx, bus.OperatorBundlesSubject(cluster, "preview"), req, configComposeTimeout)
	if err != nil {
		return nil, err
	}
	var resp bus.BundleComposeResponse
	if err := json.Unmarshal(respData, &resp); err != nil {
		return nil, fmt.Errorf("compose decode: %w", err)
	}
	if resp.Code != "" {
		return nil, f.codeToErr(resp.Code, resp.Error)
	}
	return resp.Preview, nil
}
