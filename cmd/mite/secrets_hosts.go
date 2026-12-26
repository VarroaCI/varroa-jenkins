package main

import (
	"slices"
	"strings"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
)

// checkHost says whether a lookup may get the credential c for host. It answers nil
// or HostRefused. A lookup that names a live run and no host passes, and so does one
// for a credential with no list. Each other lookup needs a host of the list, because
// a person can write its remote with no build. The comparison ignores the port and
// the case.
func checkHost(c v1alpha1.EngineCredential, lookup, host string, finished bool) *secrets.Error {
	host = hostName(host)
	if lookup == lookupRun && !finished && (host == "" || len(c.AllowedHosts) == 0) {
		return nil
	}
	if host != "" && slices.ContainsFunc(c.AllowedHosts, func(h string) bool { return strings.EqualFold(h, host) }) {
		return nil
	}
	err := secrets.NewError(secrets.ReasonHostRefused)
	err.Field, err.Host = c.ID, host
	return err
}

// hostName answers host in lower case and with no port. Only digits after the last
// colon are a port, so "git.example.org:80@other.example" stays whole and is equal
// to no host of a list.
func hostName(host string) string {
	if i := strings.LastIndexByte(host, ':'); i >= 0 && strings.Trim(host[i+1:], "0123456789") == "" {
		host = host[:i]
	}
	return strings.ToLower(host)
}
