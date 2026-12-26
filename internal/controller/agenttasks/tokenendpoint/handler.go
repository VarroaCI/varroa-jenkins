// Package tokenendpoint answers the token exchange of the egress gateway of
// Agent Substrate. The gateway sends the token of one actor and one audience.
// The answer is the credential that the gateway adds to a request of the
// sandbox. This package is the only place where a Secret value or a value of the
// secrets engine leaves the operator, and only in the HTTP answer.
package tokenendpoint

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/actortoken"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/tokenapi"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	"github.com/varroaci/varroa-jenkins/internal/controller/agenttasks"
	"github.com/varroaci/varroa-jenkins/internal/controller/forgeops"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

// Path is the path of the endpoint.
const Path = "/v1/token"

const (
	grantTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	typeJWT            = "urn:ietf:params:oauth:token-type:jwt"
	typeAccessToken    = "urn:ietf:params:oauth:token-type:access_token"

	requestTimeout = 3500 * time.Millisecond
	maxBodyBytes   = 64 << 10

	// secretExpiresIn is the time in seconds that the gateway keeps a value
	// from a Secret or from the secrets engine. It bounds the use of a value that
	// an administrator replaced.
	secretExpiresIn = 300
)

// The error codes of an answer.
const (
	codeInvalidRequest = "invalid_request"
	codeAccessDenied   = "access_denied"
	codeUnavailable    = "temporarily_unavailable"
)

// errDenied refuses a request. Each other error of a step is no refusal, and
// the gateway can ask again.
var errDenied = errors.New("access denied")

func denied(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errDenied, fmt.Sprintf(format, args...))
}

// Actors checks an actor token.
type Actors interface {
	Verify(ctx context.Context, raw string) (runID string, err error)
}

// Runs asks an agent runner what one audience of a run may get.
type Runs interface {
	Ask(ctx context.Context, req tokenapi.Request) (tokenapi.Reply, error)
}

// Forge reads the read-only credential of a Tenant.
type Forge interface {
	ReadOnlyToken(ctx context.Context, tenant, repoURL string) (user, token string, err error)
}

// Secrets reads one Secret with its labels, annotations, and data.
type Secrets interface {
	GetSecretObject(ctx context.Context, name, namespace string) (*corev1.Secret, error)
}

// Handler is the token endpoint.
type Handler struct {
	Cluster string
	Actors  Actors
	Runs    Runs
	Tenants crdstore.Backend
	Forge   Forge
	Secrets Secrets
	// Engine reads the declarations. It is nil with the secrets engine off.
	Engine *Engine
	Logger *slog.Logger
}

// answer is the body of a token answer. It holds a credential: never log it.
type answer struct {
	AccessToken     string `json:"access_token"`
	IssuedTokenType string `json:"issued_token_type"`
	TokenType       string `json:"token_type"`
	ExpiresIn       int    `json:"expires_in"`
}

// ServeHTTP answers one token exchange.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()

	subject, audience, ok := parse(w, r)
	if !ok {
		writeError(w, http.StatusBadRequest, codeInvalidRequest)
		return
	}
	log := h.Logger.With("audience", audience)
	runID, err := h.Actors.Verify(ctx, subject)
	if err != nil {
		if !errors.Is(err, actortoken.ErrUnavailable) {
			err = fmt.Errorf("%w: %w", errDenied, err)
		}
		refuse(w, log, err)
		return
	}
	log = log.With("run", runID)
	value, expiresIn, err := h.credential(ctx, runID, audience)
	if err != nil {
		refuse(w, log, err)
		return
	}
	log.Info("agent task token answered")
	writeJSON(w, http.StatusOK, answer{AccessToken: value, IssuedTokenType: typeAccessToken, TokenType: "Bearer", ExpiresIn: expiresIn})
}

// parse returns the subject token and the audience of a token exchange. A
// repeated parameter is refused, because one of the values would be ignored.
func parse(w http.ResponseWriter, r *http.Request) (subject, audience string, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := r.ParseForm(); err != nil {
		return "", "", false
	}
	one := func(name string) string {
		if v := r.PostForm[name]; len(v) == 1 {
			return v[0]
		}
		return ""
	}
	if one("grant_type") != grantTokenExchange || one("subject_token_type") != typeJWT {
		return "", "", false
	}
	subject, audience = one("subject_token"), one("audience")
	return subject, audience, subject != "" && audience != ""
}

