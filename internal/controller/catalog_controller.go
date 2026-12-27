package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/oci"
)

const (
	// defaultSyncIntervalSec is the default sync interval for CatalogSources that
	// do not specify a SyncIntervalSeconds.
	defaultSyncIntervalSec = 300

	// minSyncIntervalSec is the minimum allowed sync interval, enforced to
	// prevent tight polling loops.
	minSyncIntervalSec = 30

	// syncRequestedAtAnno is the annotation key for requesting an immediate sync.
	// Any new value is a request.
	syncRequestedAtAnno = "varroa.dev/sync-requested-at"

	// webhookSyncRequestedAtAnno marks a request of the webhook door. It holds
	// the same value as syncRequestedAtAnno for such a request.
	webhookSyncRequestedAtAnno = "varroa.dev/webhook-sync-requested-at"

	// ItemMissingRevision is the observedRevisions value recorded for an
	// itemRef input whose CatalogItem does not resolve. It is deliberately not
	// valid sha256 hex, so it can never collide with a real content hash.
	ItemMissingRevision = "<missing>"

	// itemFieldsKeySuffix follows the input index in the observedRevisions key
	// of bundle.ItemFieldsRevision. The plain index keeps the content hash,
	// which the API shows as the revision of the input.
	itemFieldsKeySuffix = "/fields"

	// ucFullPassInterval bounds how long the update-center arm may rely on its
	// digest before deriving every item again. The digest covers the inventory
	// and the version profiles, so it catches every upstream change; this pass
	// exists to repair what the digest cannot see — items deleted or edited
	// out of band, and writes that failed with a warning on an earlier pass.
	ucFullPassInterval = 30 * time.Minute

	// catalogFetchTimeout limits the remote fetch work of one CatalogSource
	// sync or one ComposedBundle reconcile: the git clone or ls-remote, the
	// OCI resolve and pull, and the compose. The catalog ticker reconciles
	// every source and bundle in series, so a git remote or a registry that
	// never answers must not stop every catalog sync. Status writes use the
	// ticker context, so a sync that reaches this limit still records its
	// error.
	catalogFetchTimeout = 2 * time.Minute

	// catalogSourceLabel is the label key set on CatalogItems to identify their
	// originating CatalogSource.
	catalogSourceLabel = "varroa.dev/catalog-source"

	// catalogTypeLabel is the label key set on CatalogItems for their type.
	catalogTypeLabel = "varroa.dev/catalog-type"

	// indexFileCondition is the CatalogSource condition that tells whether the
	// last sync attempt that read the tree found catalog.yaml. A source gets it
	// before the first item write from the file and keeps it, so its presence
	// records that the source uses an index file. Never remove it from a source.
	indexFileCondition     = "IndexFile"
	indexFileReasonFound   = "IndexFileFound"
	indexFileReasonMissing = "IndexFileMissing"
)

// CatalogReconciler synchronizes CatalogSource CRDs from git repositories
// and reconciles ComposedBundle CRDs.
type CatalogReconciler struct {
	client            ResourceClient
	store             crdstore.Backend
	cloner            *bundle.GitCloner
	resolver          *bundle.Resolver
	cloneCache        *bundle.CloneCache
	workDir           string
	logger            *slog.Logger
	operatorNamespace string

	// bffServiceAccount is VARROA_BFF_SERVICE_ACCOUNT, the name of the BFF
	// ServiceAccount that reads composed-bundle content. It resolves in
	// operatorNamespace. Empty means this deployment runs no BFF, so the
	// reconciler writes no content read grant.
	bffServiceAccount string

	// ucBaseURL is VARROA_UPDATE_CENTER_URL. Empty means the update center is
	// not enabled, which the reserved source reports as an error rather than
	// deriving nothing silently.
	ucBaseURL string
	// ucHTTP is this reconciler's OWN client, with a timeout. It deliberately
	// does not share UpdateCenterReconciler's doer, which is http.DefaultClient
	// in production and has none: the catalog ticker is leader-only and
	// reconciles every source serially, so one hung fetch would stop all
	// catalog syncing.
	ucHTTP httpDoer

	// ucLastFullPass is when the update-center arm last wrote every derived
	// item. It gates the periodic repair pass described on ucFullPassInterval.
	// Process-local by design: it is a cost optimization, never a correctness
	// input, so losing it on restart or leader change simply forces one full
	// pass. Only the leader-elected catalog ticker touches it, single-threaded.
	ucLastFullPass time.Time

	// ucLastFullPassMessage is the status message that pass produced, replayed
	// by markUCUnchanged. A skipped pass must not invent a message, and it
	// cannot read the previous one off src: markSyncing has already
	// overwritten the phase by then, so an error left by setError would
	// otherwise be reported alongside Ready until the next derive.
	ucLastFullPassMessage string

	// webhookSecrets is the Secret client of the catalog webhook. Nil leaves
	// every webhook alone.
	webhookSecrets CatalogWebhookSecrets

	// composeWaits holds the wait of each bundle whose last compose hit a
	// fault or had an input with no revision to record, by "namespace/name".
	// A restart loses it, which costs one early compose. Only the
	// leader-elected catalog ticker touches it, single-threaded.
	composeWaits map[string]composeWait
}

// maxComposeWait is the most passes that a bundle waits between two composes of
// one change. It is about 4 minutes at the 15-second ticker.
const maxComposeWait = 15

// composeWait spaces the composes of one change of a bundle, because each one can
// pull every layer again.
type composeWait struct {
	change string // the change that the last compose tried to apply
	skip   int    // passes left to skip
	next   int    // passes to skip after one more compose
}

// httpDoer is the narrow HTTP seam the update-center arm needs.
type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// NewCatalogReconciler creates a new CatalogReconciler.
func NewCatalogReconciler(client ResourceClient, store crdstore.Backend, cloner *bundle.GitCloner, resolver *bundle.Resolver, cloneCache *bundle.CloneCache, workDir string, logger *slog.Logger, operatorNamespace, ucBaseURL string, ucHTTP httpDoer) *CatalogReconciler {
	if ucHTTP == nil {
		ucHTTP = &http.Client{Timeout: 30 * time.Second}
	}
	return &CatalogReconciler{
		client:            client,
		store:             store,
		cloner:            cloner,
		resolver:          resolver,
		cloneCache:        cloneCache,
		workDir:           workDir,
		logger:            logger,
		operatorNamespace: operatorNamespace,
		ucBaseURL:         strings.TrimRight(ucBaseURL, "/"),
		ucHTTP:            ucHTTP,
		composeWaits:      make(map[string]composeWait),
	}
}

// SetBFFServiceAccount sets VARROA_BFF_SERVICE_ACCOUNT, the name of the BFF
// ServiceAccount that the content read grant binds. An empty name disables the
// grant: a hive-mode deployment runs no BFF.
func (r *CatalogReconciler) SetBFFServiceAccount(name string) {
	r.bffServiceAccount = name
}

// SetWebhookSecrets sets the Secret client of the catalog webhook. With no
// client, the reconciler leaves every webhook alone.
func (r *CatalogReconciler) SetWebhookSecrets(s CatalogWebhookSecrets) {
	r.webhookSecrets = s
}

