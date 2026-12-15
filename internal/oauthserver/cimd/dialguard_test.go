package cimd

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeDNS answers each A query with v4 and each AAAA query with v6. It
// speaks the stream form of DNS over a pipe, so no test reaches the
// network. It records each name that it gets.
type fakeDNS struct {
	v4, v6 []netip.Addr

	mu    sync.Mutex
	names []string
}

func (d *fakeDNS) resolver() *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go d.serve(server)
		return client, nil
	}}
}

func (d *fakeDNS) queried() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.names...)
}

func (d *fakeDNS) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	for {
		var n [2]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return
		}
		msg := make([]byte, binary.BigEndian.Uint16(n[:]))
		if _, err := io.ReadFull(c, msg); err != nil {
			return
		}
		resp := d.answer(msg)
		if resp == nil {
			return
		}
		if _, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(resp))), resp...)); err != nil {
			return
		}
	}
}

// answer builds the answer of one query: the header with the ID of the
// query, the question, and one record for each address of the type.
func (d *fakeDNS) answer(q []byte) []byte {
	if len(q) < 12 {
		return nil
	}
	i := 12
	var labels []string
	for i < len(q) && q[i] != 0 {
		l := int(q[i])
		if i+1+l > len(q) {
			return nil
		}
		labels = append(labels, string(q[i+1:i+1+l]))
		i += 1 + l
	}
	i++
	if i+4 > len(q) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(q[i:])
	question := q[12 : i+4]
	d.mu.Lock()
	d.names = append(d.names, strings.Join(labels, ".")+".")
	d.mu.Unlock()
	var addrs []netip.Addr
	switch qtype {
	case 1:
		addrs = d.v4
	case 28:
		addrs = d.v6
	}
	out := make([]byte, 12, 512)
	copy(out, q[:2])
	binary.BigEndian.PutUint16(out[2:], 0x8180)
	binary.BigEndian.PutUint16(out[4:], 1)
	binary.BigEndian.PutUint16(out[6:], uint16(len(addrs)))
	out = append(out, question...)
	for _, a := range addrs {
		b := a.AsSlice()
		out = append(out, 0xc0, 0x0c)
		out = binary.BigEndian.AppendUint16(out, qtype)
		out = binary.BigEndian.AppendUint16(out, 1)
		out = binary.BigEndian.AppendUint32(out, 60)
		out = binary.BigEndian.AppendUint16(out, uint16(len(b)))
		out = append(out, b...)
	}
	return out
}

func addrs(list ...string) []netip.Addr {
	out := make([]netip.Addr, 0, len(list))
	for _, a := range list {
		out = append(out, netip.MustParseAddr(a))
	}
	return out
}

// errNoNetwork stops a test dial that the guard allows, so no test connects
// to a public address.
var errNoNetwork = errors.New("test: no network")

