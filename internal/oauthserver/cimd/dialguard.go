package cimd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"syscall"
)

// errDenied is the error of each dial that the guard refuses.
var errDenied = errors.New("cimd: dial refused")

// deniedV4 holds the IPv4 ranges of the IANA special-purpose registry that
// the fetch never dials (D14). 240.0.0.0/4 holds 255.255.255.255.
var deniedV4 = prefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.31.196.0/24", "192.52.193.0/24",
	"192.88.99.0/24", "192.168.0.0/16", "192.175.48.0/24", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
)

// globalV6 is the IPv6 global unicast range. The guard refuses each IPv6
// address outside it: the unspecified and loopback addresses, NAT64,
// IPv4-compatible forms, unique local, link-local, ff00::/8, and the rest.
var globalV6 = netip.MustParsePrefix("2000::/3")

// deniedV6 holds the ranges inside 2000::/3 that the fetch never dials:
// 2001::/23 (Teredo, benchmark, ORCHIDv2), documentation, 6to4, and
// 3fff::/20.
var deniedV6 = prefixes("2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20")

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(list))
	for _, p := range list {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}

// guard refuses each dial of the fetch to a port other than 443 or to a
// denied address. It runs as the Control function of the dialer, after DNS,
// for each address that the dialer tries, so it checks the address that the
// connection really uses.
type guard struct {
	denied []netip.Prefix
}

// newGuard makes a guard with the deployment ranges of deniedCidrs. An
// IPv4-mapped IPv6 range becomes its IPv4 range, because the guard checks
// a mapped address as IPv4.
func newGuard(deniedCIDRs []netip.Prefix) *guard {
	g := &guard{}
	for _, p := range deniedCIDRs {
		if a := p.Addr(); a.Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
		}
		g.denied = append(g.denied, p.Masked())
	}
	return g
}

// control is the Control function of net.Dialer. address is the IP address
// and the port of one connection attempt.
func (g *guard) control(network, address string, _ syscall.RawConn) error {
	if !strings.HasPrefix(network, "tcp") {
		return fmt.Errorf("%w: network %s", errDenied, network)
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: %w", errDenied, err)
	}
	if port != "443" {
		return fmt.Errorf("%w: port %s", errDenied, port)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: %w", errDenied, err)
	}
	if !g.allowed(ip) {
		return fmt.Errorf("%w: address %s", errDenied, ip)
	}
	return nil
}

// allowed reports whether the fetch may dial ip. It checks an IPv4-mapped
// IPv6 address as IPv4.
func (g *guard) allowed(ip netip.Addr) bool {
	ip = ip.WithZone("").Unmap()
	if ip.Is4() {
		if containsAny(deniedV4, ip) {
			return false
		}
	} else if !globalV6.Contains(ip) || containsAny(deniedV6, ip) {
		return false
	}
	return !containsAny(g.denied, ip)
}

func containsAny(list []netip.Prefix, ip netip.Addr) bool {
	for _, p := range list {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// dialer gives the DialContext function of the fetch transport. It sends
// each host name to DNS as an absolute name, so the search domains of the
// pod do not apply, and it dials through the guard.
func (g *guard) dialer(resolver *net.Resolver) func(ctx context.Context, network, address string) (net.Conn, error) {
	d := &net.Dialer{Control: g.control, Resolver: resolver, Timeout: fetchTimeout}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		return d.DialContext(ctx, network, absoluteAddress(address))
	}
}

// absoluteAddress gives address with a final dot on its host name, so DNS
// reads the name as absolute. An IP address, a name with a final dot, and an
// address that does not parse stay the same.
func absoluteAddress(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	if _, err := netip.ParseAddr(host); err == nil || strings.HasSuffix(host, ".") {
		return address
	}
	return net.JoinHostPort(host+".", port)
}
