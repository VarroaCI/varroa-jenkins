package oauthserver

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/luikyv/go-oidc/pkg/goidc"

	"github.com/varroaci/varroa-jenkins/internal/oauthserver/store"
)

// A callback ID of another form than sessionID makes reads no request: a
// NATS wildcard in the ID would read the newest request of any ID.
func TestCallbackRequestID(t *testing.T) {
	st := newTestStore(t, store.Config{})
	s := authorizeServerOn(t, st)
	adminPutRequest(t, st, adminTestID, adminPending(), goidc.StatusPending)
	// The store holds this key, so only the ID pattern refuses it.
	adminPutRequest(t, st, "ABCDEFGHIJKLMNOPQRSTUVWXYZ", adminPending(), goidc.StatusPending)
	mux := http.NewServeMux()
	s.Register(mux)
	for _, id := range []string{"*", ">", "ABCDEFGHIJKLMNOPQRSTUVWXYZ", adminTestID + "a"} {
		r := httptest.NewRequest(http.MethodGet, pathAuthorize+"/"+id, http.NoBody)
		r.AddCookie(&http.Cookie{Name: bindingCookiePrefix + id, Value: "binding"})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/oauth/error?code=request_expired" {
			t.Fatalf("callback %q = %d %q, want 302 to request_expired", id, w.Code, w.Header().Get("Location"))
		}
	}
	// The stored request still reaches its own callback.
	r := httptest.NewRequest(http.MethodGet, pathAuthorize+"/"+adminTestID, http.NoBody)
	r.AddCookie(&http.Cookie{Name: bindingCookiePrefix + adminTestID, Value: "binding"})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Header().Get("Location") != "/oauth/consent?request="+adminTestID {
		t.Fatalf("callback of the stored request = %d %q, want the consent page", w.Code, w.Header().Get("Location"))
	}
}
