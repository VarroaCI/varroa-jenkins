package mite

import (
	"encoding/json"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

// secretNameMaxBytes bounds the name in a secret event. A script writes the name
// of a role, so its length has no other bound.
const secretNameMaxBytes = 256

// secretUnknownReason names a refusal that is not in the reason table, which has a
// text for each reason.
const secretUnknownReason = "Unknown"

// OnSecretEvent publishes the activity event of one read of the secrets engine, or
// of its refusal. The tenant is the one that the placement gives for the item. The
// event of an item that this controller does not host is dropped, so a cell cannot
// write into the feed of another tenant.
//
// The text of the event comes from this function alone. A name, a known reason, and
// a known claim are the only parts of evt in it.
func (h *BusHandler) OnSecretEvent(name, ns string, evt *mitev1.SecretEvent) {
	secretName := cleanSecretName(evt.SecretName)
	if secretName == "" || (evt.Type != activity.SecretReadType && evt.Type != activity.SecretRefusedType) {
		return
	}
	tenant, known := h.identityTenant(ns, name, evt.ItemPath)
	if tenant == "" {
		h.log().Warn("a secret event names an item of no tenant of the controller, publishing nothing",
			"controller", ns+"/"+name, "type", evt.Type, "placement_known", known)
		return
	}

	e := activity.Event{
		Timestamp:   time.Now().UTC(),
		Type:        evt.Type,
		Source:      "jenkins",
		Controller:  name,
		Namespace:   ns,
		Cluster:     h.cluster,
		ItemPath:    evt.ItemPath,
		BuildNumber: evt.BuildNumber,
		Tenant:      activity.PipelinesTenant(tenant),
		SecretName:  secretName,
		Severity:    "info",
		Message:     "The secrets engine gave " + secretName + ".",
	}
	if evt.Type == activity.SecretRefusedType {
		e.Severity = "warning"
		e.Reason = secretUnknownReason
		if secrets.NewError(secrets.Reason(evt.Reason)).Text() != "" {
			e.Reason = evt.Reason
		}
		e.Message = "The read of " + secretName + " failed: " + e.Reason
		if claim := secrets.KnownClaim(evt.Claim); claim != "" {
			e.Message += " (" + claim + ")"
		}
		e.Message += "."
	}
	if h.activityPub != nil {
		h.activityPub.Publish(e)
		return
	}
	if h.conn == nil {
		return
	}
	data, err := json.Marshal(e)
	if err != nil {
		h.log().Error("marshal secret event failed", "error", err)
		return
	}
	_ = h.conn.Publish(bus.ActivitySubject(h.cluster, ns, name), data)
}

// cleanSecretName drops each control character and cuts the name to
// secretNameMaxBytes at a character border.
func cleanSecretName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, "")))
	if len(name) <= secretNameMaxBytes {
		return name
	}
	cut := secretNameMaxBytes
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut]
}
