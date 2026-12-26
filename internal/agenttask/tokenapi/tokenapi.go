// Package tokenapi holds the request and the reply of a token request, and its
// bus requester. The operator asks the agent runner on
// bus.AgentTasksTokenSubject. The request is core NATS only: no stream may
// store it, because a reply can hold a session token.
package tokenapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// The audiences that an egress rule names. Each reach entry with a credential
// has its own audience, from AudienceReach.
const (
	AudienceVarroa    = "varroa"
	AudienceWorkspace = "workspace"
)

// AudienceReach returns the audience of the reach entry i.
func AudienceReach(i int) string { return "reach/" + strconv.Itoa(i) }

// The codes of a reply that is not OK. CodeUnavailable is not a refusal: the
// runner could not read its state, and a later request can succeed.
const (
	CodeNotRunning      = "not_running"
	CodeUnknownAudience = "unknown_audience"
	CodeUnavailable     = "unavailable"
)

// RequestTimeout bounds the wait for the reply.
const RequestTimeout = 2 * time.Second

// Request asks what one audience of a run may get.
type Request struct {
	// Cluster is the cluster of the operator that asks.
	Cluster  string `json:"cluster"`
	RunID    string `json:"runID"`
	Audience string `json:"audience"`
}

// ReachRef names the Secret key or the declaration of a reach entry. It never
// holds the value, and no role or path of the secrets engine.
type ReachRef struct {
	SecretName string `json:"secretName,omitempty"`
	Key        string `json:"key,omitempty"`
	Host       string `json:"host"`
	// Declaration is the id of a declaration of the Tenant. Task and Fork are then
	// the facts of the run for its identity.
	Declaration string `json:"declaration,omitempty"`
	Task        string `json:"task,omitempty"`
	Fork        bool   `json:"fork,omitempty"`
}

// Reply answers a Request. SessionToken is a credential, so each print and log
// form of a Reply leaves it out. Only the JSON form holds it.
type Reply struct {
	OK   bool   `json:"ok"`
	Code string `json:"code,omitempty"`
	// SessionToken and ExpiresIn answer AudienceVarroa.
	SessionToken string `json:"sessionToken,omitempty"`
	ExpiresIn    int    `json:"expiresIn,omitempty"`
	Tenant       string `json:"tenant,omitempty"`
	// TenantUID is the UID of the Tenant object at the start of the run.
	TenantUID      types.UID `json:"tenantUID,omitempty"`
	AgentNamespace string    `json:"agentNamespace,omitempty"`
	Repository     string    `json:"repository,omitempty"`
	Reach          *ReachRef `json:"reach,omitempty"`
}

// Format writes the outcome only, for each verb.
func (r Reply) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, "token reply ok="+strconv.FormatBool(r.OK)+" code="+r.Code)
}

// LogValue writes the outcome only.
func (r Reply) LogValue() slog.Value {
	return slog.GroupValue(slog.Bool("ok", r.OK), slog.String("code", r.Code))
}

// Relay sends token requests over the bus.
type Relay struct {
	Conn *bus.Conn
}

// Ask sends one request to an agent runner. No error holds a part of the reply.
func (r Relay) Ask(ctx context.Context, req Request) (Reply, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return Reply{}, fmt.Errorf("encode the token request: %w", err)
	}
	msg, err := r.Conn.RequestWithContext(ctx, bus.AgentTasksTokenSubject, data, RequestTimeout)
	if err != nil {
		return Reply{}, fmt.Errorf("token request: %w", err)
	}
	var reply Reply
	if json.Unmarshal(msg.Data, &reply) != nil {
		return Reply{}, errors.New("the reply of the token request does not decode")
	}
	return reply, nil
}
