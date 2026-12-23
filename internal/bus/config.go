package bus

import "encoding/json"

// OperatorBundlesSubject returns operator.<cluster>.bundles.<verb>.
// verb ∈ list|get|create|update|delete|preview|pause|resume|tenantcontent.
// Request/response types per verb are defined below in this file.
func OperatorBundlesSubject(cluster, verb string) string {
	return "operator." + cluster + ".bundles." + verb
}

// OperatorCatalogSubject returns operator.<cluster>.catalog.<verb>.
// verb ∈ itemlist|itemget|sourcelist|sourceget|sourcecreate|sourceupdate|
//
//	sourcedelete|sourcesync.
//
// Request/response types per verb are defined below in this file.
func OperatorCatalogSubject(cluster, verb string) string {
	return "operator." + cluster + ".catalog." + verb
}

// OperatorRbacSubject returns operator.<cluster>.rbac.<verb>.
// verb ∈ rolelist|roleget|rolecreate|roleupdate|roledelete|
//
//	bindinglist|bindingget|bindingcreate|bindingupdate|bindingdelete.
//
// Request/response types per verb are defined below in this file.
func OperatorRbacSubject(cluster, verb string) string {
	return "operator." + cluster + ".rbac." + verb
}

// OperatorProvisioningDefaultsSubject returns operator.<cluster>.provisioningdefaults.<verb>.
// verb ∈ get|update.
func OperatorProvisioningDefaultsSubject(cluster, verb string) string {
	return "operator." + cluster + ".provisioningdefaults." + verb
}

// OperatorAssistantConfigSubject returns operator.<cluster>.assistantconfig.<verb>.
// verb is update. The update takes ConfigApplyRequest and answers ConfigApplyResponse.
func OperatorAssistantConfigSubject(cluster, verb string) string {
	return "operator." + cluster + ".assistantconfig." + verb
}

// OperatorVersionProfilesSubject returns operator.<cluster>.versionprofiles.<verb>.
// verb ∈ list|get|create|update|delete|view.
func OperatorVersionProfilesSubject(cluster, verb string) string {
	return "operator." + cluster + ".versionprofiles." + verb
}

// OperatorCellPoolsSubject returns operator.<cluster>.cellpools.<verb>.
// verb ∈ list|get|scale. list takes ConfigListRequest and answers
// ConfigListResponse. get takes ConfigGetRequest and answers
// ConfigGetResponse. scale takes CellPoolScaleRequest and answers
// ConfigGetResponse with the stored pool after the write.
func OperatorCellPoolsSubject(cluster, verb string) string {
	return "operator." + cluster + ".cellpools." + verb
}

// TenantBundleContentRequest is the payload for bundles.tenantcontent. Tenant
// names a Tenant that the member cluster holds.
type TenantBundleContentRequest struct {
	Tenant string `json:"tenant"`
}

// TenantBundleContentResponse is the reply for bundles.tenantcontent. An empty
// Bundle means the Tenant has no pipelines bundle ref, or the ref names no
// ComposedBundle. A nil Content means the bundle has no contentRef, or its
// ConfigMap is absent. Code CodeNotFound means the member holds no such Tenant.
// Content holds only the keys a pipeline read needs. Held is true when the
// Tenant's member cells (active or standby) record an ItemsHeld warning for the Tenant.
type TenantBundleContentResponse struct {
	Bundle  json.RawMessage   `json:"bundle,omitempty"`
	Content map[string]string `json:"content,omitempty"`
	Held    bool              `json:"held,omitempty"`
	Code    string            `json:"code,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// CellPoolScaleRequest is the payload for cellpools.scale. It carries the
// pool name and the scale dials only, so a structural edit cannot reach the
// operator. A nil dial keeps its stored value.
type CellPoolScaleRequest struct {
	Name               string  `json:"name"`
	Warm               *int32  `json:"warm,omitempty"`
	MaxCells           *int32  `json:"maxCells,omitempty"`
	MaxTenantsPerCell  *int32  `json:"maxTenantsPerCell,omitempty"`
	UnreadyGracePeriod *string `json:"unreadyGracePeriod,omitempty"`
}

// ---------------------------------------------------------------------------
// Generic request/response types (DP1). The same types serve every config kind;
// the subject encodes the kind.
// ---------------------------------------------------------------------------

// ListPageBudget bounds one list reply below the NATS 1 MiB max_payload.
// The operator pages a controllers, config, brood-operation, or brood-schedule list
// to fit this budget.
const ListPageBudget = 900 * 1024

// ConfigListRequest is the payload for *list subjects (bundles.list,
// catalog.itemlist, catalog.sourcelist, rbac.rolelist, rbac.bindinglist,
// versionprofiles.list, versionprofiles.view, cellpools.list).
// Namespace is ignored for cluster-scoped kinds (JenkinsRole, JenkinsRoleBinding,
// JenkinsVersionProfile, CellPool).
// After is the Next key of the previous page. Empty requests the first page.
type ConfigListRequest struct {
	Namespace string `json:"namespace,omitempty"`
	After     string `json:"after,omitempty"`
}

// ConfigListResponse is the reply for *list subjects.
// Next is the After key of the following page. Empty on the last page.
type ConfigListResponse struct {
	Items []json.RawMessage `json:"items,omitempty"`
	Next  string            `json:"next,omitempty"`
	Code  string            `json:"code,omitempty"`
	Error string            `json:"error,omitempty"`
}

// CatalogItemSummary is the per-item shape returned by catalog.itemlist.
// It intentionally omits status.content so the list reply stays under the
// 900KB request-reply budget. Full detail is available via catalog.itemget.
type CatalogItemSummary struct {
	Name        string   `json:"name"`
	Namespace   string   `json:"namespace"`
	DisplayName string   `json:"displayName,omitempty"`
	Type        string   `json:"type"`
	SourceRef   string   `json:"sourceRef"`
	Version     string   `json:"version,omitempty"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Valid       bool     `json:"valid"`
	Message     string   `json:"message,omitempty"`
	ContentHash string   `json:"contentHash,omitempty"`
	// Variables carries the item's declared variables so list consumers (the
	// wizard's typed variable widgets) don't need a per-item detail fetch.
	Variables []CatalogVariableSummary `json:"variables,omitempty"`
	// PluginName is the update-center plugin an item was derived for. The
	// browser collapses rows by it, so a plugin stored at three versions is one
	// row with a version selector rather than three rows. Empty for every item
	// that is not update-center-derived.
	PluginName string `json:"pluginName,omitempty"`
	// Compat carries the item's advisory per-profile verdicts so the browser can
	// badge a row without a per-item detail fetch. Advisory only: a badge never
	// disables selection.
	Compat []CatalogItemCompatSummary `json:"compat,omitempty"`
}

