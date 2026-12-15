package oauthserver

import (
	"net/http"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// revoke runs the revoke route. The managers act as lookups only: they
// rotate nothing and start no reuse rule. The library checks the client and
// revokes the grant with the reason client. A revocation whose last round
// conflicts leaves the grant unchanged and answers 503, so the client
// repeats the request.
func (s *Server) revoke(w http.ResponseWriter, r *http.Request, tx *store.Tx) {
	buf := newBufferedWriter()
	s.handler.ServeHTTP(buf, r)
	if tx.RevokeFailed || tx.Fault {
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	buf.copyTo(w)
}
