package bus

import (
	"fmt"
	"log/slog"
)

// OperatorTenantsSubject returns operator.<cluster>.tenants.<verb>. The verb
// is door or secrets. The subject is core NATS only: no stream and no KV bucket
// may capture it, because the request and the reply of door carry door
// credentials.
func OperatorTenantsSubject(cluster, verb string) string {
	return "operator." + cluster + ".tenants." + verb
}

// TenantDoorRequest is the payload of operator.<cluster>.tenants.door. Tenant
// names a Tenant that the member cluster holds. Token is the door token of
// the webhook URL, so the type redacts it in every log and format path.
type TenantDoorRequest struct {
	Tenant string `json:"tenant"`
	Token  string `json:"token"`
}

// TenantDoorResponse is the reply of tenants.door. Code CodeNotFound means
// that no Tenant of the name holds the token. The reply does not tell an
// unknown Tenant from a wrong token. The other fields are set only when Code
// is empty.
type TenantDoorResponse struct {
	// WebhookSecret verifies the forge signature. The requester holds it for
	// one delivery and stores it nowhere. The type redacts it in every log and
	// format path. An empty value means that the Tenant holds no secret yet.
	WebhookSecret string `json:"webhookSecret,omitempty"`
	// CellNamespace and Cell name the slot 0 member. Both are empty while the
	// Tenant holds no cell.
	CellNamespace string `json:"cellNamespace,omitempty"`
	Cell          string `json:"cell,omitempty"`
	// CommentPattern and ChecksRerun copy spec.pipelines.triggers.
	CommentPattern string `json:"commentPattern,omitempty"`
	ChecksRerun    *bool  `json:"checksRerun,omitempty"`
	Code           string `json:"code,omitempty"`
	Error          string `json:"error,omitempty"`
}

// LogValue implements slog.LogValuer. It never writes the token.
func (r TenantDoorRequest) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("tenant", r.Tenant),
		slog.String("token", redactedKey),
	)
}

// String implements fmt.Stringer. It never writes the token.
func (r TenantDoorRequest) String() string {
	return fmt.Sprintf("TenantDoorRequest{tenant:%s token:%s}", r.Tenant, redactedKey)
}

// GoString implements fmt.GoStringer. It never writes the token.
func (r TenantDoorRequest) GoString() string {
	return r.String()
}

// LogValue implements slog.LogValuer. It never writes the secret.
func (r TenantDoorResponse) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("cell", r.CellNamespace+"/"+r.Cell),
		slog.String("webhookSecret", redactedKey),
		slog.String("code", r.Code),
		slog.String("error", r.Error),
	)
}

// String implements fmt.Stringer. It never writes the secret.
func (r TenantDoorResponse) String() string {
	return fmt.Sprintf("TenantDoorResponse{cell:%s/%s webhookSecret:%s code:%s error:%s}",
		r.CellNamespace, r.Cell, redactedKey, r.Code, r.Error)
}

// GoString implements fmt.GoStringer. It never writes the secret.
func (r TenantDoorResponse) GoString() string {
	return r.String()
}
