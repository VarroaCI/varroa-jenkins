package bundle

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/metric/noop"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/oci"
)

// itemReads answers a lookup by namespace. An absent key is a Kubernetes
// NotFound error.
type itemReads map[string]any

func (r itemReads) GetCatalogItemCRD(_ context.Context, name, namespace string) (*v1alpha1.CatalogItem, error) {
	switch answer := r[namespace].(type) {
	case *v1alpha1.CatalogItem:
		return answer, nil
	case error:
		return nil, answer
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "catalogitems"}, name)
}

// TestCompose_FailedItemReadIsNotAMissingItem pins that only an absent item is
// missing, and that a failed local read does not fall back.
func TestCompose_FailedItemReadIsNotAMissingItem(t *testing.T) {
	fault := errors.New("etcdserver: request timed out")
	item := jcascItem("marker: operator\n")
	for name, tt := range map[string]struct {
		reads           itemReads
		input           v1alpha1.ComposedInput
		missing, faults int
	}{
		"absent":                  {itemReads{}, itemRef("theme"), 1, 0},
		"absent explicit":         {itemReads{}, explicitRef("styles", "other"), 1, 0},
		"failed local read":       {itemReads{"ns": fault, "op-ns": item}, itemRef("theme"), 0, 1},
		"failed fallback read":    {itemReads{"op-ns": fault}, itemRef("theme"), 0, 1},
		"failed explicit read":    {itemReads{"other": fault}, explicitRef("theme", "other"), 0, 1},
		"absent local, fall back": {itemReads{"op-ns": item}, itemRef("theme"), 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &v1alpha1.ComposedBundleSpec{Inputs: []v1alpha1.ComposedInput{tt.input}}
			result, err := NewComposer(tt.reads, nil, "", "op-ns").Compose(context.Background(), "ns", spec, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Missing) != tt.missing || len(result.Faults) != tt.faults || len(result.Errors) != 0 {
				t.Errorf("missing = %q, faults = %q, errors = %q, want %d missing and %d faults",
					result.Missing, result.Faults, result.Errors, tt.missing, tt.faults)
			}
		})
	}
}

// TestCompose_WrongGitInputIsAnError pins that a definite answer about a git
// input is an error, never a fault.
func TestCompose_WrongGitInputIsAnError(t *testing.T) {
	remote, commit := newBareFixture(t)
	commit("README.md", "no bundle here")
	resolver := NewResolver(noop.NewMeterProvider(), t.TempDir())
	resolver.Cloner().AllowLocalTransportForTest()
	for name, src := range map[string]v1alpha1.GitBundleSource{
		"absent revision": {RepoURL: remote, Path: ".", Revision: "no-such-branch"},
		"wrong transport": {RepoURL: "http://example.com/repo.git", Path: ".", Revision: "main"},
		"no bundle.yaml":  {RepoURL: remote, Path: "no-such-dir"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := &v1alpha1.ComposedBundleSpec{Inputs: []v1alpha1.ComposedInput{{GitSource: &src}}}
			result, err := NewComposer(itemReads{}, resolver, t.TempDir(), "").Compose(context.Background(), "ns", spec, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Errors) != 1 || len(result.Faults) != 0 {
				t.Errorf("errors = %q, faults = %q, want one error", result.Errors, result.Faults)
			}
		})
	}
}

// brokenStream gives its bytes and then a transport error.
type brokenStream struct{ r io.Reader }

func (b brokenStream) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// TestExtractLayer_BrokenDownloadIsAFault pins that a broken download is a
// fault, and that a complete layer with wrong bytes is not.
func TestExtractLayer_BrokenDownloadIsAFault(t *testing.T) {
	var layer bytes.Buffer
	gz := gzip.NewWriter(&layer)
	if _, err := gz.Write([]byte(strings.Repeat("x", 4096))); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	half := layer.Bytes()[:layer.Len()/2]
	if err := extractLayer(brokenStream{bytes.NewReader(half)}, t.TempDir()); !errors.Is(err, errInputFault) {
		t.Errorf("broken download: %v, want a fault", err)
	}
	for name, body := range map[string][]byte{"cut layer": half, "no gzip": []byte("plain text"), "no tar": layer.Bytes()} {
		if err := extractLayer(bytes.NewReader(body), t.TempDir()); err == nil || errors.Is(err, errInputFault) {
			t.Errorf("%s: %v, want an error that is no fault", name, err)
		}
	}
}

