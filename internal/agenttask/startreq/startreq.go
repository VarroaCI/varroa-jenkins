// Package startreq holds the one start request of a task run, its trigger keys,
// and the JetStream stream that carries it. Each door builds a StartRequest.
package startreq

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

const (
	// StreamName is the work queue of the start requests. The BFF owns it.
	StreamName = "varroa_agent_tasks"
	// SubjectWildcard selects each start request.
	SubjectWildcard = "agenttasks.start.>"

	maxAge          = time.Hour
	duplicateWindow = 5 * time.Minute
	maxMessage      = 128 << 10
	// The server counts the message headers in the maximum message size.
	headerReserve = 1 << 10
	maxStream     = 64 << 20
)

// TriggerFollowUp is the trigger type of a follow-up that no person asked for. It is no
// value of the CRD, because a task declares no such trigger.
const TriggerFollowUp = "follow_up"

// ErrTooLarge means that the encoded request does not fit in one message.
var ErrTooLarge = errors.New("the start request is too large")

// StartRequest asks for one run of a task.
type StartRequest struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Tenant    string `json:"tenant"`
	// TenantUID is the UID of the Tenant object that the door resolved. The
	// start check drops a request of another Tenant object of the same name.
	TenantUID    types.UID      `json:"tenantUID"`
	TriggerType  string         `json:"triggerType"`
	TriggerIndex int            `json:"triggerIndex"`
	TriggerKey   string         `json:"triggerKey"`
	Inputs       map[string]any `json:"inputs,omitempty"`
	Probe        bool           `json:"probe,omitempty"`
	RequestedBy  string         `json:"requestedBy,omitempty"`
	// PullRequest is the number of the pull request that the run changes. A comment has
	// its number in the inputs, and the field is then 0.
	PullRequest int `json:"pullRequest,omitempty"`
	// Cause is the cause of a follow-up. A comment with an empty cause is a follow-up
	// only when the pull request is of the task.
	Cause string `json:"cause,omitempty"`
	// Review names the review of the cause changes_requested.
	Review *Review `json:"review,omitempty"`
}

// Review is a review that requests changes. ID is 0 for a forge whose event holds no
// review id. Body is the text of the event, at most 4 KiB.
type Review struct {
	ID       int64  `json:"id,omitempty"`
	Reviewer string `json:"reviewer"`
	Body     string `json:"body,omitempty"`
}

// ManualKey returns the trigger key of one manual request.
func ManualKey(id uuid.UUID) string { return manualPrefix + id.String() }

const manualPrefix = "manual:"

// ManualID returns the request id in a trigger key of ManualKey. It returns an
// empty string for each other key.
func ManualID(key string) string {
	id, ok := strings.CutPrefix(key, manualPrefix)
	if !ok {
		return ""
	}
	return id
}

// CronKey returns the trigger key of one fire time.
func CronKey(uid types.UID, index int, fire time.Time) string {
	return fmt.Sprintf("cron:%s:%d:%s", uid, index, fire.UTC().Format(time.RFC3339))
}

// WebhookKey returns the trigger key of one webhook delivery.
func WebhookKey(uid types.UID, delivery string) string {
	return fmt.Sprintf("webhook:%s:%s", uid, delivery)
}

// ForgeKey returns the trigger key of one forge delivery.
func ForgeKey(uid types.UID, delivery string) string {
	return fmt.Sprintf("forge:%s:%s", uid, delivery)
}

// PlatformKey returns the trigger key of one platform event.
func PlatformKey(uid types.UID, trigger, itemKey string) string {
	return fmt.Sprintf("platform:%s:%s:%s", uid, trigger, itemKey)
}

// MsgID returns the JetStream message id of a trigger key.
func MsgID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// Subject returns the subject of the start requests of one task.
func Subject(tenant, task string) string { return "agenttasks.start." + tenant + "." + task }

// StreamConfig returns the config of the start stream. A full stream refuses a
// publish, so a door answers an error and no accepted request is lost.
func StreamConfig(replicas int) *nats.StreamConfig {
	return &nats.StreamConfig{
		Name:       StreamName,
		Subjects:   []string{SubjectWildcard, ConflictWildcard},
		Retention:  nats.WorkQueuePolicy,
		MaxAge:     maxAge,
		MaxMsgSize: maxMessage,
		MaxBytes:   maxStream,
		Duplicates: duplicateWindow,
		Discard:    nats.DiscardNew,
		Storage:    nats.FileStorage,
		Replicas:   min(max(replicas, 1), 5),
	}
}

// Encode returns the JSON of r for one message.
func Encode(r StartRequest) ([]byte, error) {
	if r.TenantUID == "" {
		return nil, errors.New("a start request needs the UID of its Tenant")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(r); err != nil {
		return nil, fmt.Errorf("encode start request: %w", err)
	}
	if buf.Len() > maxMessage-headerReserve {
		return nil, fmt.Errorf("%w: %d bytes", ErrTooLarge, buf.Len())
	}
	return buf.Bytes(), nil
}

// ConflictWildcard selects each conflict check.
const ConflictWildcard = "agenttasks.conflict.>"

// ConflictCheck asks the agent runner to test one pull request against a new commit of
// its target branch.
type ConflictCheck struct {
	Namespace   string    `json:"namespace"`
	Name        string    `json:"name"`
	Tenant      string    `json:"tenant"`
	TenantUID   types.UID `json:"tenantUID"`
	TaskUID     types.UID `json:"taskUID"`
	PullRequest int       `json:"pullRequest"`
	Target      string    `json:"target"`
}

// PublishConflict sends one conflict check to the start stream.
func PublishConflict(ctx context.Context, conn *bus.Conn, c ConflictCheck) error {
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode conflict check: %w", err)
	}
	id := MsgID(fmt.Sprintf("conflict:%s:%d:%s", c.TaskUID, c.PullRequest, c.Target))
	if _, err := conn.PublishJetStreamMsgID(ctx, "agenttasks.conflict."+c.Tenant+"."+c.Name, data, id); err != nil {
		return fmt.Errorf("publish conflict check: %w", err)
	}
	return nil
}

// Publish sends r to the start stream and waits for the acknowledgement. The
// stream drops a second request with the same trigger key.
func Publish(ctx context.Context, conn *bus.Conn, r StartRequest) error {
	data, err := Encode(r)
	if err != nil {
		return err
	}
	if _, err := conn.PublishJetStreamMsgID(ctx, Subject(r.Tenant, r.Name), data, MsgID(r.TriggerKey)); err != nil {
		return fmt.Errorf("publish start request: %w", err)
	}
	return nil
}