func TestDialGuard(t *testing.T) {
	g := newGuard([]netip.Prefix{
		netip.MustParsePrefix("198.51.99.0/24"),
		netip.MustParsePrefix("2606:4700:90::/48"),
		netip.MustParsePrefix("::ffff:203.0.112.0/120"),
	})

	t.Run("each deny-list address is refused", func(t *testing.T) {
		for _, a := range []string{
			// IPv4 ranges of D14, first and last address where it matters.
			"0.0.0.0", "0.255.255.255", "10.0.0.1", "10.255.255.255", "100.64.0.1", "100.127.255.255",
			"127.0.0.1", "127.255.255.254", "169.254.0.1", "169.254.169.254", "172.16.0.1", "172.31.255.255",
			"192.0.0.1", "192.0.2.1", "192.31.196.1", "192.52.193.1", "192.88.99.1", "192.168.0.1",
			"192.168.255.255", "192.175.48.1", "198.18.0.1", "198.19.255.255", "198.51.100.1",
			"203.0.113.1", "224.0.0.1", "239.255.255.255", "240.0.0.1", "255.255.255.255",
			// IPv6 outside 2000::/3.
			"::", "::1", "::10.0.0.1", "64:ff9b::a00:1", "64:ff9b:1::1", "100::1", "fc00::1",
			"fd00:ec2::254", "fe80::1", "fe80::1%eth0", "ff02::1", "5f00::1", "1fff:ffff::1", "4000::1",
			// IPv6 ranges inside 2000::/3.
			"2001::1", "2001:2::1", "2001:20::1", "2001:1ff:ffff::1", "2001:db8::1", "2002::1", "3fff::1",
			// IPv4-mapped IPv6 is checked as IPv4.
			"::ffff:10.0.0.1", "::ffff:127.0.0.1", "::ffff:169.254.169.254", "::ffff:192.168.1.5",
			// The deployment ranges.
			"198.51.99.7", "2606:4700:90::1", "203.0.112.9", "::ffff:198.51.99.7",
		} {
			addr := net.JoinHostPort(a, "443")
			if err := g.control("tcp", addr, nil); !errors.Is(err, errDenied) {
				t.Errorf("%s: err %v, want a refusal", addr, err)
			}
		}
	})

	t.Run("public addresses on 443 pass", func(t *testing.T) {
		for _, a := range []string{"8.8.8.8", "93.184.215.14", "198.51.101.1", "203.0.114.1", "::ffff:8.8.8.8", "2606:4700::1111", "2a00:1450::1", "2001:200::1"} {
			addr := net.JoinHostPort(a, "443")
			if err := g.control("tcp", addr, nil); err != nil {
				t.Errorf("%s: err %v, want a pass", addr, err)
			}
		}
	})

	t.Run("a port other than 443 is refused", func(t *testing.T) {
		for _, addr := range []string{"8.8.8.8:80", "8.8.8.8:8443", "8.8.8.8:4430", "[2606:4700::1111]:22"} {
			if err := g.control("tcp", addr, nil); !errors.Is(err, errDenied) {
				t.Errorf("%s: err %v, want a refusal", addr, err)
			}
		}
	})

	t.Run("a network other than TCP is refused", func(t *testing.T) {
		if err := g.control("udp", "8.8.8.8:443", nil); !errors.Is(err, errDenied) {
			t.Fatalf("udp: err %v, want a refusal", err)
		}
	})

	t.Run("each address that the dialer tries is checked", func(t *testing.T) {
		dns := &fakeDNS{v4: addrs("8.8.8.8", "192.168.1.5")}
		var (
			mu   sync.Mutex
			seen = map[string]error{}
		)
		d := &net.Dialer{Resolver: dns.resolver(), Control: func(network, address string, c syscall.RawConn) error {
			err := g.control(network, address, c)
			mu.Lock()
			seen[address] = err
			mu.Unlock()
			if err == nil {
				return errNoNetwork
			}
			return err
		}}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := d.DialContext(ctx, "tcp", "two.example:443"); err == nil {
			t.Fatal("the dial succeeded")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 || seen["8.8.8.8:443"] != nil || !errors.Is(seen["192.168.1.5:443"], errDenied) {
			t.Fatalf("checked %v; want 8.8.8.8 passed and 192.168.1.5 refused", seen)
		}
	})

	t.Run("the fetch dialer checks the resolved address and sends an absolute name", func(t *testing.T) {
		for _, c := range []struct {
			name string
			dns  *fakeDNS
		}{
			{"a private IPv4 answer", &fakeDNS{v4: addrs("10.0.0.1")}},
			{"the metadata address", &fakeDNS{v4: addrs("169.254.169.254")}},
			{"a loopback IPv6 answer", &fakeDNS{v6: addrs("::1")}},
			{"a mapped answer", &fakeDNS{v6: addrs("::ffff:10.0.0.1")}},
			{"a deployment range", &fakeDNS{v4: addrs("198.51.99.7")}},
		} {
			t.Run(c.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, err := g.dialer(c.dns.resolver())(ctx, "tcp", "rebind.example:443")
				if !errors.Is(err, errDenied) {
					t.Fatalf("err %v, want a refusal of the guard", err)
				}
				q := c.dns.queried()
				if len(q) == 0 {
					t.Fatal("the dialer sent no DNS query")
				}
				for _, n := range q {
					if n != "rebind.example." {
						t.Fatalf("queried %v; want only the absolute name rebind.example.", q)
					}
				}
			})
		}
	})

	t.Run("a host name goes to DNS as an absolute name", func(t *testing.T) {
		for in, want := range map[string]string{
			"a.example:443":  "a.example.:443",
			"a.example.:443": "a.example.:443",
			"10.0.0.1:443":   "10.0.0.1:443",
			"[::1]:443":      "[::1]:443",
			"no-port":        "no-port",
		} {
			if got := absoluteAddress(in); got != want {
				t.Errorf("absoluteAddress(%q) = %q, want %q", in, got, want)
			}
		}
	})

	t.Run("an IP literal reaches the guard with no DNS", func(t *testing.T) {
		dns := &fakeDNS{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "10.0.0.1:443"} {
			if _, err := g.dialer(dns.resolver())(ctx, "tcp", addr); !errors.Is(err, errDenied) {
				t.Fatalf("%s: err %v, want a refusal", addr, err)
			}
		}
		if n := dns.queried(); len(n) != 0 {
			t.Fatalf("queried %v, want no DNS query", n)
		}
	})
}