// Reconcile syncs a single CatalogSource: clones the repo, parses the index,
// creates or updates CatalogItem CRDs, and GCs stale items. Errors are
// communicated by setting the status to CatalogSyncError.
func (r *CatalogReconciler) Reconcile(ctx context.Context, src *v1alpha1.CatalogSource) {
	if src == nil {
		return
	}

	if src.Name == updateCenterSourceName {
		// Teardown backstop, ahead of the sync gate. UpdateCenterReconciler
		// returns early when the singleton is absent and is not registered at
		// all when VARROA_UPDATE_CENTER_URL is empty — so disabling the update
		// center is exactly the case where nothing else would remove the
		// reserved source. The owner reference covers a live cluster; this
		// covers a source orphaned by an install that predates it.
		if removed := r.teardownReservedSource(ctx, src); removed {
			return
		}
	}

	r.reconcileWebhook(ctx, src)
	cause := syncCause(src, time.Now())
	if cause == "" {
		return
	}
	src.Status.LastSyncTrigger = cause

	// Three-way dispatch. The reserved name is the only shape carrying neither
	// repoURL nor ociRef; CEL enforces that pairing but cannot see the
	// namespace, so the namespace guard lives here.
	switch {
	case src.Spec.RepoURL != "" || src.Spec.OCIRef != "":
	case src.Name == updateCenterSourceName && src.Namespace == r.operatorNamespace:
		r.markSyncing(ctx, src)
		r.reconcileUpdateCenterSource(ctx, src)
		return
	case src.Name == updateCenterSourceName:
		r.setError(ctx, src, fmt.Sprintf(
			"reserved name; the update-center catalog source is only valid in namespace %s", r.operatorNamespace))
		return
	default:
		r.setError(ctx, src, "must set either repoURL or ociRef")
		return
	}

	// Patch status to Syncing.
	r.markSyncing(ctx, src)

	// Build work directory.
	dir := filepath.Join(r.workDir, "catalogs", src.Namespace, src.Name)
	if err := os.RemoveAll(dir); err != nil {
		r.setError(ctx, src, fmt.Sprintf("clean work dir: %v", err))
		return
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		r.setError(ctx, src, fmt.Sprintf("create work dir: %v", err))
		return
	}

	fetchCtx, cancelFetch := context.WithTimeout(ctx, catalogFetchTimeout)
	defer cancelFetch()
	fetch := bundle.CatalogFetch{
		RepoURL:    src.Spec.RepoURL,
		Revision:   src.Spec.Revision,
		OCIRef:     src.Spec.OCIRef,
		Cloner:     r.cloner,
		CloneCache: r.cloneCache,
	}
	if src.Spec.RepoURL != "" && src.Spec.SecretRef != "" {
		secData, err := r.client.GetSecret(ctx, src.Spec.SecretRef, src.Namespace)
		if err != nil {
			r.setError(ctx, src, fmt.Sprintf("read git auth secret %s: %v", src.Spec.SecretRef, err))
			return
		}
		gitAuth, err := bundle.GitAuthFromSecret(secData, "")
		if err != nil {
			r.setError(ctx, src, fmt.Sprintf("bad git auth secret %s: %v", src.Spec.SecretRef, err))
			return
		}
		fetch.GitAuth = gitAuth
		// Enforce host-scoped credential use for basic-auth git secrets.
		// An annotations read failure must fail closed (treat as
		// unannotated) for basic-auth, never skip the check.
		ann, aErr := r.client.GetSecretAnnotations(ctx, src.Spec.SecretRef, src.Namespace)
		if aErr != nil {
			r.logger.Warn("failed to read git auth secret annotations; treating as unannotated",
				"secret", src.Spec.SecretRef, "error", aErr)
		}
		if hErr := bundle.CheckGitSecretHost(gitAuth, ann, src.Spec.RepoURL); hErr != nil {
			r.setError(ctx, src, fmt.Sprintf("git host check failed for secret %s: %v", src.Spec.SecretRef, hErr))
			return
		}
	} else if src.Spec.OCIRef != "" && src.Spec.SecretRef != "" {
		secData, err := r.client.GetSecret(ctx, src.Spec.SecretRef, src.Namespace)
		if err != nil {
			r.setError(ctx, src, fmt.Sprintf("read OCI auth secret %s: %v", src.Spec.SecretRef, err))
			return
		}
		ociAuth, err := bundle.OCIAuthFromSecret(secData)
		if err != nil {
			r.setError(ctx, src, fmt.Sprintf("bad OCI auth secret %s: %v", src.Spec.SecretRef, err))
			return
		}
		fetch.OCIAuth = ociAuth
	}

	// Clone the repository, or pull the OCI catalog layer.
	rev, err := bundle.FetchCatalog(fetchCtx, fetch, dir)
	if err != nil {
		r.setError(ctx, src, err.Error())
		return
	}

	// Determine catalog root directory.
	targetDir, err := bundle.CatalogRoot(dir, src.Spec.Path)
	if err != nil {
		r.setError(ctx, src, err.Error())
		return
	}

	// The parse of a tree with no index file scans the directory convention. A
	// fault of that scan must not hide the absent file, so the check comes first.
	hasIndex := bundle.HasIndexFile(targetDir)
	recorded := findTemplateCatalogCondition(src.Status.Conditions, indexFileCondition) != nil
	if !hasIndex {
		if err := r.checkMissingIndexFile(ctx, src); err != nil {
			r.setError(ctx, src, fmt.Sprintf("parse catalog index: %v", err))
			return
		}
	} else if recorded {
		// The file is back, also when the parse below refuses it.
		setIndexFileFound(src)
	}

	// Parse the catalog index and read the file of each entry. An error returns
	// before the first write, so each item keeps the content of the last sync.
	index, err := bundle.ParseCatalogIndex(targetDir)
	if err != nil {
		r.setError(ctx, src, fmt.Sprintf("parse catalog index: %v", err))
		return
	}
	// This check comes before the first record. A record that an empty index made
	// would refuse the directory convention for a source that never left it.
	if hasIndex && len(index.Items) == 0 {
		if err := r.checkEmptyIndex(ctx, src); err != nil {
			r.setError(ctx, src, fmt.Sprintf("parse catalog index: %v", err))
			return
		}
	}
	if hasIndex && !recorded {
		// The first record is stored before the first item write: an item with
		// no record can look like one of the directory convention.
		setIndexFileFound(src)
		if err := r.patchSourceStatus(ctx, src); err != nil {
			r.setError(ctx, src, fmt.Sprintf("record the index file: %v", err))
			return
		}
	}

	// Create or update CatalogItem CRDs for each index entry.
	desired := make(map[string]bool)
	var warnings []string
	for i := range index.Items {
		entry := &index.Items[i]
		valid, msg := entry.Validate()

		status := v1alpha1.CatalogItemStatus{
			ContentHash:      entry.ContentHash,
			ObservedRevision: rev,
			Valid:            valid,
			Message:          msg,
		}
		if valid {
			status.Content = string(entry.Content)
		}

		item := &v1alpha1.CatalogItem{
			ObjectMeta: metav1.ObjectMeta{
				Name:      deterministicName(src.Name, entry.Path),
				Namespace: src.Namespace,
				Labels: map[string]string{
					catalogSourceLabel: src.Name,
					catalogTypeLabel:   entry.Type,
				},
				OwnerReferences: []metav1.OwnerReference{
					ownerRef(src),
				},
			},
			Spec: v1alpha1.CatalogItemSpec{
				SourceRef:   src.Name,
				Type:        v1alpha1.CatalogItemType(entry.Type),
				DisplayName: entry.DisplayName,
				Description: entry.Description,
				Path:        entry.Path,
				Version:     entry.Version,
				Tags:        entry.Tags,
				Variables:   convertVariables(entry.Variables),
				Requires:    entry.Requires,
			},
			Status: status,
		}

		itemWarnings, _ := r.writeCatalogItem(ctx, src, item, desired)
		warnings = append(warnings, itemWarnings...)
	}

	// GC stale CatalogItems that were present on the cluster but are no longer
	// in the index. checkEmptyIndex found no item for an index file with no entry.
	if !hasIndex || len(index.Items) > 0 {
		_ = r.pruneCatalogItems(ctx, src, desired)
	}

	r.setReady(ctx, src, rev, len(desired), warnings)
}

