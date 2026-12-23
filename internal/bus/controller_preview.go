package bus

import "encoding/json"

// The baselines of a controllers.preview request. The live baseline compares
// the result with the live objects. The base baseline compares it with the
// build that has no podOverrides and no resourceOverlay.
const (
	PreviewBaselineLive = "live"
	PreviewBaselineBase = "base"
)

// The states of one object in a controllers.preview reply.
const (
	// PreviewStateLive: Before is the live object.
	PreviewStateLive = "live"
	// PreviewStateBase: Before is the base build. The request asked for it, or
	// the object does not exist yet.
	PreviewStateBase = "base"
	// PreviewStateUnreadable: the read of the live object failed. Before is the
	// base build, and Message says so.
	PreviewStateUnreadable = "unreadable"
	// PreviewStateNotBuilt: the operator writes no such object for this
	// controller, or the build fails. Before and After are empty, and Message
	// holds the reason.
	PreviewStateNotBuilt = "notBuilt"
)

// The object keys of a controllers.preview reply.
const (
	PreviewStatefulSet = "statefulSet"
	PreviewService     = "service"
	PreviewIngress     = "ingress"
)

// ControllersPreviewRequest is the payload for operator.<cluster>.controllers.preview.
// UID is the UID of the Controller that the caller read and authorized. An
// empty UID means that the Controller does not exist, and the operator then
// reads no live object. Draft is a v1alpha1.ControllerSpec. The operator reads
// only its podOverrides, probes, and resourceOverlay.
type ControllersPreviewRequest struct {
	Namespace string          `json:"namespace"`
	Name      string          `json:"name"`
	UID       string          `json:"uid,omitempty"`
	Baseline  string          `json:"baseline"`
	Draft     json.RawMessage `json:"draft"`
}

// ControllersPreviewResponse is the reply for operator.<cluster>.controllers.preview.
// Resources holds one entry for each object. It has no ingress entry when the
// operator writes no Ingress and the draft overlays none. Code and Error are
// set on a failed preview.
type ControllersPreviewResponse struct {
	Resources map[string]PreviewedResource `json:"resources,omitempty"`
	Error     string                       `json:"error,omitempty"`
	Code      string                       `json:"code,omitempty"`
}

// PreviewedResource is one object before and after the draft, as YAML without
// the fields that the API server owns.
type PreviewedResource struct {
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
	Before  string `json:"before,omitempty"`
	After   string `json:"after,omitempty"`
}
