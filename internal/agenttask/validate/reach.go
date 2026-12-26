package validate

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	"golang.org/x/net/publicsuffix"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// ReachHost returns the normalized form of a reach host, or an error when a run
// must not reach it. The normalized form is lower case, has no trailing dot, and
// keeps a leading "*.". A host of o.AllowedInternalHosts passes. Each other host
// needs a last label that is a public suffix of the ICANN list. An exact entry of
// o.AllowedInternalHosts does not allow a wildcard. The same wildcard entry does.
func ReachHost(host string, o Options) (string, error) {
	normalized := normalizeHost(host)
	name := strings.TrimPrefix(normalized, "*.")
	switch {
	case normalized == "*":
		return "", errors.New("a bare * is refused")
	case strings.Contains(name, "*"):
		return "", errors.New("a * is allowed only as the first label")
	}
	if err := checkName(name); err != nil {
		return "", err
	}
	switch {
	case o.DashboardHost != "" && normalized == normalizeHost(o.DashboardHost):
		return "", errors.New("the dashboard host is refused, because each run already reaches it")
	// This check is before the administrator list, so no list entry opens it.
	case WildcardCovers(normalized, normalizeHost(o.DashboardHost)):
		return "", errors.New("the wildcard covers the dashboard host, and each run already reaches that host")
	}
	if err := publicOrAllowed(normalized, o); err != nil {
		return "", err
	}
	return normalized, nil
}

// WorkspaceHost returns the normalized form of the forge host of a workspace, or
// an error when a run must not reach it. It applies the address rule and the
// public suffix rule of ReachHost. A repository URL names one host, so it takes
// no wildcard.
func WorkspaceHost(host string, o Options) (string, error) {
	normalized := normalizeHost(host)
	if err := checkName(normalized); err != nil {
		return "", err
	}
	if err := publicOrAllowed(normalized, o); err != nil {
		return "", err
	}
	return normalized, nil
}

// checkName refuses an address and a name that is not a DNS name.
func checkName(name string) error {
	if net.ParseIP(name) != nil {
		return errors.New("an address is refused")
	}
	if len(validation.IsDNS1123Subdomain(name)) > 0 {
		return errors.New("the host is not a DNS name")
	}
	return nil
}

// publicOrAllowed refuses a normalized host that has no public suffix, unless
// the administrator list names it.
func publicOrAllowed(normalized string, o Options) error {
	if hostAllowed(normalized, o) {
		return nil
	}
	labels := strings.Split(strings.TrimPrefix(normalized, "*."), ".")
	if len(labels) < 2 {
		return errors.New("a host with one label is refused")
	}
	// The check takes the last label alone. The whole name gives a private
	// suffix for a host such as bucket.s3.amazonaws.com, which is public.
	if _, icann := publicsuffix.PublicSuffix(labels[len(labels)-1]); !icann {
		return errors.New("the host has no public suffix, and the administrator does not allow it")
	}
	return nil
}

// normalizeHost returns the lower-case host with no trailing dot.
func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// WildcardCovers reports whether pattern is a wildcard that matches host. A
// leading "*." matches exactly one label. Both arguments are normalized.
func WildcardCovers(pattern, host string) bool {
	base, wildcard := strings.CutPrefix(pattern, "*.")
	_, parent, ok := strings.Cut(host, ".")
	return wildcard && ok && parent == base
}

// hostAllowed reports whether the administrator list names a normalized host.
// A wildcard passes only when the list holds the same wildcard.
func hostAllowed(normalized string, o Options) bool {
	return slices.ContainsFunc(o.AllowedInternalHosts, func(h string) bool { return normalizeHost(h) == normalized })
}

// hostPort is the key of one egress rule. The sandbox runtime refuses two
// rules with the same key.
type hostPort struct {
	host string
	port int32
}

// checkReach adds each problem of the reach entries. A port of 0 counts as 443,
// because a write route checks a body before the CRD default applies.
func checkReach(add func(field, format string, args ...any), reach []v1alpha1.AgentTaskReach, workspaceHost string, o Options) {
	first := map[hostPort]int{}
	for i, r := range reach {
		field := fmt.Sprintf("reach[%d]", i)
		if strings.HasPrefix(r.Env, reservedEnvPrefix) {
			add(field+".env", "the env name %q of the reach entry %q has the reserved prefix %s", r.Env, r.Host, reservedEnvPrefix)
		}
		if r.Passthrough && r.Credential != nil {
			add(field+".credential", "the passthrough reach entry %q must not hold a credential", r.Host)
		}
		if c := r.Credential; c != nil && (c.SecretRef != nil) == (c.EngineCredential != "") {
			add(field+".credential", "the credential of the reach entry %q needs exactly one of secretRef and engineCredential", r.Host)
		}
		host, err := ReachHost(r.Host, o)
		if err != nil {
			add(field+".host", "the reach entry %q: %v", r.Host, err)
			continue
		}
		if r.Scheme == "http" && !hostAllowed(host, o) {
			add(field+".scheme", "the reach entry %q must use https, because the administrator list does not name it", r.Host)
		}
		key := hostPort{host: host, port: r.Port}
		if key.port == 0 {
			key.port = defaultPort
		}
		if j, ok := first[key]; ok {
			add(field+".host", "the reach entry %q repeats the host and port of reach[%d]", r.Host, j)
			continue
		}
		first[key] = i
		if workspaceHost != "" && key == (hostPort{host: workspaceHost, port: defaultPort}) {
			add(field+".host", "the reach entry %q repeats the forge host of the workspace", r.Host)
		}
		if key.port == defaultPort && WildcardCovers(host, workspaceHost) {
			add(field+".host", "the wildcard reach entry %q covers the forge host of the workspace", r.Host)
		}
	}
}
