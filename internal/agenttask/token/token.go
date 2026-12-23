// Package token mints the session token of an agent task run. The token has the
// claims of a Tenant agent token, with its own key id and audience.
package token

import (
	"time"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/internal/tenantagent/accept"
	agenttoken "github.com/varroaci/varroa-jenkins/internal/tenantagent/token"
)

const (
	// KeyID is the kid header that routes a token to the verifier of task runs.
	KeyID = "agent-task-v1"
	// Audience is the aud claim of the token.
	Audience = "varroa-agent-task"
	// Lifetime is the life of one token.
	Lifetime = 15 * time.Minute
	// RunPathPrefix starts each report route. The run id is the next segment.
	RunPathPrefix = "/api/v1/task-runs/"
)

// Mint returns the raw session token of the run sid. The caller sends it only
// in the reply of a token request, and never logs or formats it.
func Mint(key []byte, principal string, uid types.UID, sid uuid.UUID, now time.Time) (raw string, exp time.Time, err error) {
	return agenttoken.MintWith(key, KeyID, Audience, accept.TokenIssuer, principal, uid, sid, now, Lifetime)
}