// checkMissingIndexFile returns an error when src synced with an index file
// before. The caller found none in the tree, so the prune would delete the items
// of that file, and the tree does not tell a mistake from a wanted change.
func (r *CatalogReconciler) checkMissingIndexFile(ctx context.Context, src *v1alpha1.CatalogSource) error {
	used, err := r.usedIndexFile(ctx, src)
	if err != nil || !used {
		return err
	}
	missing := fmt.Errorf("the file %q is absent, and an earlier sync used an index file. No item changed. "+
		"Put the file back or correct the source location. "+
		"To use the directory convention, delete this source and make it again",
		path.Join(src.Spec.Path, "catalog.yaml"))
	src.Status.Conditions = setTemplateCatalogCondition(src.Status.Conditions, v1alpha1.TemplateCatalogCondition{
		Type: indexFileCondition, Status: metav1.ConditionFalse, Reason: indexFileReasonMissing, Message: missing.Error(),
	})
	return missing
}

// checkEmptyIndex returns an error when src has an item now. The caller found an
// index file with no entry, so the prune would delete each item, and the file
// does not tell a mistake from a wanted change.
func (r *CatalogReconciler) checkEmptyIndex(ctx context.Context, src *v1alpha1.CatalogSource) error {
	items, err := r.ownedItems(ctx, src)
	if err != nil || len(items) == 0 {
		return err
	}
	return fmt.Errorf("the file %q has no entry, and this source has items (%d). No item changed. "+
		"Put the entries back. "+
		"To use an index with no entry, delete this source and make it again",
		path.Join(src.Spec.Path, "catalog.yaml"), len(items))
}

// ownedItems returns the items that a sync of src can delete.
func (r *CatalogReconciler) ownedItems(ctx context.Context, src *v1alpha1.CatalogSource) ([]*v1alpha1.CatalogItem, error) {
	items, err := crdstore.List[v1alpha1.CatalogItem](ctx, r.store, src.Namespace, fmt.Sprintf("%s=%s", catalogSourceLabel, src.Name))
	if err != nil {
		return nil, fmt.Errorf("list the items of the source: %w", err)
	}
	return slices.DeleteFunc(items, func(item *v1alpha1.CatalogItem) bool {
		return !itemOwnedBy(item.Labels, item.OwnerReferences, src)
	}), nil
}

// setIndexFileFound sets the condition IndexFile of src to found. The caller
// stores it.
func setIndexFileFound(src *v1alpha1.CatalogSource) {
	src.Status.Conditions = setTemplateCatalogCondition(src.Status.Conditions, v1alpha1.TemplateCatalogCondition{
		Type: indexFileCondition, Status: metav1.ConditionTrue, Reason: indexFileReasonFound,
		Message: "catalog.yaml declares the items of this source",
	})
}

// usedIndexFile reports whether an earlier sync of src used an index file. A
// source with no condition IndexFile can have items of an operator that did not
// write it. Then one item that the directory convention cannot give is the proof.
func (r *CatalogReconciler) usedIndexFile(ctx context.Context, src *v1alpha1.CatalogSource) (bool, error) {
	if findTemplateCatalogCondition(src.Status.Conditions, indexFileCondition) != nil {
		return true, nil
	}
	items, err := r.ownedItems(ctx, src)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(items, func(item *v1alpha1.CatalogItem) bool {
		return !bundle.IsConventionItem(&item.Spec)
	}), nil
}

// patchSourceStatus writes the status of src. It writes nothing when the source
// is absent or when another source has the name now: a person can delete the
// source and make it again during a sync, and the new source must not get the
// history of the old one. The apiserver ignores metadata.uid in a status patch,
// so the UID comes from a read.
func (r *CatalogReconciler) patchSourceStatus(ctx context.Context, src *v1alpha1.CatalogSource) error {
	live, err := crdstore.Get[v1alpha1.CatalogSource](ctx, r.store, src.Name, src.Namespace)
	if err != nil {
		return fmt.Errorf("read the source before the status write: %w", err)
	}
	if live.UID != src.UID {
		return errors.New("another source has this name now")
	}
	return crdstore.PatchStatus[v1alpha1.CatalogSource](ctx, r.store, src.Name, src.Namespace, &src.Status)
}

// markSyncing patches the source to the Syncing phase.
func (r *CatalogReconciler) markSyncing(ctx context.Context, src *v1alpha1.CatalogSource) {
	src.Status.Phase = v1alpha1.CatalogSyncSyncing
	if err := r.patchSourceStatus(ctx, src); err != nil {
		r.logger.Error("failed to patch catalog source status to syncing",
			"source", src.Name, "namespace", src.Namespace, "error", err)
	}
}

// teardownReservedSource removes a reserved-name source in the operator
// namespace when the UpdateCenter singleton does not exist. It reports whether
// the source was deleted, in which case the caller must not go on to sync it.
func (r *CatalogReconciler) teardownReservedSource(ctx context.Context, src *v1alpha1.CatalogSource) bool {
	if src.Namespace != r.operatorNamespace {
		return false
	}
	_, err := crdstore.Get[v1alpha1.UpdateCenter](ctx, r.store, updateCenterSingletonName, "")
	if err == nil {
		return false
	}
	if !apierrors.IsNotFound(err) {
		r.logger.Warn("failed to read the UpdateCenter singleton; leaving the reserved source alone",
			"error", err)
		return false
	}
	r.logger.Info("removing the reserved catalog source: the UpdateCenter singleton is absent",
		"namespace", src.Namespace)
	if err := crdstore.Delete[v1alpha1.CatalogSource](ctx, r.store, src.Name, src.Namespace); err != nil {
		r.logger.Error("failed to delete the reserved catalog source", "error", err)
		return false
	}
	return true
}

// maxComposedContentBytes bounds the stored composed content. The desired-state
// command carries this content in one NATS message of at most 1 MiB.
const maxComposedContentBytes = 900 * 1024

// composedContentSize returns the total byte size of the composed content, and
// the largest key with its size. On a tie, the smaller key name wins.
func composedContentSize(data map[string]string) (total int, largestKey string, largestLen int) {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		n := len(data[k])
		total += n
		if n > largestLen {
			largestKey, largestLen = k, n
		}
	}
	return total, largestKey, largestLen
}

// errBundleVersionSplit marks content of another bundle version than the one
// that status.resolvedHash names. The catalog reconciler writes the content
// first and the status second, so a reader can meet the time between the two.
// The caller applies nothing and gives no verdict in that pass.
var errBundleVersionSplit = errors.New("the bundle content and the bundle status hold different versions")

// contentMatchesStatus reports whether data, the content ConfigMap of cb,
// holds the version that status.resolvedHash names. Content with no hash
// matches: only an operator without this key wrote it, and the next version
// adds the key.
func contentMatchesStatus(cb *v1alpha1.ComposedBundle, data map[string]string) bool {
	hash := data[bundle.ResolvedHashConfigMapKey]
	return hash == "" || hash == cb.Status.ResolvedHash
}

