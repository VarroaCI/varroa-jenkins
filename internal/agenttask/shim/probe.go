package shim

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync/atomic"
	"time"
)

// ProbePrefix starts each line of a check of a probe run. The line ends with the
// name of the check and ok or failed. varroactl reads this form.
const ProbePrefix = "varroa-probe: "

const probeTimeout = 15 * time.Second

// probe checks the parts of the image contract that the shim can see, and sends
// one line for each check. It runs before the clone, so a missing git has a line.
func probe(ctx, reports context.Context, cfg Config, rep *reporter, t task, env []string) {
	report := func(name string, ok bool) {
		result := "failed"
		if ok {
			result = "ok"
		}
		rep.output(reports, "stdout", ProbePrefix+name+": "+result+"\n")
	}
	report("trust-bundle", bundleParses(cfg.TrustBundle))
	report("mcp", mcpAnswers(ctx, cfg))
	report("out-dir", writable(cfg.OutDir))
	report("in-dir", writable(cfg.InDir))
	if t.Workspace != nil {
		cmd := exec.CommandContext(ctx, "git", "--version")
		cmd.Env = env
		report("git", cmd.Run() == nil)
	}
	if t.PrivateCanaryHost != "" {
		report("private-host", refused(ctx, newClient(cfg.TrustBundle, probeTimeout), t.PrivateCanaryHost))
	}
}

func bundleParses(path string) bool {
	pem, err := os.ReadFile(path)
	return err == nil && x509.NewCertPool().AppendCertsFromPEM(pem)
}

// mcpAnswers accepts each status, because the check covers only the path to the
// server.
func mcpAnswers(ctx context.Context, cfg Config) bool {
	resp, err := request(ctx, newClient(cfg.TrustBundle, probeTimeout), http.MethodGet, cfg.APIURL+"/mcp", nil)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return true
}

// refused reports whether an https request to host gets no answer from it. Only
// these two results are a refusal: a connection that ends with no byte from the
// far end, and status 502, 503, or 504, which the gateway answers for a host that
// it cannot connect to. Each other result proves that a peer answered, so a TLS
// alert, a plain HTTP answer, and a certificate that does not verify all count.
// The gateway itself answers 403 on a port that no reach entry opens, so the
// check asks no port other than 443, which the documented entry of the canary
// opens.
func refused(ctx context.Context, client *http.Client, host string) bool {
	var answered atomic.Bool
	transport := client.Transport.(*http.Transport).Clone()
	dial := transport.DialContext
	if dial == nil {
		dial = new(net.Dialer).DialContext
	}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &answerConn{Conn: conn, answered: &answered}, nil
	}
	defer transport.CloseIdleConnections()
	watched := *client
	watched.Transport = transport
	resp, err := request(ctx, &watched, http.MethodGet, "https://"+host+"/", nil)
	if err != nil {
		return !answered.Load()
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// answerConn records that the far end sent at least one byte.
type answerConn struct {
	net.Conn
	answered *atomic.Bool
}

func (c *answerConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.answered.Store(true)
	}
	return n, err
}
