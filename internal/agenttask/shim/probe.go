package shim

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"os/exec"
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
		report("private-host", refused(ctx, cfg, t.PrivateCanaryHost))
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

// refused reports whether neither scheme reaches host. The gateway answers 502,
// 503, or 504 for a host that it cannot connect to. Each other status comes from
// the host. A certificate that does not verify also comes from the host.
func refused(ctx context.Context, cfg Config, host string) bool {
	client := newClient(cfg.TrustBundle, probeTimeout)
	for _, scheme := range []string{"https", "http"} {
		resp, err := request(ctx, client, http.MethodGet, scheme+"://"+host+"/", nil)
		if err != nil {
			var cert *tls.CertificateVerificationError
			if errors.As(err, &cert) {
				return false
			}
			continue
		}
		_ = resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		default:
			return false
		}
	}
	return true
}
