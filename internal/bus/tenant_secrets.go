package bus

// The states of the secrets engine of a tenant's cluster. The first three come
// from the conditions of the engine object. TenantEngineOff means that a member
// cluster has no secrets engine: the feature is off there, or no engine object
// exists. The core cluster is TenantEngineNotReady with no object.
// TenantEngineNoAnswer means that the operator of a member did not answer.
const (
	TenantEngineReady    = "ready"
	TenantEngineLocked   = "locked"
	TenantEngineNotReady = "not_ready"
	TenantEngineOff      = "off"
	TenantEngineNoAnswer = "no_answer"
)

// TenantSecretsRequest is the payload of operator.<cluster>.tenants.secrets.
// Tenant names a Tenant that the member cluster holds.
type TenantSecretsRequest struct {
	Tenant string `json:"tenant"`
}

// TenantSecretsResponse is the reply of tenants.secrets. It holds no role, no
// path, no address, and no message of a condition. Code CodeNotFound means that
// the cluster holds no pipelines Tenant of the name. The other fields are set
// only when Code is empty.
type TenantSecretsResponse struct {
	// Engine is one of the TenantEngine states.
	Engine       string              `json:"engine,omitempty"`
	Declarations []TenantDeclaration `json:"declarations,omitempty"`
	Code         string              `json:"code,omitempty"`
	Error        string              `json:"error,omitempty"`
}

// TenantDeclaration is one credential that a Tenant declares, without its
// reference.
type TenantDeclaration struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Use  string `json:"use"`
	// ReferenceValid is true when the engine provider accepts the reference. It
	// says nothing about the rights of the role, which only a read shows.
	ReferenceValid bool `json:"referenceValid"`
}
