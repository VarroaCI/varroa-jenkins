package oauthserver

import (
	"errors"
	"net/http"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// codeCommit runs the code redemption. The managers stage the change in the
// Tx and write nothing. After a library answer of 200, one update at the
// revision of the leader read commits the change. The tokens leave the BFF
// only after that commit.
func (s *Server) codeCommit(w http.ResponseWriter, r *http.Request, tx *store.Tx) {
	ctx := r.Context()
	canonicalForm(r.PostForm, s.canonical)
	buf := newBufferedWriter()
	s.handler.ServeHTTP(buf, r)
	if tx.Fault {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	if buf.status != http.StatusOK {
		buf.copyTo(w)
		return
	}
	rev := tx.Revisions[tx.GrantKey]
	if tx.Grant == nil || tx.Stage.Access == nil || rev == 0 {
		s.log.Error("oauth code redemption without a staged grant", "grant", tx.GrantKey)
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	now := s.now()
	staged := *tx.Grant
	staged.Grant.AuthCodeConsumedAt = tx.Stage.ConsumedAt
	staged.Grant.JWKThumbprint = tx.Stage.JWKThumbprint
	staged.Grant.CertThumbprint = tx.Stage.CertThumbprint
	if tx.Stage.RefreshCurrent != nil {
		staged.Refresh.Current = tx.Stage.RefreshCurrent
		staged.Grant.RefreshTokenExpiresAt = tx.Stage.RefreshExpiresAt
	} else {
		staged.AbsoluteExpiresAt = tx.Stage.Access.ExpiresAt
	}
	store.AddAccessEntry(&staged, *tx.Stage.Access, now)
	outcome, lead, err := s.commit(ctx, tx.GrantKey, rev, tx.Grant, &staged, 0)
	switch {
	case outcome == store.Committed:
		if clientID := tx.Grant.Grant.ClientID; strings.HasPrefix(clientID, "dcr_") {
			s.st.Touch(ctx, clientID, now)
		}
		buf.copyTo(w)
	case outcome == store.Conflict && lead != nil && lead.Grant.RevokedAt != 0:
		oauthError(w, http.StatusBadRequest, "invalid_grant")
	case outcome == store.Conflict && lead != nil && lead.Grant.AuthCodeConsumedAt != 0:
		if rerr := s.st.Revoke(ctx, tx.GrantKey, "code-reuse", ""); rerr != nil {
			s.log.Error("oauth code reuse could not revoke a grant", "grant", tx.GrantKey, "error", rerr)
		}
		oauthError(w, http.StatusBadRequest, "invalid_grant")
	default:
		if err != nil && !errors.Is(err, store.ErrConflict) {
			s.log.Warn("oauth code commit did not complete", "grant", tx.GrantKey, "outcome", int(outcome), "error", err)
		}
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	}
}