// TestInputFault_PartsTheRegistryErrors pins which errors of a registry are a
// verdict on the artifact.
func TestInputFault_PartsTheRegistryErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/absent") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		if strings.HasSuffix(r.URL.Path, "/page") {
			w.Header().Set("Content-Type", "text/html")
		}
		_, _ = w.Write([]byte("not a manifest"))
	}))
	defer srv.Close()
	ref := srv.Listener.Addr().String() + "/repo:v1"
	store, err := oci.NewRegistryStore(ref, oci.RegistryOptions{Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	_, manifestErr := store.Pull(t.Context(), ref)
	_, pageErr := store.Pull(t.Context(), "page")
	_, absentErr := store.Pull(t.Context(), "absent")
	_, digestErr := store.FetchBlob(t.Context(), "sha256:short")
	signed, err := url.Parse("https://blobs.example.com/x?sig=s3cret")
	if err != nil {
		t.Fatal(err)
	}
	answer := func(code int) error { return &errcode.ErrorResponse{Method: "GET", URL: signed, StatusCode: code} }
	for name, tt := range map[string]struct {
		err   error
		fault bool
	}{
		"manifest does not decode": {manifestErr, false},
		"digest does not parse":    {digestErr, false},
		"web page of a proxy":      {pageErr, true},
		"404":                      {absentErr, true},
		"404 of a login server":    {answer(404), true},
		"406":                      {answer(406), true},
		"415":                      {answer(415), true},
		"400":                      {answer(400), true},
		"401":                      {answer(401), true},
		"403":                      {answer(403), true},
		"429":                      {answer(429), true},
		"503":                      {answer(503), true},
		"timeout":                  {context.DeadlineExceeded, true},
		"broken connection":        {&url.Error{Op: "Get", URL: signed.String(), Err: io.ErrUnexpectedEOF}, true},
	} {
		if tt.err == nil {
			t.Fatalf("%s: no error", name)
		}
		var result ComposeResult
		result.addInputError(inputFault(fmt.Errorf("pull: %w", tt.err)))
		if got := len(result.Faults) == 1; got != tt.fault || len(result.Faults)+len(result.Errors) != 1 {
			t.Errorf("%s: faults = %q, errors = %q, want a fault: %v", name, result.Faults, result.Errors, tt.fault)
		}
		if text := strings.Join(append(result.Faults, result.Errors...), " "); strings.Contains(text, "s3cret") {
			t.Errorf("%s: the text holds the signature: %q", name, text)
		}
	}
}

func TestRedactGitOutput(t *testing.T) {
	const prompt = "fatal: could not read Password for 'https://sometoken@example.com': terminal prompts disabled"
	for _, repoURL := range []string{"https://sometoken@example.com/r.git", "https://sometoken:x@example.com/r.git"} {
		if got := redactGitOutput(prompt, repoURL, nil); strings.Contains(got, "sometoken") || !strings.Contains(got, "example.com") {
			t.Errorf("redactGitOutput with %s = %q", repoURL, got)
		}
	}
	for _, repoURL := range []string{"https://example.com/r.git?key=s3cret", "https://example.com/r.git?key=s3 cret", `https://u:s3"cret@example.com/r.git`} {
		if got := redactGitOutput("fatal: unable to access '"+repoURL+"/': 403", repoURL, nil); strings.Contains(got, "cret") {
			t.Errorf("redactGitOutput with %s = %q", repoURL, got)
		}
	}
	const scp = "git@example.com: Permission denied (publickey)."
	if got := redactGitOutput(scp, "git@example.com:o/r.git", nil); got != scp {
		t.Errorf("an scp-like URL changed the output to %q", got)
	}
}

// TestRedactGitOutput_CredentialValues pins that the output holds no value of
// the credential, also with no URL around it.
func TestRedactGitOutput_CredentialValues(t *testing.T) {
	auth := &GitAuth{Username: "ci", Password: "sometoken"}
	for name, tt := range map[string]struct {
		out, repoURL string
		auth         *GitAuth
		want         string
	}{
		"ssh user":     {"deployer@example.com: Permission denied (publickey).", "ssh://deployer@example.com/r.git", nil, "***@example.com: Permission denied (publickey)."},
		"scp user":     {"deployer@example.com: Permission denied (publickey).", "deployer@example.com:o/r.git", nil, "***@example.com: Permission denied (publickey)."},
		"Secret token": {"remote: sometoken of ci@example.com is refused", "https://example.com/r.git", auth, "remote: *** of ***@example.com is refused"},
		"URL token":    {"remote: some/token is refused", "https://some%2Ftoken@example.com/r.git", nil, "remote: *** is refused"},
	} {
		if got := redactGitOutput(tt.out, tt.repoURL, tt.auth); got != tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
	err := (&OCIAuth{Username: "robot", Password: "sometoken"}).RedactError(errors.New("denied: robot with sometoken"))
	if err.Error() != "denied: *** with ***" {
		t.Errorf("registry error = %q", err)
	}
}
