package recordstore

import "time"

// ClaimRequest is the request body of a varroa.ledger.claim call.
// CellInstance is the Jenkins pod UID of the calling cell. C2 owns the
// matching proto field and uses the same JSON names. Origin is the
// plugin's origin of the queue item, as the mite received it.
type ClaimRequest struct {
	IntentKey              string    `json:"intent_key"`
	Origin                 string    `json:"origin"`
	RunID                  string    `json:"run_id"`
	Cluster                string    `json:"cluster"`
	Namespace              string    `json:"namespace"`
	Cell                   string    `json:"cell"`
	CellInstance           string    `json:"cell_instance"`
	Tenant                 string    `json:"tenant"`
	JobPath                string    `json:"job_path"`
	Branch                 string    `json:"branch"`
	Actor                  string    `json:"actor"`
	Cause                  string    `json:"cause"`
	ParamsDigest           string    `json:"params_digest"`
	PlacementGeneration    int64     `json:"placement_generation"`
	JenkinsNextBuildNumber int64     `json:"jenkins_next_build_number"`
	RequestedAt            time.Time `json:"requested_at"`
	// NumberConflict names a granted number the cell could not apply,
	// because its own counter already passed it. Zero names none.
	NumberConflict int64 `json:"number_conflict,omitempty"`
	// StartMark asks the ledger to record that the owner of the grant can
	// now start the build. The request names a granted intent and asks
	// for no grant. Ledger.MarkStart states the answers.
	StartMark bool `json:"start_mark,omitempty"`
	// ScriptReplaced says that a person replayed the run in the Jenkins
	// page, or restarted it there from a stage. The ledger finds a replay or a restart that Varroa starts by its
	// intent key.
	ScriptReplaced bool `json:"script_replaced,omitempty"`
}

// ClaimResponse is the reply body of a varroa.ledger.claim call. Error and
// Code carry a server failure, following the bus.WakeResponse precedent.
// Decision is empty whenever Error is set.
type ClaimResponse struct {
	Decision    string `json:"decision,omitempty"`
	RunID       string `json:"run_id,omitempty"`
	BuildNumber int64  `json:"build_number,omitempty"`
	ReasonCode  string `json:"reason_code,omitempty"`
	Message     string `json:"message,omitempty"`
	// HomeSlot names the job's home slot on a NOT_HOME veto alone.
	HomeSlot *int32 `json:"home_slot,omitempty"`
	Error    string `json:"error,omitempty"`
	Code     string `json:"code,omitempty"`
}

// Decision values a ClaimResponse carries.
const (
	// DecisionGranted means the caller may schedule the build.
	DecisionGranted = "granted"
	// DecisionDuplicate means a different run already holds the key.
	DecisionDuplicate = "duplicate"
	// DecisionVetoed means a policy refused the claim.
	DecisionVetoed = "vetoed"
)

// ClaimOriginVarroaIntent is the claim origin of a queue item that a
// Varroa path dispatched: the API trigger, a retry, a replay, or a
// trigger_run ledger action. Only such a run can hold a runs row that
// waits for its claim.
const ClaimOriginVarroaIntent = "VARROA_INTENT"

// Reason codes a ClaimResponse carries in ReasonCode. No code emits
// THROTTLED yet.
const (
	ReasonInvalidKey  = "INVALID_KEY"
	ReasonFenced      = "FENCED"
	ReasonNotReady    = "NOT_READY"
	ReasonCrossTenant = "CROSS_TENANT"
	ReasonThrottled   = "THROTTLED"
	// ReasonNotHome refuses a claim from a standby, or from an active
	// slot that is not the job's home slot. It carries the same retry
	// class as FENCED: it is permanent, because a non-home cell never
	// becomes the home by waiting.
	ReasonNotHome = "NOT_HOME"
	// ReasonCapped holds a claim that a tenant or cell concurrency cap
	// blocks. It is retryable: the plugin retries at a fixed interval and
	// never gives up on it. The record store writes a wait row for the run.
	ReasonCapped = "CAPPED"
)

// ReasonCodes lists every reason code a Fence or the ledger may answer
// with.
var ReasonCodes = []string{
	ReasonInvalidKey,
	ReasonFenced,
	ReasonNotReady,
	ReasonCrossTenant,
	ReasonThrottled,
	ReasonNotHome,
	ReasonCapped,
}

// markableVeto reports whether a veto with this reason code is permanent
// for the run record. The set mirrors the plugin's VETOED_OTHER branch:
// the plugin cancels the queue item on every veto except NOT_READY,
// CAPPED, and NOT_HOME, so no later event moves the run. NOT_READY and
// CAPPED retry, and NOT_HOME forwards the item to the home slot. A replay or a restart is
// the exception to NOT_HOME; markableVetoFor covers it. Change this set
// and that plugin branch together.
func markableVeto(code string) bool {
	switch code {
	case ReasonFenced, ReasonCrossTenant, ReasonInvalidKey, ReasonThrottled:
		return true
	default:
		return false
	}
}

// markableVetoFor extends markableVeto with the key it answers. A replay
// or a restart item never forwards, so the plugin cancels it on NOT_HOME
// too, and no later event moves the run. The key decides the exception.
// An unparseable key marks nothing.
func markableVetoFor(code, intentKey string) bool {
	if markableVeto(code) {
		return true
	}
	if code != ReasonNotHome {
		return false
	}
	scheme, err := ParseIntentKey(intentKey)
	if err != nil {
		return false
	}
	return scheme == IntentSchemeReplay || scheme == IntentSchemeRestart
}

// Failure codes a ClaimResponse carries in Code, following the
// bus.WakeResponse precedent.
const (
	// CodeUnavailable means Postgres, or a Fence dependency, did not
	// answer.
	CodeUnavailable = "UNAVAILABLE"
	// CodeInternal means a server fault other than an unreachable
	// dependency.
	CodeInternal = "INTERNAL"
	// CodeNotFound means the request names a record the recorder does
	// not hold: an unknown run identifier or an artifact path the run
	// did not record. Only the cross-tenant responder answers it.
	CodeNotFound = "NOT_FOUND"
)
