package forge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// callTimeout bounds one forge call, including its body read.
const callTimeout = 15 * time.Second

// maxMetaBody caps the JSON that a metadata call decodes.
const maxMetaBody = 1 << 20

// errAnswer reports an answer that the HTTP client cannot read to the end of its
// headers. The text is fixed.
var errAnswer = errors.New("the forge sent no usable answer")

// refuseIP reports whether the operator must not dial ip. Only global
// unicast addresses pass, so loopback, link-local, group, and
// unspecified addresses are refused.
func refuseIP(ip net.IP) bool { return !ip.IsGlobalUnicast() }

// dialControl runs after DNS resolution and before each connect. It refuses
// a connection to a non-global address, so a forge name that resolves to a
// local address never reaches the socket. Loopback, link-local, group, and
// unspecified addresses are refused; private ranges are allowed by design, so
// a self-hosted forge on a LAN address is reachable.
func dialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("forge dial address: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("forge dial to a non-IP address refused")
	}
	if refuseIP(ip) {
		return fmt.Errorf("forge dial to %s refused", ip)
	}
	return nil
}

// CheckHost resolves the host of a forge and returns the address that a git
// command must use. It applies the rule of dialControl to every address of the
// name, so one refused address refuses the host.
func CheckHost(ctx context.Context, host string) (netip.Addr, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("resolve forge host %q: %w", host, err)
	}
	return checkAddrs(addrs)
}

func checkAddrs(addrs []netip.Addr) (netip.Addr, error) {
	for _, a := range addrs {
		if a.Zone() != "" || refuseIP(net.IP(a.Unmap().AsSlice())) {
			return netip.Addr{}, fmt.Errorf("forge address %s refused", a)
		}
	}
	if len(addrs) == 0 {
		return netip.Addr{}, fmt.Errorf("the forge host has no address")
	}
	return addrs[0].Unmap(), nil
}

// NewHTTPClient returns the client that the operator uses for every forge
// call. It refuses non-global addresses, follows no redirect, and times out
// each call after 15 seconds.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Timeout: callTimeout,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: callTimeout,
				Control: dialControl,
			}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(next *http.Request, _ []*http.Request) error {
			return &redirectError{host: next.URL.Host}
		},
	}
}

// redirectError is an ErrRedirect that names the host of the new address. The rest of
// the address stays out, because a forge can copy the credential into it.
type redirectError struct{ host string }

func (e *redirectError) Error() string {
	return fmt.Sprintf("%v: the new address is on host %q", ErrRedirect, e.host)
}

func (e *redirectError) Unwrap() error { return ErrRedirect }

// clientError returns the error of an HTTP client without the text that the forge sent.
// The client puts the whole redirect address into its error, and it quotes an answer
// that it cannot read. answered reports that the forge sent at least one byte.
func clientError(err error, answered bool) error {
	var redirect *redirectError
	if errors.As(err, &redirect) {
		return redirect
	}
	if !answered {
		return err
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return fmt.Errorf("%w: %w", errAnswer, cause)
		}
	}
	return errAnswer
}

// cancelBody ties the call's context cancel function to the response body,
// so the call's deadline lasts until the caller closes the body.
type cancelBody struct {
	body   io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelBody) Read(p []byte) (int, error) { return c.body.Read(p) }

func (c *cancelBody) Close() error {
	err := c.body.Close()
	c.cancel()
	return err
}
