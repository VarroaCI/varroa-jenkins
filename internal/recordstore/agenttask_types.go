package recordstore

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
)

// The reasons that only the three task kinds answer in reason_code. Each one
// is permanent except ReasonNotWaited. The kinds also answer RUN_ENDED,
// NOT_READY, FENCED, and CAPPED. CAPPED is permanent for these kinds, because
// the rows of a run never go while the run lives.
const (
	ReasonFeatureOff         = "FEATURE_OFF"
	ReasonNotCore            = "NOT_CORE"
	ReasonNotOwner           = "NOT_OWNER"
	ReasonNotFound           = "NOT_FOUND"
	ReasonFork               = "FORK"
	ReasonBuildClassUnknown  = "BUILD_CLASS_UNKNOWN"
	ReasonConflict           = "CONFLICT"
	ReasonTaskNotAvailable   = "TASK_NOT_AVAILABLE"
	ReasonFollowUpNotAllowed = "FOLLOW_UP_NOT_ALLOWED"
	ReasonExpired            = "EXPIRED"
	// ReasonInvalidRequest refuses an argument that is outside its limits. The
	// message names the argument.
	ReasonInvalidRequest = "INVALID_REQUEST"
	// ReasonNotWaited answers a cancel of a start that the step does not wait
	// for. It is an answer and no failure.
	ReasonNotWaited = "NOT_WAITED"
)

// The limits of the arguments of a task_start.
const (
	taskMaxInputs = 16
	// taskMaxInputBytes bounds the UTF-8 bytes of all keys and all values. The
	// sum does not depend on the JSON encoder of a sender.
	taskMaxInputBytes = 4 << 10
	taskMaxNameBytes  = 253
	taskMaxStageBytes = 256
)

// taskRequest is what a step asked for. The link row stores it, and a repeated
// start must carry the same one.
type taskRequest struct {
	// Task is the name as the step wrote it, also a qualified one.
	Task   string            `json:"task"`
	Inputs map[string]string `json:"inputs"`
	Wait   bool              `json:"wait"`
}

// taskRefusal builds the refusal of one task call.
func taskRefusal(reason, format string, args ...any) *CrossTenantResponse {
	return &CrossTenantResponse{ReasonCode: reason, Message: fmt.Sprintf(format, args...)}
}

// taskNotAvailable is the one answer for a task of another tenant that the caller
// cannot start. veto is the message of the grant orders, and only the metric gets it.
// The text of the answer is the same for a task with no export, a task that does not
// exist, and a tenant that does not exist.
func taskNotAvailable(veto string) *CrossTenantResponse {
	return &CrossTenantResponse{
		ReasonCode: ReasonTaskNotAvailable, Message: "the task is not available to this build", maskedVeto: veto,
	}
}

// splitTaskName gives the tenant and the name of the task that a build of tenant
// names. A plain name is a task of tenant, and <tenant>/<task> is a task of the named
// tenant. ok is false for a name that no task can have.
func splitTaskName(tenant, task string) (taskTenant, name string, ok bool) {
	taskTenant, name, qualified := strings.Cut(task, "/")
	if !qualified {
		return tenant, task, task != "" && len(task) <= taskMaxNameBytes && !strings.ContainsRune(task, 0)
	}
	// The check of an object name also refuses a second separator.
	return taskTenant, name, len(validation.IsDNS1123Subdomain(taskTenant)) == 0 && len(validation.IsDNS1123Subdomain(name)) == 0
}

// taskRequestRefusal answers the refusal that needs no read: the feature is off,
// the cluster is another one, or an argument is outside its limits. It answers
// nil for a request that taskCaller can check. The cluster comes before the
// arguments, so a member cluster learns nothing about its request.
func taskRequestRefusal(deps AgentTaskDeps, req CrossTenantRequest) *CrossTenantResponse {
	if !deps.AgentTasks {
		return taskRefusal(ReasonFeatureOff, "agent tasks are off on this cluster (agentTasks.enabled)")
	}
	if deps.Cluster == "" || req.Cluster != deps.Cluster {
		return taskRefusal(ReasonNotCore, "only a build on the core cluster can use an agent task")
	}
	if !isStepID(req.StepID) {
		return taskRefusal(ReasonInvalidRequest, "step_id must be a UUID")
	}
	if req.Attempt < 1 || req.Attempt > math.MaxInt32 {
		return taskRefusal(ReasonInvalidRequest, "attempt must be a number from 1")
	}
	if refusal := taskJoinRefusal(req); refusal != nil {
		return refusal
	}
	if req.Kind != CrossTenantKindTaskStart {
		return nil
	}
	_, _, valid := splitTaskName(req.CallerTenant, req.Task)
	switch {
	case req.Task == "":
		return taskRefusal(ReasonInvalidRequest, "task must name a task")
	case !valid:
		return taskRefusal(ReasonInvalidRequest, "task is no valid name of a task")
	case len(req.StageID) > taskMaxStageBytes || strings.ContainsRune(req.StageID, 0):
		return taskRefusal(ReasonInvalidRequest, "stage_id is no valid id of a stage")
	}
	_, refusal := taskInputs(req.Inputs)
	return refusal
}

// taskJoinRefusal tests the two join fields. A task_status of a join has both, and
// a task_cancel of a join has the join_id alone. The recorder refuses each other
// use, because a join that it reads as a plain call loses its waiter.
func taskJoinRefusal(req CrossTenantRequest) *CrossTenantResponse {
	switch {
	case req.Join && req.Kind != CrossTenantKindTaskStatus:
		return taskRefusal(ReasonInvalidRequest, "join is a field of task_status alone")
	case req.JoinID != "" && req.Kind == CrossTenantKindTaskStart:
		return taskRefusal(ReasonInvalidRequest, "join_id is no field of task_start")
	case req.Kind == CrossTenantKindTaskStatus && req.Join != (req.JoinID != ""):
		return taskRefusal(ReasonInvalidRequest, "join and join_id must come together")
	case req.JoinID != "" && !isStepID(req.JoinID):
		return taskRefusal(ReasonInvalidRequest, "join_id must be a UUID")
	}
	return nil
}

// isStepID tests for the canonical form of a UUID. The step id becomes a part of
// the trigger key, so it can hold no separator of that key.
func isStepID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

// taskInputs decodes the inputs of a start and tests their limits. A refusal
// names the argument and never holds a value.
func taskInputs(raw json.RawMessage) (map[string]string, *CrossTenantResponse) {
	inputs := map[string]string{}
	if len(raw) == 0 {
		return inputs, nil
	}
	var values map[string]*string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, taskRefusal(ReasonInvalidRequest, "inputs must be a map of texts")
	}
	size := 0
	for key, value := range values {
		if value == nil {
			return nil, taskRefusal(ReasonInvalidRequest, "inputs must be a map of texts")
		}
		if strings.ContainsRune(key, 0) || strings.ContainsRune(*value, 0) {
			return nil, taskRefusal(ReasonInvalidRequest, "inputs can hold no NUL character")
		}
		size += len(key) + len(*value)
		inputs[key] = *value
	}
	if len(inputs) > taskMaxInputs || size > taskMaxInputBytes {
		return nil, taskRefusal(ReasonInvalidRequest, "inputs can hold at most %d keys and %d bytes", taskMaxInputs, taskMaxInputBytes)
	}
	return inputs, nil
}
