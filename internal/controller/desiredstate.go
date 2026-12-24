package controller

import (
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/controller/cells"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// pluginRollDecision is the outcome of the gated plugins-checksum evaluation
// (design §3): whether the desired plugin set rolls onto the StatefulSet this
// tick, and which status bookkeeping the handler must apply.
type pluginRollDecision struct {
	// Bump means the StatefulSet is stamped with the desired checksum.
	Bump bool
	// STSChecksum is the checksum to stamp on the StatefulSet: the desired
	// one when bumping, otherwise the currently-applied one.
	STSChecksum string
	// ClearApproved means Status.ApprovedPluginRollChecksum must be reset —
	// either it went stale (approval for a different checksum) or it was
	// consumed by this bump.
	ClearApproved bool
	// RaisePending means the roll is deferred: PendingPluginRoll bookkeeping
	// and PluginRollPending=True must be applied.
	RaisePending bool
	// ResolvePending means desired == applied: PendingPluginRoll clears and
	// PluginRollPending=False. RaisePending and ResolvePending are mutually
	// exclusive; both false leaves pending state untouched (e.g. a
	// force-reprovision bump onto a different checksum).
	ResolvePending bool
}

// ucGateOutcome is what the update-center gate decided for this tick.
type ucGateOutcome int

const (
	// ucGateClear — UC is Ready or not configured at all: any stale
	// UpdateCenterFallback/WaitingForUpdateCenter conditions clear.
	ucGateClear ucGateOutcome = iota
	// ucGateNoop — UC is configured but unusable, yet explicit
	// ProvisioningDefaults override both URL tiers, so nothing fell through
	// to the UC: conditions stay untouched (§5.2).
	ucGateNoop
	// ucGateFallbackOnline — a URL fell through to an unusable UC and
	// pull-through is enabled: provisioning continues with the fallback
	// condition raised.
	ucGateFallbackOnline
	// ucGateBlockAirgap — a URL fell through to an unusable UC in air-gap
	// mode: provisioning blocks.
	ucGateBlockAirgap
)

// ucGateResult carries the resolved plugin update-center URLs (3-tier
// precedence: explicit defaults > in-cluster UC > upstream) and the gate
// outcome.
type ucGateResult struct {
	URL, DownloadURL string
	// PluginInfoURL is JENKINS_PLUGIN_INFO. The tool reads it for every exact pin.
	PluginInfoURL string
	Outcome       ucGateOutcome
	// DownloadURLExplicit is true when DownloadURL comes from
	// ProvisioningDefaults. Plugin downloads then never touch the in-cluster
	// update center, so the clear outcome must not claim
	// UpdateCenterFallback=False for it: the download-URL check and the
	// plugins-init report own that condition.
	DownloadURLExplicit bool
}

// resolveUpdateCenterGate resolves the plugin update-center URLs and decides
// the §5.2 fallback semantics. Pure: uc is nil when the UpdateCenter CR is
// absent; ucBaseURL is empty when the in-cluster UC component is disabled.
func resolveUpdateCenterGate(defaults *v1alpha1.ProvisioningDefaults, uc *v1alpha1.UpdateCenter, ucBaseURL string) ucGateResult {
	url, downloadURL, infoURL := resolvePluginUpdateCenterURLs(defaults, uc, ucBaseURL)
	res := ucGateResult{URL: url, DownloadURL: downloadURL, PluginInfoURL: infoURL, Outcome: ucGateClear}
	res.DownloadURLExplicit = defaults != nil && defaults.Spec.PluginUpdateCenterDownloadURL != ""

	ucReady := uc != nil && ucConditionTrue(uc.Status.Conditions, "Ready") && ucBaseURL != ""
	if ucBaseURL == "" || ucReady {
		return res
	}
	// UC configured but not usable — only act when a field actually fell
	// through to the (empty) UC tier.
	urlNeedsUC := defaults == nil || defaults.Spec.PluginUpdateCenterURL == ""
	dlNeedsUC := defaults == nil || defaults.Spec.PluginUpdateCenterDownloadURL == ""
	infoNeedsUC := defaults == nil || defaults.Spec.PluginInfoURL == ""
	if !urlNeedsUC && !dlNeedsUC && !infoNeedsUC {
		res.Outcome = ucGateNoop
		return res
	}
	if uc != nil && uc.Spec.PullThrough.Enabled {
		res.Outcome = ucGateFallbackOnline
	} else {
		res.Outcome = ucGateBlockAirgap
	}
	return res
}

// ucBlockAirgapMessage builds the WaitingForUpdateCenter condition message
// for the ucGateBlockAirgap outcome. uc is nil when the UpdateCenter CR is
// absent. When uc is present, its top-level "Ready" condition Reason
// distinguishes a genuine servability shortfall (remediable by seeding,
// enabling pull-through, or an explicit ProvisioningDefaults override) from
// every other not-Ready cause (remediable only by restoring the UpdateCenter
// CR itself to Ready) — this only picks the wording, it never changes
// whether the gate blocks.
func ucBlockAirgapMessage(uc *v1alpha1.UpdateCenter) string {
	const base = "update center is required in air-gap mode but not Ready; blocking provisioning."
	if uc == nil {
		return base + " The UpdateCenter resource (varroa-update-center) was not found. Create it and let it reach Ready before provisioning."
	}
	if ready := conditionPtr(uc.Status.Conditions, condTypeReady); ready != nil && ready.Reason == reasonPluginsUnservable {
		return fmt.Sprintf(
			"%s The update center cannot serve %d declared plugin(s). Seed the missing plugins (spec.seed.refs or `varroactl export`/`import`), enable spec.pullThrough with working egress, or set explicit pluginUpdateCenterURL, pluginUpdateCenterDownloadURL, and pluginInfoURL in ProvisioningDefaults to bypass the in-cluster update center.",
			base, uc.Status.UnservableCount,
		)
	}
	return base + " Inspect the UpdateCenter resource (varroa-update-center) and restore it to Ready."
}

// computePluginRollGate decides whether the desired plugins checksum rolls
// onto the StatefulSet. Pure: callers pass the raw applied checksum (from the
// live StatefulSet), the approval recorded on status, the effective
// reconciliation mode, and whether the force-reprovision annotation is set.
func computePluginRollGate(desired, applied, approved string, mode v1alpha1.ReconciliationMode, forceReprovision bool) pluginRollDecision {
	var d pluginRollDecision

	// ForceReprovision bypasses the gate (first-case match below).
	if forceReprovision {
		applied = ""
	}

	// Clear stale approval — if the desired set changed, the old approval is
	// no longer valid for a different checksum.
	if approved != "" && approved != desired {
		d.ClearApproved = true
		approved = ""
	}

	switch {
	case applied == "":
		d.Bump = true
	case desired == applied:
		d.Bump = true
	case desired == approved:
		d.Bump = true
	case mode == v1alpha1.ReconciliationModeAutomatic:
		d.Bump = true
	}
	if d.Bump && desired == approved && approved != "" {
		// Approval consumed by this bump.
		d.ClearApproved = true
	}

	d.STSChecksum = applied
	if d.Bump {
		d.STSChecksum = desired
	}

	if !d.Bump && desired != applied {
		d.RaisePending = true
	} else if desired == applied {
		d.ResolvePending = true
	}
	return d
}

// stsBuildInputs carries the handler-computed names and gate results the
// desired-state builder stamps onto the StatefulSet.
type stsBuildInputs struct {
	Name             string
	BootstrapSecret  string
	InitConfigMap    string
	CascConfigMap    string
	CascContentHash  string
	PluginsConfigMap string
	PluginsChecksum  string
	Policy           v1alpha1.ReconciliationPolicy
	// ArtifactSecretName is the projected per-cell artifact Secret
	// ("<controller>-artifacts"), or "" when resolveArtifactSecret found no
	// source Secret. CreateStatefulSet mounts it only when non-empty.
	ArtifactSecretName string
	// ArtifactSecretHash is a content hash of ArtifactSecretName's data,
	// stamped as a pod-template annotation so a rotation changes the
	// desired-state hash even though the fragment's ${readFile:...}
	// reference never changes.
	ArtifactSecretHash string
	// ArtifactSharedCredentials is true in STS mode when ArtifactSecretName
	// is set. The builder then adds the shared credentials file property.
	ArtifactSharedCredentials bool
	// CellSecretsName is the pool confidential store
	// ("varroa-cell-secrets-<pool>"), or "" when the controller is not a
	// pool cell. CreateStatefulSet mounts it only when non-empty.
	CellSecretsName string
}

// buildStatefulSetSpec derives the desired StatefulSet from the CR and its
// fallback tiers (cr → class → defaults). It performs NO I/O: cr, class,
// defaults, and profile are read-only inputs, and the Reconciler fields
// consulted are static config (Resolver getters, endpoints, cluster name,
// key material). Precedence rules are table-tested in desiredstate_test.go.
func (r *Reconciler) buildStatefulSetSpec(cr *v1alpha1.Controller, class *v1alpha1.ControllerClass, defaults *v1alpha1.ProvisioningDefaults, profile *v1alpha1.JenkinsVersionProfile, in stsBuildInputs) StatefulSetSpec {
	jenkinsImage := jenkinsImageForVersion(cr.Spec.Version, profile)
	miteImage := r.effectiveDesiredMiteImage(cr)
	miteImagePullPolicy := r.effectiveDesiredMiteImagePullPolicy(cr)
	miteResources := r.effectiveDesiredResources(cr, overlay.MiteContainerName)
	jenkinsResources := r.effectiveDesiredResources(cr, overlay.JenkinsContainerName)

	// Determine the source of each container's resources for the annotation stamp.
	resourcesSource := map[string]string{
		overlay.JenkinsContainerName: "none",
		overlay.MiteContainerName:    "none",
	}
	if jenkinsResources != nil {
		resourcesSource[overlay.JenkinsContainerName] = "spec"
	}
	if miteResources != nil {
		resourcesSource[overlay.MiteContainerName] = "spec"
	}
	// Class fallback: cr.Spec.Resources → class.Spec.Resources → nil (no request).
	if jenkinsResources == nil && class != nil && class.Spec.Resources != nil {
		jenkinsResources = class.Spec.Resources
		resourcesSource[overlay.JenkinsContainerName] = "class"
	}

	storageSize := "20Gi"
	storageClass := ""
	var imagePullSecrets []string
	if cr.Spec.Persistence != nil {
		if cr.Spec.Persistence.Size != "" {
			storageSize = cr.Spec.Persistence.Size
		}
		if cr.Spec.Persistence.StorageClass != "" {
			storageClass = cr.Spec.Persistence.StorageClass
		}
	}
	// Class fallback for persistence (whole-struct override: if cr.Spec.Persistence
	// is non-nil, class is not consulted at all; otherwise class supplies defaults).
	if cr.Spec.Persistence == nil && class != nil && class.Spec.Persistence != nil {
		if storageSize == "20Gi" && class.Spec.Persistence.Size != "" {
			storageSize = class.Spec.Persistence.Size
		}
		if storageClass == "" && class.Spec.Persistence.StorageClass != "" {
			storageClass = class.Spec.Persistence.StorageClass
		}
	}
	if defaults != nil && storageClass == "" && defaults.Spec.StorageClass != "" {
		storageClass = defaults.Spec.StorageClass
	}
	// Image pull secrets: class entries first, then ProvisioningDefaults, deduplicated by name.
	if class != nil {
		imagePullSecrets = class.Spec.ImagePullSecrets
	}
	if defaults != nil {
		seen := make(map[string]bool, len(imagePullSecrets)+len(defaults.Spec.ImagePullSecrets))
		for _, s := range imagePullSecrets {
			seen[s] = true
		}
		for _, s := range defaults.Spec.ImagePullSecrets {
			if !seen[s] {
				imagePullSecrets = append(imagePullSecrets, s)
				seen[s] = true
			}
		}
	}

	// Compute path prefix for path-mode routing (also fed to the StatefulSet).
	pathPrefix := ""
	if cr.Spec.IngressSpec != nil && cr.Spec.IngressSpec.RoutingMode() == v1alpha1.RoutingModePath {
		pathPrefix = v1alpha1.PathPrefix(cr.Namespace, cr.Name)
	}

	// Map power state and hibernation to StatefulSet replicas.
	replicas := int32(1)
	if cr.Spec.PowerState == "Stopped" || cr.Status.Hibernated {
		replicas = 0
	}

	// Probes fallback: cr.Spec.Probes → class.Spec.Probes → nil (operator defaults).
	probes := cr.Spec.Probes
	if probes == nil && class != nil && class.Spec.Probes != nil {
		probes = class.Spec.Probes
	}

	return StatefulSetSpec{
		Name:                      in.Name,
		Namespace:                 cr.Namespace,
		ControllerName:            cr.Name,
		JenkinsImage:              jenkinsImage,
		MiteImage:                 miteImage,
		BootstrapSecret:           in.BootstrapSecret,
		InitConfigMap:             in.InitConfigMap,
		CascConfigMap:             in.CascConfigMap,
		CascContentHash:           in.CascContentHash,
		PluginsConfigMap:          in.PluginsConfigMap,
		PluginsChecksum:           in.PluginsChecksum,
		TerminationGracePeriodSec: int64(in.Policy.DrainTimeoutSeconds) + restartHeadroomSec,
		DrainTimeoutSec:           int64(in.Policy.DrainTimeoutSeconds),
		StorageSize:               storageSize,
		StorageClass:              storageClass,
		Resources:                 jenkinsResources,
		VarroaEndpoint:            r.varroaEndpoint,
		ImagePullSecrets:          imagePullSecrets,
		ServiceAccountName:        in.Name + "-agent",
		OIDCIssuer:                r.Resolver.OIDCIssuer(),
		LocalIssuer:               r.Resolver.LocalIssuer(),
		VarroaLoginURL:            r.Resolver.LoginURL(r.varroaRedirectURL),
		OIDCUserClaim:             r.Resolver.OIDCUserClaim(),
		OIDCGroupClaim:            r.Resolver.OIDCGroupClaim(),
		MitePubKeyPEM:             r.mitePubKeyPEM(),
		MitePubKeyKID:             r.mitePubKeyKID(),
		MiteImagePullPolicy:       miteImagePullPolicy,
		MiteResources:             miteResources,
		ApikeyVerifyURL:           r.apikeyVerifyURL(),
		CAPEM:                     r.caPEM,
		PathPrefix:                pathPrefix,
		VarroaBaseURL:             varroaBaseURL(r.varroaRedirectURL),
		ClusterName:               r.clusterName,
		Replicas:                  &replicas,
		HibernationIgnoreRegex:    hibernationIgnoreRegex(cr.Spec.Hibernation),
		PodOverrides:              mergeClassPodDefaults(class, cr.Spec.PodOverrides),
		Probes:                    probes,
		ResourceOverlay:           cr.Spec.ResourceOverlay,
		ResourcesSource:           resourcesSource,
		PodSettings:               podSettingsStamp(&cr.Spec),
		ClaimGate:                 r.claimGate,
		ClaimTimeoutMS:            r.claimTimeoutMS,
		MiteTelemetryEnv:          r.miteTelemetryEnv,
		ArtifactSecretName:        in.ArtifactSecretName,
		ArtifactSecretHash:        in.ArtifactSecretHash,
		ArtifactSharedCredentials: in.ArtifactSharedCredentials,
		CellSecretsName:           in.CellSecretsName,
		JenkinsUpstreamOff:        r.jenkinsUpstreamURL == "",
		Cell:                      v1alpha1.IsCell(cr),
		CellPool:                  cellPoolLabel(cr),
		Headless:                  v1alpha1.IsHeadless(cr),
		InClusterEndpoint:         inClusterEndpoint(cr),
	}
}

// cellPoolLabel answers the pool label a cell pod carries: the cell's own
// varroa.dev/cell-pool label, and empty for a controller that is not a cell.
func cellPoolLabel(cr *v1alpha1.Controller) string {
	if !v1alpha1.IsCell(cr) {
		return ""
	}
	return cr.Labels[cells.LabelCellPool]
}

// miteObservation is everything handleConnected reads from the transport
// about one mite, gathered before derivation so the health logic stays pure.
type miteObservation struct {
	TransportConnected bool
	// ReadErr is non-nil when the presence record could not be read.
	ReadErr       error
	Version       string
	LastHeartbeat time.Time
	CertExpiry    time.Time
	// StreamOpen is true when the presence record shows that a gateway
	// holds the mite stream open.
	StreamOpen bool
	// Health is the transport health state ("healthy"/"unhealthy"/"unreachable"/...).
	Health   string
	Snapshot *mitev1.StateSnapshot
}

// presenceMiss names why a pass did not see a live mite.
type presenceMiss string

const (
	presenceMissNone       presenceMiss = ""
	presenceMissMissing    presenceMiss = "missing"
	presenceMissStale      presenceMiss = "stale"
	presenceMissUnreadable presenceMiss = "unreadable"
	// presenceMissSilent is a record that shows an open stream with a
	// stale heartbeat: a gateway holds the stream, and no mite message
	// reaches its handlers.
	presenceMissSilent presenceMiss = "silent"
)

// miteHealthResult is what deriveMiteHealth decided: effective connectivity
// (after the stale-heartbeat override), the MiteStatus fields to persist, an
// optional LiveDrift replacement, and the conditions to apply, in order.
type miteHealthResult struct {
	Connected bool
	// Miss is the cause of a pass without a live mite. It is empty when Connected.
	Miss       presenceMiss
	MiteStatus v1alpha1.MiteStatus
	// LiveDrift is nil when cr.Status.LiveDrift must stay unchanged (no
	// snapshot, or a snapshot with neither drift nor a live config hash).
	LiveDrift  *v1alpha1.LiveDriftStatus
	Conditions []v1alpha1.ControllerCondition
}

// presenceMissCounts reports whether a pass without a live mite counts toward
// streamLossMisses. A failed read is no evidence that the stream is gone, so
// it counts only after lastSeen is older than staleMiteThreshold. faultAt is
// the newest failed presence read of this mite. The gateway can fail to
// write presence during the same fault, so a missing or stale record less
// than staleMiteThreshold after faultAt is a doubtful pass too. It counts
// under the same lastSeen rule as a failed read. A steady fault therefore
// keeps a mite connected for at most staleMiteThreshold after the last
// heartbeat that the operator saw.
func presenceMissCounts(miss presenceMiss, lastSeen *metav1.Time, faultAt, now time.Time) bool {
	lastSeenOld := lastSeen == nil || now.Sub(lastSeen.Time) > staleMiteThreshold
	switch miss {
	case presenceMissNone:
		return false
	case presenceMissUnreadable:
		return lastSeenOld
	default:
		doubtful := !faultAt.IsZero() && now.Sub(faultAt) <= staleMiteThreshold
		return !doubtful || lastSeenOld
	}
}

// presenceMissDetail is the cause text for the MiteConnected message and the
// log. info is the presence record of the pass. A silent miss names the
// state of the gateway read loop from it.
func presenceMissDetail(miss presenceMiss, readErr error, info transport.MiteInfo) string {
	switch miss {
	case presenceMissMissing:
		return "no presence record"
	case presenceMissStale:
		return fmt.Sprintf("heartbeat older than %s", staleMiteThreshold)
	case presenceMissSilent:
		return fmt.Sprintf("stream open on the gateway, heartbeat older than %s", staleMiteThreshold) +
			readLoopDetail(info.ReadLoop, info.ReadLoopSince)
	case presenceMissUnreadable:
		return fmt.Sprintf("presence record unreadable: %v", readErr)
	}
	return ""
}

// readLoopDetail names the state of the gateway read loop of a silent
// stream. An empty state gives an empty text: the gateway did not report
// it yet.
func readLoopDetail(state string, since time.Time) string {
	if state == "" {
		return ""
	}
	at := ""
	if !since.IsZero() {
		at = " since " + since.UTC().Format(time.RFC3339)
	}
	if state == bus.PresenceReadLoopRecv {
		return "; the gateway read loop waits for a mite message" + at
	}
	return fmt.Sprintf("; the gateway read loop is blocked in the %s handler%s", state, at)
}

// deriveMiteHealth turns a transport observation into desired status. Pure:
// prevDrift is the CR's current LiveDrift (DetectedAt preservation) and now
// is the caller's clock.
func deriveMiteHealth(obs miteObservation, prevDrift *v1alpha1.LiveDriftStatus, now metav1.Time) miteHealthResult {
	res := miteHealthResult{Connected: true}

	// A failed read says nothing about the mite. Report it apart from a
	// missing record, so the caller can keep the phase.
	switch {
	case obs.ReadErr != nil:
		res.Connected, res.Miss = false, presenceMissUnreadable
		return res
	case !obs.TransportConnected:
		res.Connected, res.Miss = false, presenceMissMissing
		return res
	// If the last heartbeat is stale, the mite is gone or silent. Use
	// lastHeartbeat from Info (the transport source of truth), not
	// cr.Status.MiteStatus.LastSeen (the persisted CR field which may lag
	// behind after an operator restart).
	case now.Sub(obs.LastHeartbeat) > staleMiteThreshold && obs.StreamOpen:
		res.Connected, res.Miss = false, presenceMissSilent
		return res
	case now.Sub(obs.LastHeartbeat) > staleMiteThreshold:
		res.Connected, res.Miss = false, presenceMissStale
		return res
	}

	res.MiteStatus = v1alpha1.MiteStatus{
		Connected:  true,
		Version:    obs.Version,
		LastSeen:   &metav1.Time{Time: obs.LastHeartbeat},
		CertExpiry: &metav1.Time{Time: obs.CertExpiry},
	}

	if snapshot := obs.Snapshot; snapshot != nil {
		res.MiteStatus.JenkinsVersion = snapshot.JenkinsVersion
		res.MiteStatus.JenkinsHealth = snapshot.JenkinsHealth
		res.MiteStatus.LastHealthCheck = &metav1.Time{Time: obs.LastHeartbeat}

		// ApplyDeferred condition: surface idle-defer state from the snapshot.
		// Independent from RestartDeferred (set/cleared in the result drain).
		if snapshot.ApplyDeferred {
			res.Conditions = append(res.Conditions, v1alpha1.ControllerCondition{
				Type:    v1alpha1.ConditionApplyDeferred,
				Status:  metav1.ConditionTrue,
				Reason:  "BuildsRunning",
				Message: snapshot.DeferReason,
			})
		} else {
			res.Conditions = append(res.Conditions, v1alpha1.ControllerCondition{
				Type:   v1alpha1.ConditionApplyDeferred,
				Status: metav1.ConditionFalse,
				Reason: "ApplyNotDeferred",
			})
		}

		// LiveDrift condition: surface live-drift detection from the snapshot.
		// Detection only — never gates convergence or Ready.
		if snapshot.LiveDrift {
			detectedAt := &now
			if prevDrift != nil && prevDrift.Detected && prevDrift.DetectedAt != nil {
				detectedAt = prevDrift.DetectedAt
			}
			res.LiveDrift = &v1alpha1.LiveDriftStatus{
				Detected:       true,
				LiveConfigHash: snapshot.LiveConfigHash,
				DetectedAt:     detectedAt,
				LastCheckedAt:  &now,
			}
			res.Conditions = append(res.Conditions, v1alpha1.ControllerCondition{
				Type:    v1alpha1.ConditionLiveDrift,
				Status:  metav1.ConditionTrue,
				Reason:  "ExternalMutation",
				Message: "Jenkins config was changed outside Varroa",
			})
		} else if snapshot.LiveConfigHash != "" {
			res.LiveDrift = &v1alpha1.LiveDriftStatus{
				Detected:       false,
				LiveConfigHash: snapshot.LiveConfigHash,
				LastCheckedAt:  &now,
			}
			res.Conditions = append(res.Conditions, v1alpha1.ControllerCondition{
				Type:   v1alpha1.ConditionLiveDrift,
				Status: metav1.ConditionFalse,
				Reason: "InSync",
			})
		}
	}

	// Ready condition based on Jenkins health.
	readyStatus := metav1.ConditionTrue
	readyReason := "JenkinsHealthy"
	if obs.Health == "unhealthy" || obs.Health == "unreachable" {
		readyStatus = metav1.ConditionFalse
		readyReason = "JenkinsUnhealthy"
	}
	res.Conditions = append(res.Conditions, v1alpha1.ControllerCondition{
		Type:    v1alpha1.ConditionReady,
		Status:  readyStatus,
		Reason:  readyReason,
		Message: "jenkins health: " + obs.Health,
	})
	return res
}