// CatalogItemCompatSummary mirrors v1alpha1.CatalogItemCompat for list replies;
// bus stays free of the API-types dependency.
type CatalogItemCompatSummary struct {
	Profile        string `json:"profile"`
	JenkinsVersion string `json:"jenkinsVersion,omitempty"`
	Verdict        string `json:"verdict"`
	Message        string `json:"message,omitempty"`
}

// CatalogVariableSummary mirrors v1alpha1.CatalogVariable for list replies;
// bus stays free of the API-types dependency.
type CatalogVariableSummary struct {
	Name          string   `json:"name"`
	Default       string   `json:"default,omitempty"`
	Description   string   `json:"description,omitempty"`
	Required      bool     `json:"required,omitempty"`
	Type          string   `json:"type,omitempty"`
	AllowedValues []string `json:"allowedValues,omitempty"`
}

// ConfigGetRequest is the payload for *get subjects (bundles.get, catalog.itemget,
// catalog.sourceget, rbac.roleget, rbac.bindingget).
type ConfigGetRequest struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ConfigGetResponse is the reply for *get subjects.
type ConfigGetResponse struct {
	Item  json.RawMessage `json:"item,omitempty"`
	Code  string          `json:"code,omitempty"`
	Error string          `json:"error,omitempty"`
}

// ConfigApplyRequest is the payload for create and update subjects
// (bundles.create, bundles.update, catalog.sourcecreate, catalog.sourceupdate,
// rbac.rolecreate, rbac.roleupdate, rbac.bindingcreate, rbac.bindingupdate).
// Object carries the full CR body (apiVersion/kind/metadata/spec).
type ConfigApplyRequest struct {
	Namespace string          `json:"namespace"`
	Name      string          `json:"name"`
	Object    json.RawMessage `json:"object"`
}

// ConfigApplyResponse is the reply for create and update subjects.
type ConfigApplyResponse struct {
	Item  json.RawMessage `json:"item,omitempty"`
	Code  string          `json:"code,omitempty"`
	Error string          `json:"error,omitempty"`
}

// ConfigDeleteRequest is the payload for *delete subjects (bundles.delete,
// catalog.sourcedelete, rbac.roledelete, rbac.bindingdelete).
type ConfigDeleteRequest struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ConfigDeleteResponse is the reply for *delete subjects.
type ConfigDeleteResponse struct {
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

// VersionProfileView is one JenkinsVersionProfile CR enriched with resolved
// plugin lines from the target operator namespace.
type VersionProfileView struct {
	Item            json.RawMessage `json:"item"`
	ResolvedPlugins []string        `json:"resolvedPlugins,omitempty"`
	ResolveVersion  string          `json:"resolveVersion,omitempty"`
}

// VersionProfileViewResponse is the reply for versionprofiles.view subjects.
// Each element of Profiles is one marshalled VersionProfileView. Next is the
// After key of the following page. Empty on the last page.
type VersionProfileViewResponse struct {
	Profiles []json.RawMessage `json:"profiles,omitempty"`
	Next     string            `json:"next,omitempty"`
	Code     string            `json:"code,omitempty"`
	Error    string            `json:"error,omitempty"`
}

// BundlePauseRequest is the payload for bundles.pause and bundles.resume.
// Paused=true means pause; Paused=false means resume.
type BundlePauseRequest struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Paused    bool   `json:"paused"`
}

