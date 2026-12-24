package bus

import (
	"fmt"
	"log/slog"
)

// CatalogDoorRequest is the payload of operator.<cluster>.catalog.sourcedoor.
// Token is the door token of the webhook URL, so the type redacts it in every
// log and format path. The subject is core NATS only: no stream and no KV
// bucket may capture it.
type CatalogDoorRequest struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Token     string `json:"token"`
}

// CatalogDoorResponse is the reply of catalog.sourcedoor. Code CodeNotFound is
// the one answer for each refusal, so it does not tell an unknown source from a
// wrong token. The requester holds Secret for one delivery and stores it nowhere.
type CatalogDoorResponse struct {
	Secret   string `json:"secret,omitempty"`
	RepoURL  string `json:"repoURL,omitempty"`
	Revision string `json:"revision,omitempty"`
	Code     string `json:"code,omitempty"`
	Error    string `json:"error,omitempty"`
}

// LogValue implements slog.LogValuer. It never writes the token.
func (r CatalogDoorRequest) LogValue() slog.Value { return slog.StringValue(r.String()) }

// String implements fmt.Stringer. It never writes the token.
func (r CatalogDoorRequest) String() string {
	return fmt.Sprintf("CatalogDoorRequest{source:%s/%s token:%s}", r.Namespace, r.Name, redactedKey)
}

// GoString implements fmt.GoStringer. It never writes the token.
func (r CatalogDoorRequest) GoString() string { return r.String() }

// LogValue implements slog.LogValuer. It never writes the secret or the repository URL.
func (r CatalogDoorResponse) LogValue() slog.Value { return slog.StringValue(r.String()) }

// String implements fmt.Stringer. It never writes the secret or the repository URL.
func (r CatalogDoorResponse) String() string {
	return fmt.Sprintf("CatalogDoorResponse{revision:%s secret:%s repoURL:%s code:%s error:%s}",
		r.Revision, redactedKey, redactedKey, r.Code, r.Error)
}

// GoString implements fmt.GoStringer. It never writes the secret or the repository URL.
func (r CatalogDoorResponse) GoString() string { return r.String() }

// CatalogWebhookRequest is the payload of operator.<cluster>.catalog.sourcewebhook.
type CatalogWebhookRequest struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// CatalogWebhookResponse is the reply of catalog.sourcewebhook. Token is the
// door token, and it is set only when Ready is true.
type CatalogWebhookResponse struct {
	Enabled    bool   `json:"enabled"`
	Ready      bool   `json:"ready"`
	Token      string `json:"token,omitempty"`
	SecretName string `json:"secretName,omitempty"`
	Code       string `json:"code,omitempty"`
	Error      string `json:"error,omitempty"`
}

// LogValue implements slog.LogValuer. It never writes the token.
func (r CatalogWebhookResponse) LogValue() slog.Value { return slog.StringValue(r.String()) }

// String implements fmt.Stringer. It never writes the token.
func (r CatalogWebhookResponse) String() string {
	return fmt.Sprintf("CatalogWebhookResponse{enabled:%t ready:%t token:%s secretName:%s code:%s error:%s}",
		r.Enabled, r.Ready, redactedKey, r.SecretName, r.Code, r.Error)
}

// GoString implements fmt.GoStringer. It never writes the token.
func (r CatalogWebhookResponse) GoString() string { return r.String() }
