package oauthserver

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/luikyv/go-oidc/pkg/goidc"
)

func TestErrorRedirect(t *testing.T) {
	// The 30 error codes of go-oidc v0.25.0 pkg/goidc/error.go and their D6
	// page codes.
	codes := map[goidc.ErrorCode]string{
		goidc.ErrorCodeAccessDenied:             "server_error",
		goidc.ErrorCodeInvalidClient:            "invalid_client",
		goidc.ErrorCodeInvalidGrant:             "server_error",
		goidc.ErrorCodeInvalidRequest:           "invalid_request",
		goidc.ErrorCodeInvalidCredentialRequest: "server_error",
		goidc.ErrorCodeUnauthorizedClient:       "server_error",
		goidc.ErrorCodeInvalidScope:             "server_error",
		goidc.ErrorCodeInvalidAuthDetails:       "server_error",
		goidc.ErrorCodeUnsupportedGrantType:     "server_error",
		goidc.ErrorCodeInvalidRequestObject:     "server_error",
		goidc.ErrorCodeInvalidToken:             "server_error",
		goidc.ErrorCodeInternalError:            "server_error",
		goidc.ErrorCodeInvalidTarget:            "server_error",
		goidc.ErrorCodeInvalidRedirectURI:       "invalid_redirect_uri",
		goidc.ErrorCodeInvalidClientMetadata:    "server_error",
		goidc.ErrorCodeRequestURINotSupported:   "server_error",
		goidc.ErrorCodeLoginRequired:            "server_error",
		goidc.ErrorCodeAuthPending:              "server_error",
		goidc.ErrorCodeSlowDown:                 "server_error",
		goidc.ErrorCodeExpiredToken:             "server_error",
		goidc.ErrorCodeMissingUserCode:          "server_error",
		goidc.ErrorCodeInvalidUserCode:          "server_error",
		goidc.ErrorCodeInvalidBindingMessage:    "server_error",
		goidc.ErrorCodeUnknownUserID:            "server_error",
		goidc.ErrorCodeTransactionFailed:        "server_error",
		goidc.ErrorCodeExpiredLoginHintToken:    "server_error",
		goidc.ErrorCodeInvalidTrustAnchor:       "server_error",
		goidc.ErrorCodeInvalidTrustChain:        "server_error",
		goidc.ErrorCodeInvalidMetadata:          "server_error",
		goidc.ErrorCodeInvalidTransactionID:     "server_error",
	}
	if len(codes) != 30 {
		t.Fatalf("codes = %d, want the 30 library codes", len(codes))
	}
	render := func(t *testing.T, err error) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/oauth/authorize?client_id=%3Cscript%3E&state=evil", nil)
		if rerr := renderError(w, r, err); rerr != nil {
			t.Fatalf("renderError: %v", rerr)
		}
		return w
	}
	check := func(t *testing.T, w *httptest.ResponseRecorder, page string) {
		t.Helper()
		if w.Code != http.StatusFound {
			t.Fatalf("status = %d, want 302", w.Code)
		}
		if got := w.Header().Get("Location"); got != "/oauth/error?code="+page {
			t.Fatalf("Location = %q, want the page code %s and no request text", got, page)
		}
		if w.Body.Len() != 0 {
			t.Fatalf("body = %q, want empty", w.Body.String())
		}
	}
	for code, page := range codes {
		t.Run(string(code), func(t *testing.T) {
			err := goidc.WrapError(code, "description from <script>", errors.New("cause"))
			check(t, render(t, fmt.Errorf("wrapped: %w", err)), page)
		})
	}
	t.Run("unknown code", func(t *testing.T) {
		check(t, render(t, goidc.NewError("not_a_code", "x")), "server_error")
	})
	t.Run("plain error", func(t *testing.T) {
		check(t, render(t, errors.New("plain")), "server_error")
	})
}