// BundlePauseResponse is the reply for bundles.pause and bundles.resume.
type BundlePauseResponse struct {
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

// BundleComposeRequest is the payload for bundles.preview.
type BundleComposeRequest struct {
	Namespace string          `json:"namespace"`
	Spec      json.RawMessage `json:"spec"`
}

// BundleComposeResponse is the reply for bundles.preview.
type BundleComposeResponse struct {
	Preview *BundleComposePreview `json:"preview,omitempty"`
	Code    string                `json:"code,omitempty"`
	Error   string                `json:"error,omitempty"`
}

// BundleComposePreview carries the full preview output from the composer.
// All YAML fields are rendered strings; Missing, Drifted, Warnings,
// UnresolvedVariables, and Errors are informational lists.
type BundleComposePreview struct {
	BundleYAML            string                    `json:"bundleYaml"`
	JenkinsYAML           string                    `json:"jenkinsYaml"`
	PluginsYAML           string                    `json:"pluginsYaml"`
	ItemsYAML             string                    `json:"itemsYaml"`
	RbacYAML              string                    `json:"rbacYaml"`
	PipelineTemplatesYAML string                    `json:"pipelineTemplatesYaml"`
	Missing               []string                  `json:"missing"`
	Drifted               []string                  `json:"drifted"`
	Warnings              []string                  `json:"warnings"`
	UnresolvedVariables   []string                  `json:"unresolvedVariables"`
	Errors                []string                  `json:"errors,omitempty"`
	PinPreflight          PinPreflightReport        `json:"pinPreflight"`
	PipelineTemplates     []PipelineTemplateSummary `json:"pipelineTemplates"`
}

// PipelineTemplateSummary is one pipeline-template a composition
// delivered, in the preview and validate responses' pipelineTemplates
// array (design bundle-composition-surface delta). DisplayName and
// Description mirror the delivered document's metadata and are empty
// when the document sets none.
type PipelineTemplateSummary struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
}

// PinConflict is a bundle-pinned plugin whose version differs from the
// resolved set's version for the same artifact.
type PinConflict struct {
	ArtifactID    string `json:"artifactId"`
	BundleVersion string `json:"bundleVersion"`
	SetVersion    string `json:"setVersion"`
}

// MissingPlugin is a bundle-pinned plugin whose artifact ID is absent from
// the resolved set. Advisory only — never a conflict.
type MissingPlugin struct {
	ArtifactID    string `json:"artifactId"`
	BundleVersion string `json:"bundleVersion"`
}

// PinPreflightReport is the result of comparing a bundle's plugin pins
// against a resolved plugin set. bus does not import internal/bundle, so this
// mirrors bundle.PinPreflightReport as the wire shape.
type PinPreflightReport struct {
	Conflicts []PinConflict   `json:"conflicts"`
	Missing   []MissingPlugin `json:"missing"`
}

// CatalogSyncTriggerWebhook is the trigger of a sync request of a push event.
const CatalogSyncTriggerWebhook = "webhook"

// CatalogSyncRequest is the payload for catalog.sourcesync.
type CatalogSyncRequest struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Trigger is empty for a user request and CatalogSyncTriggerWebhook for a
	// push event. The operator refuses another value.
	Trigger string `json:"trigger,omitempty"`
}

// CatalogSyncResponse is the reply for catalog.sourcesync.
type CatalogSyncResponse struct {
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}

// OperatorForgeSubject returns operator.<cluster>.forge.<verb>.
// verb is one of check, read, or pullrequest. A later change adds issue. The request and reply types live in internal/forge/forgeapi.
func OperatorForgeSubject(cluster, verb string) string {
	return "operator." + cluster + ".forge." + verb
}

// OperatorAgentTasksSubject returns operator.<cluster>.agenttasks.<verb>. verb
// is apply or delete. The request and reply types live in
// internal/agenttask/taskapi.
func OperatorAgentTasksSubject(cluster, verb string) string {
	return "operator." + cluster + ".agenttasks." + verb
}

// OperatorSandboxSubject returns operator.<cluster>.sandbox.<verb>. The verbs
// and the request and reply types are in internal/agent/sandbox/sandboxapi.
func OperatorSandboxSubject(cluster, verb string) string {
	return "operator." + cluster + ".sandbox." + verb
}

// OperatorAssistantKeysSubject returns operator.<cluster>.assistantkeys.<verb>.
// verb is set or clear. Both take AssistantKeyRequest and answer
// AssistantKeyResponse. The subject is core NATS only: no stream and no KV
// bucket may capture it, because the request carries a provider key.
func OperatorAssistantKeysSubject(cluster, verb string) string {
	return "operator." + cluster + ".assistantkeys." + verb
}