// ReconcileComposedBundle updates the status of a ComposedBundle by composing
// its referenced items, materializing git inputs, and storing merged unresolved
// content in a ConfigMap.
func (r *CatalogReconciler) ReconcileComposedBundle(ctx context.Context, cb *v1alpha1.ComposedBundle) {
	if cb == nil {
		return
	}

	logger := r.logger.With("name", cb.Name, "namespace", cb.Namespace)

	fetchCtx, cancelFetch := context.WithTimeout(ctx, catalogFetchTimeout)
	defer cancelFetch()

	previousPhase := cb.Status.Phase
	previousContentRef := cb.Status.ContentRef
	waitKey := cb.Namespace + "/" + cb.Name

	// Build inputSummary from spec.inputs for status projection.
	var inputSummary []v1alpha1.InputSummaryEntry
	for _, input := range cb.Spec.Inputs {
		if input.ItemRef != nil {
			entryType := ""
			resolvedNS := ""
			if input.ItemRef.Namespace != "" {
				item, err := crdstore.Get[v1alpha1.CatalogItem](ctx, r.store, input.ItemRef.Name, input.ItemRef.Namespace)
				if err == nil && item != nil {
					entryType, resolvedNS = string(item.Spec.Type), input.ItemRef.Namespace
				}
			} else {
				item, err := crdstore.Get[v1alpha1.CatalogItem](ctx, r.store, input.ItemRef.Name, cb.Namespace)
				if err == nil && item != nil {
					entryType, resolvedNS = string(item.Spec.Type), cb.Namespace
				} else if r.operatorNamespace != "" && r.operatorNamespace != cb.Namespace {
					item, err = crdstore.Get[v1alpha1.CatalogItem](ctx, r.store, input.ItemRef.Name, r.operatorNamespace)
					if err == nil && item != nil {
						entryType, resolvedNS = string(item.Spec.Type), r.operatorNamespace
					}
				}
			}
			inputSummary = append(inputSummary, v1alpha1.InputSummaryEntry{
				Kind:      "itemRef",
				Type:      entryType,
				Namespace: resolvedNS,
			})
		} else if input.GitSource != nil {
			inputSummary = append(inputSummary, v1alpha1.InputSummaryEntry{
				Kind: "gitSource",
				Type: "git",
			})
		} else if input.OCISource != nil {
			inputSummary = append(inputSummary, v1alpha1.InputSummaryEntry{
				Kind: "ociSource",
				Type: "oci",
			})
		}
	}

	// Pre-compute observed revisions for git inputs to detect drift. The keys are
	// input indexes, so a revision of another generation can belong to an input
	// that the spec no longer holds. A new generation starts with none.
	generationChanged := cb.Generation != cb.Status.ObservedGeneration
	observedRevisions := make(map[string]string)
	if !generationChanged {
		maps.Copy(observedRevisions, cb.Status.ObservedRevisions)
	}

	// Check for git input drift via ls-remote and itemRef drift via the
	// referenced CatalogItem's content hash and fields. Collect resolved
	// auth for the composition pass. Skip compose entirely if all inputs are unchanged
	// and content exists.
	driftDetected := false
	// inputUnread is true when one drift check gave no answer in this pass.
	inputUnread := false
	resolvedAuth := make(map[int]*bundle.GitAuth)
	resolvedOCIAuth := make(map[int]*bundle.OCIAuth)
	for i, input := range cb.Spec.Inputs {
		inputKey := fmt.Sprintf("%d", i)

		if ref := input.ItemRef; ref != nil {
			var item *v1alpha1.CatalogItem
			var err error
			if ref.Namespace != "" {
				item, err = crdstore.Get[v1alpha1.CatalogItem](ctx, r.store, ref.Name, ref.Namespace)
			} else {
				item, err = crdstore.Get[v1alpha1.CatalogItem](ctx, r.store, ref.Name, cb.Namespace)
				// Fall back only when the local namespace genuinely has no
				// such item. Falling back on a transient local error would
				// let the operator-namespace NotFound overwrite it, and the
				// caller cannot then tell "absent everywhere" from "we could
				// not read it here".
				if (apierrors.IsNotFound(err) || (err == nil && item == nil)) &&
					r.operatorNamespace != "" && r.operatorNamespace != cb.Namespace {
					item, err = crdstore.Get[v1alpha1.CatalogItem](ctx, r.store, ref.Name, r.operatorNamespace)
				}
			}
			// An item that no longer resolves is recorded with a sentinel
			// rather than skipped. Skipping leaves no observedRevisions entry,
			// so the gate below sees no drift and the bundle goes on serving
			// content for an input that has since disappeared. The sentinel
			// makes the disappearance itself a drift event exactly once — the
			// composer then reports it via result.Missing — while the recorded
			// value stops it from forcing a recompose on every later tick.
			hash, fields := ItemMissingRevision, ItemMissingRevision
			switch {
			case err == nil && item != nil:
				hash, fields = item.Status.ContentHash, bundle.ItemFieldsRevision(item)
			case err != nil && !apierrors.IsNotFound(err):
				// A transient read failure is not a deletion. Recording the
				// sentinel here would flip a healthy bundle to Invalid on an
				// API blip, and then suppress drift for the rest of the outage
				// because the sentinel matches itself. Same policy as the git
				// and OCI branches below: record nothing this pass.
				logger.Warn("itemRef read failed; leaving the recorded revision alone",
					"input", i, "item", ref.Name, "error", err)
				inputUnread = true
				continue
			}
			// A missing entry differs too. Its bundle composes one time, because
			// the skip path below stores no revision.
			fieldsKey := inputKey + itemFieldsKeySuffix
			if observedRevisions[inputKey] != hash || observedRevisions[fieldsKey] != fields {
				driftDetected = true
			}
			observedRevisions[inputKey], observedRevisions[fieldsKey] = hash, fields
			continue
		}

		if input.GitSource == nil && input.OCISource == nil {
			continue
		}

		// Handle GitSource drift detection.
		if input.GitSource != nil {
			gs := input.GitSource

			// Resolve auth for the git input if a SecretRef is specified.
			var auth *bundle.GitAuth
			if gs.SecretRef != "" {
				secData, err := r.client.GetSecret(ctx, gs.SecretRef, cb.Namespace)
				if err != nil && !apierrors.IsNotFound(err) {
					r.keepAfterFault(ctx, cb, fmt.Sprintf("git input[%d]: read secret %s: %v", i, gs.SecretRef, err), inputSummary)
					return
				}
				if err != nil {
					r.reportCredentialError(ctx, cb, observedRevisions, inputSummary, fmt.Sprintf("git input[%d]: read secret %s: %v", i, gs.SecretRef, err))
					return
				}
				auth, err = bundle.GitAuthFromSecret(secData, "")
				if err != nil {
					r.reportCredentialError(ctx, cb, observedRevisions, inputSummary, fmt.Sprintf("git input[%d]: bad secret %s: %v", i, gs.SecretRef, err))
					return
				}
				resolvedAuth[i] = auth

				// Enforce host-scoped credential use for basic-auth git secrets.
				// A failed annotations read must fail closed for basic-auth:
				// the pass ends, and git never gets the credential.
				ann, aErr := r.client.GetSecretAnnotations(ctx, gs.SecretRef, cb.Namespace)
				if aErr != nil && !apierrors.IsNotFound(aErr) && auth.Mechanism() == "basic" {
					r.keepAfterFault(ctx, cb, fmt.Sprintf("git input[%d]: read the allowed hosts of secret %s: %v", i, gs.SecretRef, aErr), inputSummary)
					return
				}
				if hErr := bundle.CheckGitSecretHost(auth, ann, gs.RepoURL); hErr != nil {
					r.reportCredentialError(ctx, cb, observedRevisions, inputSummary, fmt.Sprintf("git input[%d]: %v", i, hErr))
					return
				}
			}

			// Check remote SHA for drift detection.
			sha, err := r.cloner.RemoteSHA(fetchCtx, gs.RepoURL, gs.Revision, auth)
			if err != nil {
				logger.Warn("git ls-remote failed", "input", i, "error", err)
				inputUnread = true
				continue
			}
			prevSHA := observedRevisions[inputKey]
			if prevSHA == sha && previousContentRef != "" {
				continue
			}
			// An input with no recorded revision composes one time, because the
			// skip path below stores no revision.
			if prevSHA != sha {
				driftDetected = true
			}
			observedRevisions[inputKey] = sha
		}

		// Handle OCISource drift detection.
		if input.OCISource != nil {
			ocs := input.OCISource

			// Resolve auth for the OCI input if a SecretRef is specified.
			var auth *bundle.OCIAuth
			if ocs.SecretRef != "" {
				secData, err := r.client.GetSecret(ctx, ocs.SecretRef, cb.Namespace)
				if err != nil && !apierrors.IsNotFound(err) {
					r.keepAfterFault(ctx, cb, fmt.Sprintf("OCI input[%d]: read secret %s: %v", i, ocs.SecretRef, err), inputSummary)
					return
				}
				if err != nil {
					r.reportCredentialError(ctx, cb, observedRevisions, inputSummary, fmt.Sprintf("OCI input[%d]: read secret %s: %v", i, ocs.SecretRef, err))
					return
				}
				auth, err = bundle.OCIAuthFromSecret(secData)
				if err != nil {
					r.reportCredentialError(ctx, cb, observedRevisions, inputSummary, fmt.Sprintf("OCI input[%d]: bad secret %s: %v", i, ocs.SecretRef, err))
					return
				}
				resolvedOCIAuth[i] = auth
			}

			// Build a temp docker config.json for auth (if any) to resolve the manifest digest.
			var configPath string
			var configDir string
			if auth != nil {
				var err error
				configPath, err = bundle.WriteDockerConfigJSON(auth)
				if err != nil {
					r.reportCredentialError(ctx, cb, observedRevisions, inputSummary, fmt.Sprintf("OCI input[%d]: prepare auth: %v", i, err))
					return
				}
				configDir = filepath.Dir(configPath)
				defer func() { _ = os.RemoveAll(configDir) }()
			}

			store, err := oci.NewRegistryStore(ocs.Ref, oci.RegistryOptions{
				CredentialConfigPath: configPath,
				Insecure:             false,
			})
			if err != nil {
				// The reference and the error can hold a login, also with no URL scheme.
				logger.Warn("OCI registry store failed", "input", i)
				inputUnread = true
				continue
			}

			// Resolve CURRENT manifest digest for drift detection.
			desc, err := store.Resolve(fetchCtx, ocs.Ref)
			if err != nil {
				logger.Warn("OCI resolve failed", "input", i, "ref", ocs.Ref, "error", auth.RedactError(err))
				inputUnread = true
				continue
			}
			digest := desc.Digest
			prevDigest := observedRevisions[inputKey]
			if prevDigest == digest && previousContentRef != "" {
				continue
			}
			if prevDigest != digest {
				driftDetected = true
			}
			observedRevisions[inputKey] = digest
		}
	}

	// If no drift, content ConfigMap exists, and we're not overdue for a
	// full sync, skip the expensive compose+write cycle. The ls-remote loop
	// above always runs, so drift is detected on every reconcile regardless.
	// Every credential passed its check above, so a credential error in the
	// status is repaired. The repair of a Secret changes no recorded revision.
	credentialRepaired := hasEntry(cb.Status.Errors, credentialErrorPrefix)
	if !generationChanged &&
		!credentialRepaired &&
		!r.isComposedBundleSyncDue(cb) &&
		!driftDetected &&
		previousContentRef != "" &&
		!r.hasNewGitInputs(cb, observedRevisions) &&
		!r.hasNewOCIInputs(cb, observedRevisions) {
		data, err := r.client.GetConfigMap(ctx, previousContentRef, cb.Namespace)
		// An Invalid bundle keeps the content of an earlier version, so only
		// the content of a usable bundle must match the status.
		usable := cb.Status.Phase == v1alpha1.ComposedBundleReady || cb.Status.Phase == v1alpha1.ComposedBundleDrifted
		split := err == nil && usable && !contentMatchesStatus(cb, data)
		// An unread input can fail the compose, so the new rules wait for it.
		oldRules := err == nil && usable && !inputUnread && data[bundle.ComposerRevisionConfigMapKey] != bundle.ComposerRevision
		if err == nil && !split && !oldRules {
			// This tick patches no status, so the grant is reconciled here. A
			// steady bundle takes this path on almost every tick, and a grant
			// removed by hand must still converge.
			//
			// This path carries the previous warnings forward, because no
			// compose ran to rebuild them. The grant entry is the exception:
			// it is derived from this tick's write, so the old one is stripped
			// first. Carrying it would grow the list on every failed tick.
			// The entry of a failed pass goes when each input has its recorded
			// revision again: the stored content is then the present version.
			grantErr := r.reconcileContentReadGrant(ctx, cb, previousContentRef)
			carried := withoutEntry(cb.Status.Warnings, contentGrantWarningPrefix)
			if !inputUnread {
				carried = withoutEntry(carried, passFaultWarningPrefix)
				delete(r.composeWaits, waitKey)
			}
			missing, drifted := inputFindings(cb.Spec.Inputs, observedRevisions)
			stale := len(carried) != len(cb.Status.Warnings) ||
				!slices.Equal(missing, cb.Status.MissingItems) || !slices.Equal(drifted, cb.Status.DriftedItems)
			// A write is needed only to add a new warning, to clear one the last
			// tick left behind, or to correct the lists of missing and drifted
			// items. A healthy steady state writes nothing.
			if grantErr == nil && !stale {
				return
			}
			warnings := carried
			if grantErr != nil {
				logger.Warn("failed to write content read grant", "error", grantErr)
				warnings = append(warnings, contentGrantWarning(grantErr))
			}
			status := r.buildStatus(cb, previousPhase, len(cb.Spec.Inputs), "",
				previousContentRef, observedRevisions, cb.Status.Errors,
				warnings, inputSummary)
			r.patchStatus(ctx, cb, status)
			return
		}
		switch {
		case split:
			// A status write failed after its content write, and the inputs
			// then went back to the version of the status. No drift shows
			// this, and each controller of the bundle holds until the repair.
			logger.Warn("content ConfigMap holds another version than the status, re-materializing", "contentRef", previousContentRef)
		case oldRules:
			logger.Info("content ConfigMap holds the result of another composer revision, composing again", "contentRef", previousContentRef)
		default:
			logger.Info("content ConfigMap missing, re-materializing", "contentRef", previousContentRef)
		}
	}

	// The first pass after a fault composes at once. Each further fault of the
	// same change doubles the wait. A new change ends it.
	change := fmt.Sprint(cb.UID, cb.Generation, observedRevisions)
	wait := r.composeWaits[waitKey]
	if wait.change != change {
		wait = composeWait{change: change}
	}
	if wait.skip > 0 {
		wait.skip--
		r.composeWaits[waitKey] = wait
		return
	}
	delete(r.composeWaits, waitKey)
	nextWait := composeWait{change: change, skip: wait.next, next: min(2*wait.next+1, maxComposeWait)}
	// Without a revision to record, each later pass finds the input new again.
	if r.hasNewGitInputs(cb, observedRevisions) || r.hasNewOCIInputs(cb, observedRevisions) {
		r.composeWaits[waitKey] = nextWait
	}
	composeFault := func(fault string) {
		r.composeWaits[waitKey] = nextWait
		r.keepAfterFault(ctx, cb, fault, inputSummary)
	}

	// Run the composition pipeline with pre-resolved git auth.
	composer := bundle.NewComposer(storeItemLookup{r.store}, r.resolver, r.workDir, r.operatorNamespace)
	result, err := composer.Compose(fetchCtx, cb.Namespace, &cb.Spec, resolvedAuth, resolvedOCIAuth)
	// A merge error over incomplete inputs is not a verdict, so the faults come first.
	if result != nil && len(result.Faults) > 0 {
		composeFault(strings.Join(result.Faults, "; "))
		return
	}
	if err != nil {
		status := r.buildStatus(cb, v1alpha1.ComposedBundleInvalid, len(cb.Spec.Inputs), "",
			previousContentRef, observedRevisions,
			[]string{fmt.Sprintf("compose error: %v", err)}, nil, inputSummary)
		// Last-good retention: keep previous content on re-materialization failure.
		r.applyStatusAndGrant(ctx, cb, status)
		return
	}

	// Determine phase from composition result.
	phase := v1alpha1.ComposedBundleReady
	allErrors := append([]string{}, result.Errors...)
	var allWarnings []string
	allWarnings = append(allWarnings, result.Warnings...)

	if len(result.Drifted) > 0 {
		phase = v1alpha1.ComposedBundleDrifted
		allWarnings = append(allWarnings, fmt.Sprintf("drifted items: %s", strings.Join(result.Drifted, ", ")))
	}
	if len(result.Missing) > 0 {
		allErrors = append(allErrors, fmt.Sprintf("missing items: %s", strings.Join(result.Missing, ", ")))
	}
	// Content with an error can lack an item, so a drift must not make it usable.
	if len(allErrors) > 0 {
		phase = v1alpha1.ComposedBundleInvalid
	}

	// Store materialized content in a ConfigMap owned by the ComposedBundle.
	contentName := cb.Name + "-content"
	if phase == v1alpha1.ComposedBundleReady || phase == v1alpha1.ComposedBundleDrifted {
		if result.Materialized != nil {
			// Enforce size limit (~1MB for ConfigMap data).
			contentData := map[string]string{
				"jenkins.yaml":                     result.Materialized.JenkinsYAML,
				"plugins.yaml":                     result.Materialized.PluginsYAML,
				"items.yaml":                       result.Materialized.ItemsYAML,
				"rbac.yaml":                        result.Materialized.RbacYAML,
				"variables.yaml":                   bundle.FormatVariables(result.Materialized.Variables),
				"pipeline-templates.yaml":          result.Materialized.PipelineTemplatesYAML,
				bundle.DroppedItemKeysConfigMapKey: bundle.MarshalDroppedItemKeys(result.Materialized.DroppedItemKeys),
			}
			if total, key, n := composedContentSize(contentData); total > maxComposedContentBytes {
				msg := fmt.Sprintf("content too large: composed content is %d bytes, above the limit of %d bytes; "+
					"the largest key %s is %d bytes; one NATS message of at most 1 MiB carries the desired state to Jenkins",
					total, maxComposedContentBytes, key, n)
				status := r.buildStatus(cb, v1alpha1.ComposedBundleInvalid, len(cb.Spec.Inputs), "",
					previousContentRef, observedRevisions,
					[]string{msg},
					nil, inputSummary)
				r.applyStatusAndGrant(ctx, cb, status)
				return
			}
			// The limit bounds the content of the user. The desired state does
			// not carry these keys, so they do not count.
			contentData[bundle.ResolvedHashConfigMapKey] = result.ResolvedHash
			contentData[bundle.ComposerRevisionConfigMapKey] = bundle.ComposerRevision

			if err := r.client.CreateOrUpdateConfigMap(ctx, contentName, cb.Namespace, contentData, composedBundleOwnerRef(cb)); err != nil {
				composeFault(fmt.Sprintf("write content: %v", err))
				return
			}
		}
	}

	// contentRef: only set when we successfully wrote a ConfigMap (Ready/Drifted)
	// or when retaining last-good content from a previously-Ready bundle.
	contentRef := ""
	if phase == v1alpha1.ComposedBundleReady || phase == v1alpha1.ComposedBundleDrifted {
		contentRef = contentName
	} else if phase == v1alpha1.ComposedBundleInvalid && previousPhase == v1alpha1.ComposedBundleReady {
		contentRef = previousContentRef // keep last-good
	}

	// The status hash names the content that the bundle keeps, not a refused one.
	resolvedHash := result.ResolvedHash
	if resolvedHash == "" || phase == v1alpha1.ComposedBundleInvalid {
		resolvedHash = cb.Status.ResolvedHash
	}
	status := r.buildStatus(cb, phase, len(cb.Spec.Inputs), resolvedHash, contentRef,
		observedRevisions, allErrors, allWarnings, inputSummary)
	r.applyStatusAndGrant(ctx, cb, status)
}

