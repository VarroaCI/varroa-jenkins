package bundle

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/oci"
)

// lyingRegistry is a TLS registry with one artifact. Each response header names
// the right digest. An entry of wrong, "manifests" or "blobs", replaces the body.
type lyingRegistry struct {
	host            string
	manifest, layer []byte
	wrong           map[string][]byte
}

func newLyingRegistry(t *testing.T, layer []byte) *lyingRegistry {
	t.Helper()
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"layers": []any{map[string]any{
			"mediaType": CatalogLayerMediaType, "digest": godigest.FromBytes(layer), "size": len(layer),
		}},
	})
	must(t, err)
	reg := &lyingRegistry{manifest: manifest, layer: layer, wrong: map[string][]byte{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, kind := reg.manifest, "manifests"
		if strings.Contains(r.URL.Path, "/blobs/") {
			body, kind = reg.layer, "blobs"
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", godigest.FromBytes(body).String())
		if other, ok := reg.wrong[kind]; ok {
			body = other
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	// The registry client of the production path uses the default transport.
	base := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = base })
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	reg.host = srv.Listener.Addr().String()
	return reg
}

// TestOCIContentIsCheckedAgainstItsDigest pins that wrong bytes under a right
// header reach neither a bundle nor a catalog. The wrong layer is a complete
// archive that extracts with no error. A mismatch is a fault of the pass.
func TestOCIContentIsCheckedAgainstItsDigest(t *testing.T) {
	files := map[string]string{
		"bundle.yaml":  "apiVersion: \"1\"\nid: b\nversion: \"1\"\njcasc:\n  - jenkins.yaml\n",
		"jenkins.yaml": "jenkins:\n  systemMessage: right\n",
	}
	right := tarGzFiles(t, files)
	files["jenkins.yaml"] = "jenkins:\n  systemMessage: wrong\n"
	wrongLayer := tarGzFiles(t, files)

	for name, wrong := range map[string]map[string][]byte{
		"right bytes":    {},
		"wrong layer":    {"blobs": wrongLayer},
		"wrong manifest": {"manifests": []byte(`{"schemaVersion":2,"layers":[]}`)},
	} {
		t.Run(name, func(t *testing.T) {
			reg := newLyingRegistry(t, right)
			reg.wrong = wrong
			for _, ref := range []string{
				reg.host + "/repo:v1",
				reg.host + "/repo@" + godigest.FromBytes(reg.manifest).String(),
			} {
				spec := &v1alpha1.ComposedBundleSpec{Inputs: []v1alpha1.ComposedInput{{OCISource: &v1alpha1.OCIBundleSource{Ref: ref}}}}
				resolver := NewResolver(noop.NewMeterProvider(), t.TempDir())
				result, err := NewComposer(itemReads{}, resolver, t.TempDir(), "").Compose(t.Context(), "ns", spec, nil, nil)
				must(t, err)
				dir := t.TempDir()
				_, catalogErr := FetchCatalog(t.Context(), CatalogFetch{OCIRef: ref}, dir)

				if len(wrong) == 0 {
					must(t, catalogErr)
					if result.Materialized == nil || !strings.Contains(result.Materialized.JenkinsYAML, "right") {
						t.Errorf("%s: faults = %q, errors = %q, want the content", ref, result.Faults, result.Errors)
					}
					continue
				}
				if len(result.Faults) != 1 || len(result.Errors) != 0 || !strings.Contains(result.Faults[0], "digest mismatch") {
					t.Errorf("%s: faults = %q, errors = %q, want one digest mismatch as a fault", ref, result.Faults, result.Errors)
				}
				if catalogErr == nil || !strings.Contains(catalogErr.Error(), "digest mismatch") {
					t.Errorf("%s: catalog error = %v, want a digest mismatch", ref, catalogErr)
				}
				entries, err := os.ReadDir(dir)
				must(t, err)
				if len(entries) != 0 {
					t.Errorf("%s: the catalog directory holds %d entries of wrong content", ref, len(entries))
				}
			}
		})
	}
}

// movingTagStore pushes another artifact under the tag right after each Resolve.
type movingTagStore struct {
	oci.BlobStore
	push func(ref string)
}

func (m movingTagStore) Resolve(ctx context.Context, ref string) (oci.Descriptor, error) {
	desc, err := m.BlobStore.Resolve(ctx, ref)
	m.push(ref)
	return desc, err
}

// TestFetchCatalogLayer_TagMoves pins that the content belongs to the returned
// digest when the tag moves during the fetch.
func TestFetchCatalogLayer_TagMoves(t *testing.T) {
	layout, err := oci.NewLayoutStore(t.TempDir())
	must(t, err)
	push := func(ref, name string) {
		pushTestArtifact(t, layout, ref, testLayer{mediaType: CatalogLayerMediaType, data: tarGzFiles(t, map[string]string{name: "x"})})
	}
	push("v1", "first.yaml")
	want, err := layout.Resolve(t.Context(), "v1")
	must(t, err)

	dir := t.TempDir()
	store := movingTagStore{layout, func(ref string) { push(ref, "second.yaml") }}
	digest, err := FetchCatalogLayer(t.Context(), store, "v1", dir)
	must(t, err)
	if digest != want.Digest {
		t.Errorf("digest = %s, want %s", digest, want.Digest)
	}
	if _, err := os.Stat(filepath.Join(dir, "first.yaml")); err != nil {
		t.Errorf("the content is not that of the returned digest: %v", err)
	}
}
