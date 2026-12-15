package oauthserver

import (
	"errors"
	"net/http"

	"github.com/luikyv/go-oidc/pkg/goidc"
)

// errorPageCodes maps the library error codes that keep their own page code.
// Each other library code, an unknown code, and a plain error give
// server_error.
var errorPageCodes = map[goidc.ErrorCode]string{
	goidc.ErrorCodeInvalidClient:      "invalid_client",
	goidc.ErrorCodeInvalidRedirectURI: "invalid_redirect_uri",
	goidc.ErrorCodeInvalidRequest:     "invalid_request",
}

// renderError answers each library error that cannot go back to the client
// with a redirect to the dashboard error page. No text of the request
// reaches the page, and the answer has no body.
func renderError(w http.ResponseWriter, _ *http.Request, err error) error {
	page := "server_error"
	var gerr goidc.Error
	if errors.As(err, &gerr) {
		if c, ok := errorPageCodes[gerr.Code]; ok {
			page = c
		}
	}
	errorPage(w, page)
	return nil
}

// errorPage redirects to the dashboard error page with a fixed code. The
// answer has no body.
func errorPage(w http.ResponseWriter, code string) {
	w.Header().Set("Location", "/oauth/error?code="+code)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusFound)
}