// hasNewGitInputs returns true if there are git inputs whose revision hasn't
// been observed yet (first-time materialization).
func (r *CatalogReconciler) hasNewGitInputs(cb *v1alpha1.ComposedBundle, observed map[string]string) bool {
	for i, input := range cb.Spec.Inputs {
		if input.GitSource == nil {
			continue
		}
		inputKey := fmt.Sprintf("%d", i)
		if _, ok := observed[inputKey]; !ok {
			return true
		}
	}
	return false
}

// hasNewOCIInputs returns true if there are OCI inputs whose digest hasn't
// been observed yet (first-time materialization).
func (r *CatalogReconciler) hasNewOCIInputs(cb *v1alpha1.ComposedBundle, observed map[string]string) bool {
	for i, input := range cb.Spec.Inputs {
		if input.OCISource == nil {
			continue
		}
		inputKey := fmt.Sprintf("%d", i)
		if _, ok := observed[inputKey]; !ok {
			return true
		}
	}
	return false
}

// isComposedBundleSyncDue checks whether the ComposedBundle needs a full
// re-materialization pass. The ls-remote drift loop always runs regardless;
// this only gates the expensive clone+merge+write cycle.
func (r *CatalogReconciler) isComposedBundleSyncDue(cb *v1alpha1.ComposedBundle) bool {
	if cb.Status.ContentRef == "" {
		return true
	}
	if cb.Status.Phase != v1alpha1.ComposedBundleReady &&
		cb.Status.Phase != v1alpha1.ComposedBundleDrifted &&
		cb.Status.Phase != v1alpha1.ComposedBundleInvalid {
		return true
	}
	return false
}

