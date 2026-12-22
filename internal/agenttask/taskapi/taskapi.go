// Package taskapi holds the request and reply types of the agent task verbs
// that the operator answers on operator.<cluster>.agenttasks.<verb>.
package taskapi

import (
	"time"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// The write verbs.
const (
	VerbApply  = "apply"
	VerbDelete = "delete"
)

// WriteTimeout is the time that a requester waits for the reply to a write.
const WriteTimeout = 30 * time.Second

// Codes of a refused write. An empty Reply.Code goes with OK true.
const (
	// CodeExists reports that the namespace holds an object of the name.
	CodeExists = "exists"
	// CodeNotFound reports that the Tenant has no task of the name in the
	// namespace.
	CodeNotFound = "not_found"
	// CodeNamespace reports a namespace that the Tenant does not list, or that
	// does not exist.
	CodeNamespace = "namespace"
	// CodeTenant reports a Tenant that does not exist or has no pipelines.
	CodeTenant = "tenant"
	// CodeInvalid reports a refused field. Reply.Error names it.
	CodeInvalid = "invalid"
	// CodeInternal reports a fault of the operator or of the cluster. The
	// operator log holds the cause.
	CodeInternal = "internal"
)

// ApplyRequest asks for one task. Create true refuses an object that exists.
// Create false replaces the spec of an object that exists. The operator sets
// spec.tenantRef from Tenant.
type ApplyRequest struct {
	Tenant    string                 `json:"tenant"`
	Namespace string                 `json:"namespace"`
	Name      string                 `json:"name"`
	Spec      v1alpha1.AgentTaskSpec `json:"spec"`
	Create    bool                   `json:"create"`
	// Actor is the name of the caller, for the operator log.
	Actor string `json:"actor"`
}

// DeleteRequest asks for the delete of one task.
type DeleteRequest struct {
	Tenant    string `json:"tenant"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Actor     string `json:"actor"`
}

// Reply is the answer to each write verb.
type Reply struct {
	OK    bool   `json:"ok"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
}
