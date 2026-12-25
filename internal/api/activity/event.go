package activity

import (
	"slices"
	"strings"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// Event represents a single activity feed entry.
//
// Cluster names the cluster the event is *about*, which is not always the one
// publishing it: the BFF serves every cluster in the brood. Leave it empty and
// Publisher.Publish defaults it to the publisher's own identity.
type Event struct {
	Timestamp   time.Time `json:"timestamp"`
	Type        string    `json:"type"`
	Source      string    `json:"source"`          // "mite", "operator", "user", "jenkins", "api", "mcp", "assistant"
	Actor       string    `json:"actor,omitempty"` // username, else email, else subject (api.ActorFrom); "operator"; or empty
	Controller  string    `json:"controller,omitempty"`
	Namespace   string    `json:"namespace,omitempty"`
	Cluster     string    `json:"cluster"`
	Message     string    `json:"message"`
	Phase       string    `json:"phase,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	Severity    string    `json:"severity"`
	ItemPath    string    `json:"itemPath,omitempty"`
	BuildNumber int64     `json:"buildNumber,omitempty"`
	Result      string    `json:"result,omitempty"`
	URL         string    `json:"url,omitempty"`
	// Instance is the metadata.uid of the pod that the event is about. The
	// operator sets it on each row of a pod delete that it makes. The record
	// store matches it with the owning instance of an interrupted run.
	Instance string `json:"instance,omitempty"`
	// Tenant names the pipelines tenant that the event is about. A producer
	// sets it only when the whole event holds data of that one tenant and of
	// its cell, and when ItemPath is a path in the tenant folder. A reader of
	// that path in the tenant then reads the event. Leave it empty for an
	// event of a cell that names no tenant or more than one tenant. Set it
	// through PipelinesTenant.
	Tenant string `json:"tenant,omitempty"`
	// ClientID and ClientName name the OAuth client of an MCP call through
	// an OAuth access token. An event of another credential carries neither.
	ClientID   string `json:"clientId,omitempty"`
	ClientName string `json:"clientName,omitempty"`
	// SecretName names a secret of the secrets engine: the id that a pipeline
	// uses, or its reference. It never holds a value. Only an event of the type
	// SecretReadType or SecretRefusedType carries it.
	SecretName string `json:"secretName,omitempty"`
}

// PipelinesTenant returns v when v names a pipelines tenant, and "" for
// every other value. A stored tenant value of "<namespace>/<controller>"
// names one controller, not a pipelines tenant, so it returns "". A
// producer passes its authoritative tenant value through this function
// before it sets Event.Tenant.
func PipelinesTenant(v string) string {
	parsed, err := rbac.ParseTenant(v)
	if err != nil || parsed.Kind != rbac.TenantTenant {
		return ""
	}
	return v
}

var errorSeverityTokens = []string{"failed", "failure", "error", "denied", "unhealthy", "disconnected"}
var warningSeverityTokens = []string{"warning", "retry", "drift", "pending", "paused", "hibernated"}

// Normalize applies the canonical wire representation to producer and retained events.
// It replaces each NUL character in a text field with U+FFFD, because Postgres
// stores no NUL in text or jsonb. The recorder calls Normalize before each insert.
func (e *Event) Normalize() {
	e.replaceNUL()
	e.Actor = strings.TrimSpace(e.Actor)
	e.Severity = strings.ToLower(strings.TrimSpace(e.Severity))
	if e.Severity == "info" || e.Severity == "warning" || e.Severity == "error" {
		return
	}
	text := strings.ToLower(e.Phase + " " + e.Reason + " " + e.Type)
	e.Severity = "info"
	for _, token := range warningSeverityTokens {
		if strings.Contains(text, token) {
			e.Severity = "warning"
			break
		}
	}
	for _, token := range errorSeverityTokens {
		if strings.Contains(text, token) {
			e.Severity = "error"
			break
		}
	}
}

// replaceNUL replaces each NUL character in every text field of e with
// U+FFFD. Each new text field of Event must be added to this list.
// TestNormalizeReplacesNULInEveryTextField fails for a field that is not in it.
func (e *Event) replaceNUL() {
	for _, field := range []*string{
		&e.Type, &e.Source, &e.Actor, &e.Controller, &e.Namespace, &e.Cluster,
		&e.Message, &e.Phase, &e.Reason, &e.Severity, &e.ItemPath, &e.Result,
		&e.URL, &e.Instance, &e.Tenant, &e.ClientID, &e.ClientName,
		&e.SecretName,
	} {
		*field = strings.ReplaceAll(*field, "\x00", "\uFFFD")
	}
}

// LocalSignInType is the activity type of a successful local sign-in.
const LocalSignInType = "auth.local.login"

// IsRoutineSignIn reports whether e is a routine local sign-in: a sign-in
// below warning severity. A break-glass sign-in carries warning severity, so
// it is never routine. The SQL form in recordstore.ListActivity must match
// this rule. Call it after Normalize, which leaves only info, warning, or
// error, so "not warning and not error" means info.
func IsRoutineSignIn(e Event) bool {
	return e.Type == LocalSignInType && e.Severity != "warning" && e.Severity != "error"
}

// The types of a read of the secrets engine and of its refusal. A producer sets
// the severity warning for a refusal, because Normalize finds no severity word in
// the type.
const (
	SecretReadType    = "secret.read"
	SecretRefusedType = "secret.refused"
)

// Build event types. Each one repeats a run row, so a run feed leaves it out.
// The Jenkins plugin writes BuildStartedType and BuildCompletedType. The
// record store writes BuildFailedType after each failed run.
const (
	BuildStartedType   = "build.started"
	BuildCompletedType = "build.completed"
	BuildFailedType    = "build.failed"
)

// Run request types. The BFF writes one after it sends the command, for a
// route request and for an MCP tool call. The new run has its own run row.
const (
	RunRequestedType        = "pipeline.run_requested"
	RunReplayRequestedType  = "pipeline.run_replay_requested"
	RunRestartRequestedType = "pipeline.run_restart_requested"
)

// Other request types. The BFF writes one after it sends the command, for a
// route request and for an MCP tool call. No run row repeats them, so a run
// feed keeps them.
const (
	RunCancelRequestedType  = "pipeline.run_cancel_requested"
	RunInputProceededType   = "pipeline.run_input_proceeded"
	RunInputAbortedType     = "pipeline.run_input_aborted"
	BranchScanRequestedType = "pipeline.branch_scan_requested"
)

// buildRepeatTypes lists the event types that repeat a run row: the three
// build events and the three run requests. The SQL clause of recordstore
// ListActivity reads this same list.
// A refused trigger has no row in the run groups read. Its command.failed or
// build.claim_* event is its only Overview row. This list and the routine
// lists below must not name those types.
var buildRepeatTypes = []string{BuildStartedType, BuildCompletedType, BuildFailedType, RunRequestedType, RunReplayRequestedType, RunRestartRequestedType}

// BuildRepeatTypes returns a copy of the event types that repeat a run row.
// A feed of runs leaves out exactly these types. Every other build.* or
// pipeline.* type reports something that no run row shows, so it stays in the feed.
func BuildRepeatTypes() []string {
	return append([]string(nil), buildRepeatTypes...)
}

// IsBuildEvent reports whether e repeats a run row. It is true for the types
// that BuildRepeatTypes lists and for no other type.
func IsBuildEvent(e Event) bool {
	for _, t := range buildRepeatTypes {
		if e.Type == t {
			return true
		}
	}
	return false
}

// routineTypes lists the routine event types. A controller writes each one on
// every start and restart. A transition to Failed also writes provisioning.failed,
// which is not in this list.
var routineTypes = []string{"connected", "disconnected", "phase", "provisioning.started", "provisioning.completed"}

// routineItemTypes lists the Jenkins item events. One is routine only when a machine actor made the change.
var routineItemTypes = []string{"item.created", "item.updated", "item.deleted", "item.moved", "config.changed"}

// machineActors lists the actors of an item change that no person made. The plugin
// reports the Jenkins system user as "". The mite calls Jenkins as varroa-mite or varroa-mite-system.
var machineActors = []string{"", "varroa-mite", "varroa-mite-system"}

// RoutineTypes returns a copy of the routine event types. The SQL clause of
// recordstore ListActivity reads these lists.
func RoutineTypes() []string { return append([]string(nil), routineTypes...) }

// RoutineItemTypes returns a copy of the item event types that are routine
// only for a machine actor.
func RoutineItemTypes() []string { return append([]string(nil), routineItemTypes...) }

// MachineActors returns a copy of the actors that mark an item change as machine work.
func MachineActors() []string { return append([]string(nil), machineActors...) }

// IsRoutineEvent reports whether e is a routine event. The SQL form in
// recordstore ListActivity must match this rule. Call it after Normalize.
func IsRoutineEvent(e Event) bool {
	if slices.Contains(routineTypes, e.Type) {
		return true
	}
	return slices.Contains(routineItemTypes, e.Type) && slices.Contains(machineActors, e.Actor)
}

// OAuth grant event types. The OAuth server writes one for each committed
// grant create and each committed revocation. An event names no controller,
// so a reader of the global feed reads it.
const (
	OAuthGrantCreatedType = "oauth.grant.created"
	OAuthGrantRevokedType = "oauth.grant.revoked"
)