// buildStatus constructs a ComposedBundleStatus with the given fields.
// observedRevisions must hold revisions of the present inputs only.
func (r *CatalogReconciler) buildStatus(cb *v1alpha1.ComposedBundle, phase v1alpha1.ComposedBundlePhase, itemCount int, resolvedHash, contentRef string, observedRevisions map[string]string, errors, warnings []string, inputSummary []v1alpha1.InputSummaryEntry) *v1alpha1.ComposedBundleStatus {
	msg := strings.Join(warnings, "; ")
	if len(errors) > 0 {
		if msg != "" {
			msg = strings.Join(errors, "; ") + "; " + msg
		} else {
			msg = strings.Join(errors, "; ")
		}
	}

	if resolvedHash == "" {
		resolvedHash = cb.Status.ResolvedHash // keep previous if not recalculated
	}

	missing, drifted := inputFindings(cb.Spec.Inputs, observedRevisions)
	return &v1alpha1.ComposedBundleStatus{
		Phase:              phase,
		ItemCount:          itemCount,
		ResolvedHash:       resolvedHash,
		MissingItems:       missing,
		DriftedItems:       drifted,
		ContentRef:         contentRef,
		ObservedRevisions:  observedRevisions,
		Errors:             errors,
		Warnings:           warnings,
		Message:            msg,
		InputSummary:       inputSummary,
		ObservedGeneration: cb.Generation,
	}
}

