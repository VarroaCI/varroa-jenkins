// Package sandboxapi holds the request and reply types of the sandbox verbs
// that the operator serves on operator.<cluster>.sandbox.<verb>. No type holds
// a credential: a request names a reach Secret and never a key or a value.
package sandboxapi

import (
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// The verbs of the subject.
const (
	VerbStatus = "status"
	VerbStart  = "start"
	VerbGet    = "get"
	VerbStop   = "stop"
)

// The error codes of a reply. A requester can send the same request again
// after CodeNoWorker and CodeUnavailable. Each other code is final for the run.
const (
	// CodeCrashed means that the sandbox crashed at its start.
	CodeCrashed              = "crashed"
	CodeInvalid              = "invalid"
	CodeNoReadOnlyCredential = "no_read_only_credential"
	// CodeNoWorker means that no worker has room for the sandbox now.
	CodeNoWorker    = "no_worker"
	CodeUnavailable = "unavailable"
	CodeUnsupported = "unsupported"
	// CodeWorkerTooSmall means that no worker can hold the sandbox, also an empty
	// one.
	CodeWorkerTooSmall = "worker_too_small"
)

// StatusRequest asks whether the runtime can start a sandbox for a Tenant.
type StatusRequest struct {
	Tenant string `json:"tenant"`
}

// StatusReply is the readiness of the runtime.
type StatusReply struct {
	OK    bool   `json:"ok"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
	Ready bool   `json:"ready"`
	// Reason is one CamelCase word. It is empty when Ready is true.
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// StartRequest starts the sandbox of one run. A second request with the same
// content starts no second sandbox.
type StartRequest struct {
	Tenant string `json:"tenant"`
	// TenantUID is the UID of the Tenant object at the start of the run.
	TenantUID types.UID `json:"tenantUID"`
	RunID     string    `json:"runID"`
	Image     string    `json:"image"`
	Command   []string  `json:"command,omitempty"`
	// Env holds plain values. The operator refuses a value that looks like a
	// credential.
	Env         map[string]string `json:"env,omitempty"`
	Workspace   *Workspace        `json:"workspace,omitempty"`
	Reach       []Reach           `json:"reach,omitempty"`
	CPUMillis   int64             `json:"cpuMillis"`
	MemoryBytes int64             `json:"memoryBytes"`
	Deadline    time.Time         `json:"deadline"`
	// Fork is true when the code of the run comes from a fork.
	Fork bool `json:"fork,omitempty"`
}

// Workspace names the repository of a run. An empty Ref means the default
// branch. With a Commit, the run starts at that commit, and Ref must hold it.
type Workspace struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref,omitempty"`
	Commit     string `json:"commit,omitempty"`
}

// Reach is one destination of a run. An entry with a credential names its Secret
// or its declaration.
type Reach struct {
	Host string `json:"host"`
	// Port 0 means 443.
	Port        int    `json:"port,omitempty"`
	Scheme      string `json:"scheme,omitempty"`
	Passthrough bool   `json:"passthrough,omitempty"`
	// AllowForks keeps the credential in a fork run.
	AllowForks bool   `json:"allowForks,omitempty"`
	SecretName string `json:"secretName,omitempty"`
	// Declaration is the id of a declaration of the Tenant.
	Declaration string `json:"declaration,omitempty"`
	Header      string `json:"header,omitempty"`
	Prefix      string `json:"prefix,omitempty"`
}

// StartReply answers a start. BaseCommit is empty for a run with no workspace.
type StartReply struct {
	OK         bool   `json:"ok"`
	Code       string `json:"code,omitempty"`
	Error      string `json:"error,omitempty"`
	BaseCommit string `json:"baseCommit,omitempty"`
}

// GetRequest reads the state of the sandbox of one run.
type GetRequest struct {
	Tenant string `json:"tenant"`
	RunID  string `json:"runID"`
}

// GetReply holds the phase of the sandbox: Running, Gone, or Crashed.
type GetReply struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Error   string `json:"error,omitempty"`
	Phase   string `json:"phase,omitempty"`
	Message string `json:"message,omitempty"`
}

// StopRequest removes the sandbox of one run.
type StopRequest struct {
	Tenant string `json:"tenant"`
	RunID  string `json:"runID"`
}

// StopReply answers a stop. A run with no sandbox is a success.
type StopReply struct {
	OK    bool   `json:"ok"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}
