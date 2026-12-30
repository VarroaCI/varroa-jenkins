package provider

import (
	"errors"
	"fmt"
	"net/http"
)

// redirectError reports a refused redirect. It holds only the host of the new
// address, because the rest of the address can hold a credential.
type redirectError struct{ host string }

func (e *redirectError) Error() string {
	return fmt.Sprintf("the redirect to host %q is refused; baseURL must be the final address", e.host)
}

// Do sends one model call and follows no redirect, whatever the rule of client is.
// A followed redirect takes the conversation, and a key header that net/http does not
// know, to another host. The text of an error goes through key.Redact.
func Do(client *http.Client, req *http.Request, key Key) (*http.Response, error) {
	c := *client
	c.CheckRedirect = func(next *http.Request, _ []*http.Request) error {
		return &redirectError{host: next.URL.Host}
	}
	resp, err := c.Do(req)
	if err == nil {
		return resp, nil
	}
	// The error of the client holds the whole address of a refused redirect.
	var redirect *redirectError
	if errors.As(err, &redirect) {
		err = redirect
	}
	return nil, errors.New(key.Redact(err.Error()))
}
