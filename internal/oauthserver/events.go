package oauthserver

import (
	"slices"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/api/activity"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// SetEvents sets the grant hooks of the store. The store runs a hook only
// for the write that commits, so each revocation and each new grant gives
// one message and one event, on each path: the grant routes, the user and
// client deletes, the User delete handler, the revoke route, and the code
// and refresh reuse checks. A revocation publishes {"grantId":"<id>"} on
// bus.OAuthRevokedSubject, so each replica drops its cached tokens of the
// grant, and writes an oauth.grant.revoked event. A new grant writes an
// oauth.grant.created event. A nil sink writes no event. A failed publish
// logs one Warn line: a replica then keeps a cached token until its cache
// entry ends.
func (s *Server) SetEvents(sink activity.EventSink, publish func(subject string, data []byte) error) {
	s.st.Revoked = func(rec *store.GrantRecord, actor string) {
		if publish != nil {
			if err := publish(bus.OAuthRevokedSubject, []byte(`{"grantId":"`+rec.Grant.ID+`"}`)); err != nil {
				s.log.Warn("oauth revocation message not sent", "grant", rec.Grant.ID, "error", err)
			}
		}
		if sink != nil {
			sink.Publish(revokedEvent(rec, actor))
		}
	}
	s.st.Created = func(rec *store.GrantRecord, actor string) {
		if sink != nil {
			sink.Publish(createdEvent(rec, actor))
		}
	}
}

// clientNameOf is the client name of a grant, or its client ID when the
// snapshot holds no name.
func clientNameOf(rec *store.GrantRecord) string {
	if rec.Client.Name != "" {
		return rec.Client.Name
	}
	return rec.Grant.ClientID
}

// revokedEvent is the oauth.grant.revoked event of a committed revocation.
// An empty actor is a revocation that Varroa made. A revocation by another
// account than the owner names the owner.
func revokedEvent(rec *store.GrantRecord, actor string) activity.Event {
	e := activity.Event{
		Type:     activity.OAuthGrantRevokedType,
		Severity: "info",
		Reason:   rec.RevokedReason,
		Source:   "api",
		Message:  "Varroa revoked the access of " + clientNameOf(rec),
	}
	if actor != "" {
		e.Source = "user"
		e.Actor = actor
		e.Message = actor + " revoked the access of " + clientNameOf(rec)
		if actor != rec.Owner {
			e.Message += " for " + rec.Owner
		}
	}
	return e
}

// createdEvent is the oauth.grant.created event of a new grant.
func createdEvent(rec *store.GrantRecord, actor string) activity.Event {
	access := "read only"
	if slices.Contains(strings.Fields(rec.Grant.Scopes), "mcp:write") {
		access = "read and change"
	}
	return activity.Event{
		Type:     activity.OAuthGrantCreatedType,
		Severity: "info",
		Source:   "user",
		Actor:    actor,
		Message:  actor + " connected " + clientNameOf(rec) + " (" + access + ")",
	}
}