// passFaultWarningPrefix marks the status warning of a pass that a fault
// stopped.
const passFaultWarningPrefix = "compose pass failed, a later pass tries again: "

// keepAfterFault ends a pass that a failed read or write stopped. The fault is
// no verdict on the bundle, so the status keeps its phase, its content, its
// errors, and what the last complete pass observed. The change that started
// this pass thus stays open for a later one. A warning names the fault.
//
// A bundle with no content has nothing to keep. It reports the fault as Invalid.
func (r *CatalogReconciler) keepAfterFault(ctx context.Context, cb *v1alpha1.ComposedBundle, fault string, inputSummary []v1alpha1.InputSummaryEntry) {
	r.logger.Warn("compose pass failed; a later pass tries again", "name", cb.Name, "namespace", cb.Namespace, "error", fault)
	prev := cb.Status
	if prev.ContentRef == "" {
		observed := prev.ObservedRevisions
		if cb.Generation != prev.ObservedGeneration {
			observed = nil // they can belong to earlier inputs
		}
		r.applyStatusAndGrant(ctx, cb, r.buildStatus(cb, v1alpha1.ComposedBundleInvalid, len(cb.Spec.Inputs), "", "",
			observed, []string{fault}, nil, inputSummary))
		return
	}
	warnings := append(withoutEntry(prev.Warnings, passFaultWarningPrefix), passFaultWarningPrefix+fault)
	status := r.buildStatus(cb, prev.Phase, prev.ItemCount, "", prev.ContentRef,
		prev.ObservedRevisions, prev.Errors, warnings, prev.InputSummary)
	status.ObservedGeneration = prev.ObservedGeneration
	status.MissingItems, status.DriftedItems = prev.MissingItems, prev.DriftedItems
	r.applyStatusAndGrant(ctx, cb, status)
}

// credentialErrorPrefix marks the status error of an input whose Secret is
// absent, malformed, or not allowed for the host.
const credentialErrorPrefix = "input credential: "

// reportCredentialError ends a pass on a wrong credential. Each pass checks the
// credentials before it compares revisions, so the marked error stays until
// the check passes, and the compose then runs.
func (r *CatalogReconciler) reportCredentialError(ctx context.Context, cb *v1alpha1.ComposedBundle, observedRevisions map[string]string, inputSummary []v1alpha1.InputSummaryEntry, msg string) {
	r.applyStatusAndGrant(ctx, cb, r.buildStatus(cb, v1alpha1.ComposedBundleInvalid, len(cb.Spec.Inputs), "", "",
		observedRevisions, []string{credentialErrorPrefix + msg}, nil, inputSummary))
}

// missingBFFServiceAccountOnce keeps the unset-variable warning to one line per
// process. An install with many bundles would otherwise repeat it on every
// tick and hide real errors.
var missingBFFServiceAccountOnce sync.Once

// contentGrantWarningPrefix marks the status warning a failed grant write adds.
const contentGrantWarningPrefix = "content read grant: "

// contentGrantWarning renders the warning for one failed grant write.
func contentGrantWarning(err error) string {
	return contentGrantWarningPrefix + err.Error()
}