// credential returns the value for one audience of a run. No error holds a
// credential value.
func (h *Handler) credential(ctx context.Context, runID, audience string) (value string, expiresIn int, err error) {
	reply, err := h.Runs.Ask(ctx, tokenapi.Request{Cluster: h.Cluster, RunID: runID, Audience: audience})
	if err != nil {
		return "", 0, err
	}
	if !reply.OK {
		if reply.Code == tokenapi.CodeUnavailable {
			return "", 0, errors.New("the agent runner cannot read the run")
		}
		return "", 0, denied("the agent runner answers %q", reply.Code)
	}
	same, err := agenttasks.SameTenant(ctx, h.Tenants, reply.Tenant, reply.TenantUID)
	if err != nil {
		return "", 0, fmt.Errorf("read the Tenant: %w", err)
	}
	if !same {
		return "", 0, denied("the Tenant of the run changed")
	}
	if audience == tokenapi.AudienceVarroa {
		if reply.SessionToken == "" {
			return "", 0, denied("the reply has no session token")
		}
		return reply.SessionToken, reply.ExpiresIn, nil
	}
	switch {
	case audience == tokenapi.AudienceWorkspace && reply.Repository != "":
		value, err = h.workspace(ctx, reply.Tenant, reply.Repository)
	case audience != tokenapi.AudienceWorkspace && reply.Reach != nil && reply.Reach.Declaration != "":
		value, err = h.Engine.Reach(ctx, reply)
	case audience != tokenapi.AudienceWorkspace && reply.Reach != nil:
		value, err = h.reach(ctx, reply.AgentNamespace, *reply.Reach)
	default:
		err = denied("the reply does not match the audience")
	}
	return value, secretExpiresIn, err
}

// workspace returns the basic credential of the read-only forge credential. The
// egress rule adds the scheme name.
func (h *Handler) workspace(ctx context.Context, tenant, repository string) (string, error) {
	user, token, err := h.Forge.ReadOnlyToken(ctx, tenant, repository)
	if errors.Is(err, forgeops.ErrNoReadOnlyCredential) || errors.Is(err, forgeops.ErrInvalidBase) {
		return "", denied("%v", err)
	}
	if err != nil {
		return "", fmt.Errorf("read the forge credential: %w", err)
	}
	if user == "" {
		user = agenttasks.DefaultGitUser
	}
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + token)), nil
}

// reach returns the value of a reach Secret. The Secret must name the host in
// its allowed hosts annotation, and it must not be a credential of the Tenant.
// One read serves each check and the value, so no edit can come between them.
func (h *Handler) reach(ctx context.Context, namespace string, ref tokenapi.ReachRef) (string, error) {
	if namespace == "" || ref.SecretName == "" || ref.Key == "" || ref.Host == "" {
		return "", denied("the reach entry names no Secret key")
	}
	secret, err := h.Secrets.GetSecretObject(ctx, ref.SecretName, namespace)
	if apierrors.IsNotFound(err) {
		return "", denied("the Secret %s does not exist", ref.SecretName)
	}
	if err != nil {
		return "", fmt.Errorf("read the Secret %s: %w", ref.SecretName, err)
	}
	if secret.Labels[v1alpha1.TenantCredentialLabel] == "true" {
		return "", denied("the Secret %s is a tenant credential", ref.SecretName)
	}
	if bundle.CheckHostAllowed(secret.Annotations, ref.Host) != nil {
		return "", denied("the Secret %s does not allow the host %s", ref.SecretName, ref.Host)
	}
	// A Secret from a file often ends with a line break, which no header can hold.
	value := strings.TrimRight(string(secret.Data[ref.Key]), "\r\n")
	if value == "" {
		return "", denied("the Secret %s has no value in the key %s", ref.SecretName, ref.Key)
	}
	return value, nil
}

func refuse(w http.ResponseWriter, log *slog.Logger, err error) {
	status, code := http.StatusServiceUnavailable, codeUnavailable
	var refused *secrets.Error
	switch {
	case errors.Is(err, errDenied):
		status, code = http.StatusForbidden, codeAccessDenied
	case errors.As(err, &refused):
		status, code = codeOf(refused)
	}
	text := "agent task token not available"
	if status == http.StatusForbidden {
		text = "agent task token refused"
	}
	log.Warn(text, "error", err)
	writeError(w, status, code)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
