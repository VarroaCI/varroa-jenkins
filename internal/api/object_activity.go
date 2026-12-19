package api

import (
	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// ObjectKind names the kind of a Tenant, Runner, or provisioning object in
// an activity event.
type ObjectKind string

// The kinds of object that emit an object activity event.
const (
	ObjectTenant               ObjectKind = "tenant"
	ObjectRunner               ObjectKind = "runner"
	ObjectVersionProfile       ObjectKind = "versionprofile"
	ObjectProvisioningDefaults ObjectKind = "provisioningdefaults"
)

// objectKindLabel maps each kind to the label in the message.
var objectKindLabel = map[ObjectKind]string{
	ObjectTenant:               "Tenant",
	ObjectRunner:               "Runner",
	ObjectVersionProfile:       "JenkinsVersionProfile",
	ObjectProvisioningDefaults: "ProvisioningDefaults",
}

// ObjectActivityEvent returns the activity event for one write to a Tenant,
// a Runner, a JenkinsVersionProfile, or a ProvisioningDefaults object. The
// REST routes and the MCP tools build their event here, so the type and the
// message are the same on each surface. The message holds the kind label
// and the object name only. It holds no spec value, so it holds no
// credential. It holds no actor, because the feed shows Actor beside it.
// The caller sets Actor, Source, Severity, and Cluster.
func ObjectActivityEvent(kind ObjectKind, change AccessChange, name string) activity.Event {
	return activity.Event{
		Type:    string(kind) + "." + string(change),
		Message: objectKindLabel[kind] + " " + name + " " + string(change),
	}
}

// notifyObjectActivity publishes the activity event for an object write
// made through the REST API. Call it only after the write succeeds. An
// empty cluster lets the publisher stamp its own identity.
func (s *Server) notifyObjectActivity(claims *auth.Claims, cluster string, kind ObjectKind, change AccessChange, name string) {
	s.notifyWriteActivity(claims, cluster, ObjectActivityEvent(kind, change, name))
}