// withoutEntry drops every entry that starts with prefix.
//
// A marked warning is derived from the current pass, never accumulated. A
// caller that carries the previous warnings forward must strip the old entry
// first, or a persistent fault grows the list on every tick. Stripping it also
// clears the warning by itself once the fault is gone.
func withoutEntry(entries []string, prefix string) []string {
	var out []string
	for _, e := range entries {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

// hasEntry reports whether an entry starts with prefix.
func hasEntry(entries []string, prefix string) bool {
	return len(withoutEntry(entries, prefix)) != len(entries)
}

// contentReadGrantName returns the name shared by the Role and the RoleBinding
// that let the BFF read one bundle's content ConfigMap.
func contentReadGrantName(cb *v1alpha1.ComposedBundle) string {
	return cb.Name + "-content-reader"
}

// reconcileContentReadGrant writes the Role and RoleBinding that let the BFF
// read this bundle's content ConfigMap, and nothing else.
//
// contentRef is the name that stays live after this tick's status patch. An
// empty name means the bundle exposes no content, so the grant is not written.
func (r *CatalogReconciler) reconcileContentReadGrant(ctx context.Context, cb *v1alpha1.ComposedBundle, contentRef string) error {
	if contentRef == "" {
		return nil
	}
	if r.bffServiceAccount == "" {
		missingBFFServiceAccountOnce.Do(func() {
			r.logger.Warn("VARROA_BFF_SERVICE_ACCOUNT is not set, so no composed bundle gets a content read grant")
		})
		return nil
	}
	return r.client.CreateOrUpdateContentReadGrant(ctx, ContentReadGrant{
		Name:             contentReadGrantName(cb),
		Namespace:        cb.Namespace,
		ConfigMapName:    contentRef,
		SubjectName:      r.bffServiceAccount,
		SubjectNamespace: r.operatorNamespace,
		Owner:            composedBundleOwnerRef(cb),
	})
}

// applyStatusAndGrant reconciles the content read grant, then patches the
// status. The grant names the contentRef this tick's patch makes live.
//
// A JSON merge patch that carries no contentRef leaves the persisted value in
// place, so an empty status.ContentRef falls back to the value already on the
// object. A grant failure becomes a warning on the same patch: the bundle's
// content is still correct, so the phase and status.Errors stay untouched.
func (r *CatalogReconciler) applyStatusAndGrant(ctx context.Context, cb *v1alpha1.ComposedBundle, status *v1alpha1.ComposedBundleStatus) {
	effective := status.ContentRef
	if effective == "" {
		effective = cb.Status.ContentRef
	}
	// Strip first, so the entry below is the only grant warning this status
	// carries even if a caller passed the previous warnings forward.
	status.Warnings = withoutEntry(status.Warnings, contentGrantWarningPrefix)
	if err := r.reconcileContentReadGrant(ctx, cb, effective); err != nil {
		r.logger.Warn("failed to write content read grant", "name", cb.Name, "namespace", cb.Namespace, "error", err)
		status.Warnings = append(status.Warnings, contentGrantWarning(err))
	}
	r.patchStatus(ctx, cb, status)
}

// patchStatus patches the ComposedBundle status.
func (r *CatalogReconciler) patchStatus(ctx context.Context, cb *v1alpha1.ComposedBundle, status *v1alpha1.ComposedBundleStatus) {
	patch, err := composedBundleStatusPatch(cb, status)
	if err == nil {
		err = crdstore.PatchStatus[v1alpha1.ComposedBundle](ctx, r.store, cb.Name, cb.Namespace, patch)
	}
	if err != nil {
		r.logger.Warn("failed to patch composed bundle status", "name", cb.Name, "namespace", cb.Namespace, "error", err)
	}
}

// composedBundleStatusPatch returns the merge patch that stores status over the
// status of cb. A merge patch keeps each key that it omits, so the empty fields and
// the revisions that status no longer holds need an explicit null. The controller
// reconciler patches the conditions of the same status alone, so these nulls must
// not be in the clear list of crdstore, which applies to each status patch.
func composedBundleStatusPatch(cb *v1alpha1.ComposedBundle, status *v1alpha1.ComposedBundleStatus) (map[string]any, error) {
	patch, err := runtime.DefaultUnstructuredConverter.ToUnstructured(status)
	if err != nil {
		return nil, fmt.Errorf("convert composed bundle status: %w", err)
	}
	for _, key := range []string{"itemCount", "inputSummary", "missingItems", "driftedItems", "errors", "warnings", "message"} {
		if _, sent := patch[key]; !sent {
			patch[key] = nil
		}
	}
	revisions, _ := patch["observedRevisions"].(map[string]any)
	for key := range cb.Status.ObservedRevisions {
		if _, kept := status.ObservedRevisions[key]; kept {
			continue
		}
		if revisions == nil {
			revisions = map[string]any{}
			patch["observedRevisions"] = revisions
		}
		revisions[key] = nil
	}
	return patch, nil
}

// syncCause returns the reason for a sync now, or "" when no sync is due. The
// first true rule wins: a webhook request, another request, a changed spec, the poll.
func syncCause(src *v1alpha1.CatalogSource, now time.Time) v1alpha1.CatalogSyncTrigger {
	if syncRequestPending(src) {
		if src.Annotations[webhookSyncRequestedAtAnno] == src.Annotations[syncRequestedAtAnno] {
			return v1alpha1.CatalogSyncTriggerWebhook
		}
		return v1alpha1.CatalogSyncTriggerRequest
	}
	if src.Generation != src.Status.ObservedGeneration {
		return v1alpha1.CatalogSyncTriggerSpec
	}
	interval := src.Spec.SyncIntervalSeconds
	if interval <= 0 {
		interval = defaultSyncIntervalSec
	}
	if interval < minSyncIntervalSec {
		interval = minSyncIntervalSec
	}
	if src.Status.LastSyncTime == nil || src.Status.ObservedRevision == "" ||
		now.Sub(src.Status.LastSyncTime.Time) >= time.Duration(interval)*time.Second {
		return v1alpha1.CatalogSyncTriggerPoll
	}
	return ""
}

// syncRequestPending reports a request that no successful sync has read. It
// compares the values as text, so any new value is a request.
func syncRequestPending(src *v1alpha1.CatalogSource) bool {
	v := src.Annotations[syncRequestedAtAnno]
	return v != "" && v != src.Status.LastHandledSyncRequest
}

// recordHandled records what a successful sync read. An empty annotation keeps
// the old handled value.
func recordHandled(src *v1alpha1.CatalogSource) {
	if v := src.Annotations[syncRequestedAtAnno]; v != "" {
		src.Status.LastHandledSyncRequest = v
	}
	src.Status.ObservedGeneration = src.Generation
}

// setError patches the CatalogSource status to CatalogSyncError with the given
// message and logs the error.
func (r *CatalogReconciler) setError(ctx context.Context, src *v1alpha1.CatalogSource, msg string) {
	r.logger.Error("catalog sync error", "source", src.Name, "namespace", src.Namespace, "error", msg)
	src.Status.Phase = v1alpha1.CatalogSyncError
	src.Status.Message = msg
	if err := r.patchSourceStatus(ctx, src); err != nil {
		r.logger.Error("failed to patch catalog source status to error",
			"source", src.Name, "namespace", src.Namespace, "error", err)
	}
}

// storeItemLookup adapts crdstore.Backend to bundle.ItemLookup.
type storeItemLookup struct {
	store crdstore.Backend
}

func (s storeItemLookup) GetCatalogItemCRD(ctx context.Context, name, namespace string) (*v1alpha1.CatalogItem, error) {
	return crdstore.Get[v1alpha1.CatalogItem](ctx, s.store, name, namespace)
}

// deterministicName builds a predictable name for a CatalogItem from the
// CatalogSource name and the file path within the catalog repository.
func deterministicName(sourceName, path string) string {
	slug := strings.ReplaceAll(path, "/", "-")
	slug = strings.ReplaceAll(slug, "_", "-")
	slug = strings.ReplaceAll(slug, ".yaml", "")
	slug = strings.ReplaceAll(slug, ".yml", "")
	return sourceName + "-" + slug
}

// convertVariables converts []bundle.CatalogVarDecl to []v1alpha1.CatalogVariable.
func convertVariables(decls []bundle.CatalogVarDecl) []v1alpha1.CatalogVariable {
	vars := make([]v1alpha1.CatalogVariable, len(decls))
	for i, d := range decls {
		vars[i] = v1alpha1.CatalogVariable{
			Name:          d.Name,
			Default:       d.Default,
			Description:   d.Description,
			Required:      d.Required,
			Type:          d.Type,
			AllowedValues: d.AllowedValues,
		}
	}
	return vars
}

// composedBundleOwnerRef returns an OwnerReference pointing to the
// ComposedBundle so that its materialized content ConfigMap is
// garbage-collected when the bundle is deleted.
func composedBundleOwnerRef(cb *v1alpha1.ComposedBundle) metav1.OwnerReference {
	controller := true
	apiVersion := cb.APIVersion
	kind := cb.Kind
	// Defensive fallback: if the object was constructed without TypeMeta (e.g.
	// in tests), use the known GVK constants so GC still works.
	if apiVersion == "" {
		apiVersion = v1alpha1.SchemeGroupVersion.String()
	}
	if kind == "" {
		kind = "ComposedBundle"
	}
	return metav1.OwnerReference{
		APIVersion:         apiVersion,
		Kind:               kind,
		Name:               cb.Name,
		UID:                cb.UID,
		BlockOwnerDeletion: &controller,
		Controller:         &controller,
	}
}

// ownerRef returns an OwnerReference pointing to the CatalogSource so that
// CatalogItems are garbage-collected when the source is deleted.
func ownerRef(src *v1alpha1.CatalogSource) metav1.OwnerReference {
	controller := true
	apiVersion := src.APIVersion
	kind := src.Kind
	// Defensive fallback: if the object was constructed without TypeMeta (e.g.
	// in tests), use the known GVK constants so GC still works.
	if apiVersion == "" {
		apiVersion = v1alpha1.SchemeGroupVersion.String()
	}
	if kind == "" {
		kind = "CatalogSource"
	}
	return metav1.OwnerReference{
		APIVersion:         apiVersion,
		Kind:               kind,
		Name:               src.Name,
		UID:                src.UID,
		BlockOwnerDeletion: &controller,
		Controller:         &controller,
	}
}
