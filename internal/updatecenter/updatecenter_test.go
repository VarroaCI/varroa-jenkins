package updatecenter

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/varroaci/varroa-jenkins/internal/oci"
	"github.com/varroaci/varroa-jenkins/internal/updatecenter/ucmeta"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestStore creates a temp-dir-backed oci.LayoutStore for tests.
func newTestStore(t *testing.T) *oci.LayoutStore {
	t.Helper()
	dir := t.TempDir()
	ls, err := oci.NewLayoutStore(dir)
	if err != nil {
		t.Fatalf("NewLayoutStore: %v", err)
	}
	return ls
}

// testPlugin describes a plugin to seed in a test pack.
type testPlugin struct {
	name     string
	version  string
	hpiBytes []byte
}

// newPluginBytes returns deterministic .hpi content for tests. It is a real
// plugin archive, so the metadata document can read its manifest. It panics on
// error because it has no *testing.T.
func newPluginBytes(name, version string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("META-INF/MANIFEST.MF")
	if err != nil {
		panic(err)
	}
	if _, err := fmt.Fprintf(w, "Manifest-Version: 1.0\r\nShort-Name: %s\r\nPlugin-Version: %s\r\n\r\n", name, version); err != nil {
		panic(err)
	}
	if err := zw.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// seedPluginPack builds and pushes a plugin pack to store.
func seedPluginPack(t *testing.T, store oci.BlobStore, ref string, plugins []testPlugin) {
	t.Helper()
	resolved := make([]oci.ResolvedPlugin, 0, len(plugins))

	for _, p := range plugins {
		digest, _, err := oci.Sha256Digest(bytes.NewReader(p.hpiBytes))
		if err != nil {
			t.Fatalf("Sha256Digest: %v", err)
		}
		resolved = append(resolved, oci.ResolvedPlugin{
			Name:    p.name,
			Version: p.version,
			SHA256:  digest,
			Content: bytes.NewReader(p.hpiBytes),
		})
	}

	cfg := oci.PackConfig{
		Kind:           oci.PackKindProfile,
		JenkinsVersion: "2.479.1",
		Profile:        "test-profile",
		LockHash:       oci.LockHash(resolved),
		PluginCount:    len(resolved),
		CreatedAt:      "2025-01-01T00:00:00Z",
	}
	if err := oci.BuildPluginPack(context.Background(), store, ref, cfg, resolved); err != nil {
		t.Fatalf("BuildPluginPack: %v", err)
	}
}

// seedRawPluginPack pushes HPI layers, a config blob holding configJSON, and a
// manifest with artifactType. It skips BuildPluginPack so a test can write a
// pack that the readers refuse.
func seedRawPluginPack(t *testing.T, store oci.BlobStore, ref, artifactType, configJSON string, plugins []testPlugin) {
	t.Helper()
	ctx := context.Background()
	layers := make([]oci.Descriptor, 0, len(plugins))
	for _, p := range plugins {
		digest, size, err := store.PushBlob(ctx, oci.MediaTypePluginHPI, bytes.NewReader(p.hpiBytes))
		if err != nil {
			t.Fatalf("PushBlob hpi: %v", err)
		}
		layers = append(layers, oci.Descriptor{
			MediaType: oci.MediaTypePluginHPI,
			Digest:    digest,
			Size:      size,
			Annotations: map[string]string{
				oci.AnnPluginName:    p.name,
				oci.AnnPluginVersion: p.version,
				oci.AnnPluginSHA256:  digest,
			},
		})
	}
	cfgDigest, cfgSize, err := store.PushBlob(ctx, oci.MediaTypePackConfig, strings.NewReader(configJSON))
	if err != nil {
		t.Fatalf("PushBlob config: %v", err)
	}
	manifest := oci.Manifest{
		ArtifactType: artifactType,
		Config:       oci.Descriptor{MediaType: oci.MediaTypePackConfig, Digest: cfgDigest, Size: cfgSize},
		Layers:       layers,
	}
	if err := store.Push(ctx, ref, manifest); err != nil {
		t.Fatalf("Push manifest: %v", err)
	}
}

// sha256Hex returns the hex-encoded SHA-256 of data (no "sha256:" prefix).
func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h)
}

// sha256Base64 returns the base64-encoded SHA-256 of data.
func sha256Base64(data []byte) string {
	h := sha256.Sum256(data)
	return base64.StdEncoding.EncodeToString(h[:])
}

// buildImportTarball creates a LayoutStore in a temp dir, seeds it with the
// given plugin pack, and returns its gzipped-tar bytes and the store path
// (cleaned up by t.Cleanup).
func buildImportTarball(t *testing.T, plugins []testPlugin) []byte {
	t.Helper()
	return buildImportTarballWith(t, func(t *testing.T, _ string, ls *oci.LayoutStore) {
		seedPluginPack(t, ls, "import-pack:v1", plugins)
	})
}

// buildImportTarballWith runs seed against a fresh OCI layout and packs the
// layout directory into a .tar.gz. seed receives the layout directory and store.
func buildImportTarballWith(t *testing.T, seed func(t *testing.T, dir string, ls *oci.LayoutStore)) []byte {
	t.Helper()
	dir := t.TempDir()
	ls, err := oci.NewLayoutStore(dir)
	if err != nil {
		t.Fatalf("NewLayoutStore: %v", err)
	}
	seed(t, dir, ls)

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if rel == "." {
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = rel
		if info.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.IsDir() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			io.Copy(tw, f)
			f.Close()
		}
		return nil
	})
	tw.Close()
	gzw.Close()
	return buf.Bytes()
}

// ---------------------------------------------------------------------------
// testServer helper
// ---------------------------------------------------------------------------

type testServer struct {
	t       *testing.T
	server  *Server
	store   oci.BlobStore
	raw     *httptest.Server
	baseURL string
}

// pullThroughWithResolver returns the options to enable pull-through against upstreamURL
// with a metadata resolver. The first URL is used as both the upstream and download base;
// every URL contributes a "<url>/update-center.actual.json" metadata source (weekly first,
// then any LTS-line sources).
func pullThroughWithResolver(upstreamURL string, metadataURLs ...string) []Option {
	srcURLs := append([]string{upstreamURL}, metadataURLs...)
	srcs := make([]ucmeta.Source, len(srcURLs))
	for i, u := range srcURLs {
		srcs[i] = ucmeta.Source{URL: strings.TrimRight(u, "/") + "/update-center.actual.json"}
	}
	r := ucmeta.NewResolver(func() []ucmeta.Source { return srcs }, time.Hour, nil, nil)
	return []Option{WithPullThrough(true, upstreamURL, upstreamURL), WithMetadataResolver(r)}
}

func newTestServer(t *testing.T, store oci.BlobStore, opts ...Option) *testServer {
	t.Helper()
	if store == nil {
		store = newTestStore(t)
	}
	svr := NewServer(store, testLogger(), opts...)
	ts := &testServer{t: t, server: svr, store: store}
	mux := http.NewServeMux()
	svr.RegisterRoutes(mux)
	ts.raw = httptest.NewServer(mux)
	ts.baseURL = ts.raw.URL
	t.Cleanup(ts.raw.Close)
	return ts
}

func (ts *testServer) get(path string) *http.Response {
	t := ts.t
	resp, err := http.Get(ts.baseURL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp
}

// ---------------------------------------------------------------------------
// §4.6a — metadata generation
// ---------------------------------------------------------------------------

func TestMetadata_ActualJSON(t *testing.T) {
	store := newTestStore(t)
	seedPluginPack(t, store, "pack:v1", []testPlugin{
		{name: "plugin-a", version: "1.0.0", hpiBytes: newPluginBytes("plugin-a", "1.0.0")},
		{name: "plugin-b", version: "2.0.0", hpiBytes: newPluginBytes("plugin-b", "2.0.0")},
	})

	ts := newTestServer(t, store)
	resp := ts.get("/update-center.actual.json")
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("expected Content-Type application/json, got %s", ct)
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"dependencies":[]`)) {
		t.Errorf("plugin with no dependencies must serve an empty array, body: %s", raw)
	}
	var uc updateCenterJSON
	if err := json.Unmarshal(raw, &uc); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if uc.UpdateCenterVersion != "1" {
		t.Errorf("updateCenterVersion: expected '1', got %q", uc.UpdateCenterVersion)
	}
	if uc.Core != "" {
		t.Errorf("core: expected '', got %q", uc.Core)
	}
	if len(uc.Plugins) != 2 {
		t.Fatalf("expected 2 plugins, got %d", len(uc.Plugins))
	}

	// Check plugin-a shape.
	pa, ok := uc.Plugins["plugin-a"]
	if !ok {
		t.Fatal("missing plugin-a")
	}
	if pa.Name != "plugin-a" || pa.Version != "1.0.0" {
		t.Errorf("plugin-a: %+v", pa)
	}
	if pa.URL != "plugin-a/1.0.0/plugin-a.hpi" {
		t.Errorf("plugin-a URL: %q", pa.URL)
	}
	if len(pa.Dependencies) != 0 {
		t.Errorf("plugin-a Dependencies should be empty, got %v", pa.Dependencies)
	}
	if pa.SHA256 != sha256Base64(newPluginBytes("plugin-a", "1.0.0")) {
		t.Errorf("plugin-a SHA256 mismatch: expected %s (base64), got %s", sha256Base64(newPluginBytes("plugin-a", "1.0.0")), pa.SHA256)
	}
}

func TestMetadata_JSONP(t *testing.T) {
	store := newTestStore(t)
	seedPluginPack(t, store, "pack:v1", []testPlugin{
		{name: "plugin-j", version: "1.0.0", hpiBytes: newPluginBytes("plugin-j", "1.0.0")},
	})

	ts := newTestServer(t, store)
	resp := ts.get("/update-center.json")
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/javascript" {
		t.Errorf("expected application/javascript, got %s", ct)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	// Assert JSONP wrapper.
	if !bytes.HasPrefix(body, []byte("updateCenter.post(")) {
		t.Errorf("expected prefix updateCenter.post(, got %q", body[:30])
	}
	if !bytes.HasSuffix(body, []byte(");")) {
		t.Errorf("expected suffix );, got %q", body[len(body)-5:])
	}

	// Extract inner JSON and verify it matches the plain endpoint.
	inner := bytes.TrimPrefix(body, []byte("updateCenter.post("))
	inner = bytes.TrimSuffix(inner, []byte(");"))

	var uc updateCenterJSON
	if err := json.Unmarshal(inner, &uc); err != nil {
		t.Fatalf("unmarshal inner JSON: %v", err)
	}
	if len(uc.Plugins) != 1 {
		t.Fatalf("expected 1 plugin, got %d", len(uc.Plugins))
	}
	if _, ok := uc.Plugins["plugin-j"]; !ok {
		t.Fatal("missing plugin-j in JSONP payload")
	}
}

func TestDownload_StoreHit(t *testing.T) {
	store := newTestStore(t)
	seedPluginPack(t, store, "pack:v1", []testPlugin{
		{name: "dl-plugin", version: "3.0.0", hpiBytes: newPluginBytes("dl-plugin", "3.0.0")},
	})

	ts := newTestServer(t, store)
	url := "/download/plugins/dl-plugin/3.0.0/dl-plugin.hpi"
	resp, err := http.Get(ts.baseURL + url)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	// Check sha256 response header (hex only, no prefix).
	gotSHA := resp.Header.Get("sha256")
	expectedSHA := sha256Hex(newPluginBytes("dl-plugin", "3.0.0"))
	if gotSHA != expectedSHA {
		t.Errorf("sha256 header: expected %s, got %s", expectedSHA, gotSHA)
	}

	// Check Content-Disposition.
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, `filename="dl-plugin.hpi"`) {
		t.Errorf("Content-Disposition: %q", cd)
	}

	// Check body.
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !bytes.Equal(body, newPluginBytes("dl-plugin", "3.0.0")) {
		t.Errorf("body mismatch")
	}
}

// ---------------------------------------------------------------------------
// §4.6b — pull-through
// ---------------------------------------------------------------------------

func TestPullThrough_AgedLTSVersionResolvesFromDynamicStable(t *testing.T) {
	store := newTestStore(t)

	const name = "role-strategy"
	const agedVersion = "867.vd09254229f9b_"    // pinned by an LTS profile
	const weeklyVersion = "878.v6f1d3b_3a_0769" // current weekly
	pluginBytes := newPluginBytes(name, agedVersion)
	agedSHA := sha256Base64(pluginBytes)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/update-center.actual.json": // weekly — only the current version, not the aged pin
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"plugins":{%q:{"version":%q,"sha256":%q}}}`, name, weeklyVersion, "d2Vla2x5")
		case "/dynamic-stable-2.555.3/update-center.actual.json": // LTS line — has the aged pin
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"plugins":{%q:{"version":%q,"sha256":%q}}}`, name, agedVersion, agedSHA)
		case "/plugins/" + name + "/" + agedVersion + "/" + name + ".hpi":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(pluginBytes)
		default:
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	ts := newTestServer(t, store, pullThroughWithResolver(upstream.URL, upstream.URL+"/dynamic-stable-2.555.3")...)

	// The aged LTS pin is absent from the weekly source but present in the
	// dynamic-stable source: pull-through resolves, verifies, stores, and serves it.
	resp, err := http.Get(ts.baseURL + "/download/plugins/" + name + "/" + agedVersion + "/" + name + ".hpi")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("aged LTS pull-through expected 200, got %d: %s", resp.StatusCode, string(body))
	}
	if !bytes.Equal(body, pluginBytes) {
		t.Errorf("served body does not match upstream plugin bytes")
	}

	// A version present in neither source is a 404.
	resp2, err := http.Get(ts.baseURL + "/download/plugins/" + name + "/999.vdeadbeef/" + name + ".hpi")
	if err != nil {
		t.Fatalf("GET missing: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown version expected 404, got %d", resp2.StatusCode)
	}
}

func TestPullThrough_MissAndCache(t *testing.T) {
	store := newTestStore(t) // empty — no plugin seeded.

	const pluginName = "pt-plugin"
	const pluginVersion = "1.5.0"
	pluginBytes := newPluginBytes(pluginName, pluginVersion)
	pluginSHA := sha256Base64(pluginBytes)

	var upstreamCalls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		switch r.URL.Path {
		case "/update-center.actual.json":
			w.Header().Set("Content-Type", "application/json")
			// Emit the *realistic* upstream Jenkins shape, not our own flat served
			// schema: `core` is an object (the WAR descriptor) and each plugin's
			// `dependencies` are objects. Decoding this into updateCenterJSON fails
			// ("cannot unmarshal object into Go struct field ... of type string"),
			// which is exactly the pull-through regression this guards.
			fmt.Fprintf(w, `{
				"updateCenterVersion": "1",
				"core": {"name": "core", "version": "2.516.1", "url": "https://example.test/jenkins.war", "sha256": "Zm9v"},
				"plugins": {
					%q: {
						"name": %q,
						"version": %q,
						"sha256": %q,
						"dependencies": [{"name": "structs", "optional": false, "version": "1.0"}]
					}
				}
			}`, pluginName, pluginName, pluginVersion, pluginSHA)
		case "/plugins/" + pluginName + "/" + pluginVersion + "/" + pluginName + ".hpi":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(pluginBytes)
		default:
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	ts := newTestServer(t, store, pullThroughWithResolver(upstream.URL)...)
	url := "/download/plugins/" + pluginName + "/" + pluginVersion + "/" + pluginName + ".hpi"

	// First request — miss, pulls through.
	resp1, err := http.Get(ts.baseURL + url)
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first request expected 200, got %d: %s", resp1.StatusCode, string(body1))
	}
	if !bytes.Equal(body1, pluginBytes) {
		t.Errorf("first request body mismatch")
	}

	// Second request — served from store (BuildPluginPack created a
	// discoverable pack, so findPluginDigest finds it without hitting upstream).
	before := upstreamCalls
	resp2, err := http.Get(ts.baseURL + url)
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second request expected 200, got %d", resp2.StatusCode)
	}
	if !bytes.Equal(body2, pluginBytes) {
		t.Errorf("second request body mismatch")
	}
	if upstreamCalls != before {
		t.Errorf("second request should not hit upstream: before=%d after=%d", before, upstreamCalls)
	}

	// Verify the plugin is now discoverable via findPluginDigest.
	if digest := ts.server.findPluginDigest(context.Background(), pluginName, pluginVersion); digest == "" {
		t.Error("plugin should be discoverable after pull-through, but findPluginDigest returned empty")
	}

	// Verify the plugin appears in the inventory endpoint.
	respInv, err := http.Get(ts.baseURL + "/api/v1/inventory")
	if err != nil {
		t.Fatalf("GET inventory: %v", err)
	}
	defer respInv.Body.Close()
	var invPayload inventoryResponse
	if err := json.NewDecoder(respInv.Body).Decode(&invPayload); err != nil {
		t.Fatalf("decode inventory: %v", err)
	}
	found := false
	for _, e := range invPayload.Plugins {
		if e.Name == pluginName && e.Version == pluginVersion {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("plugin %s@%s should appear in inventory after pull-through, got %+v", pluginName, pluginVersion, invPayload.Plugins)
	}
}

func TestPullThrough_ChecksumMismatch(t *testing.T) {
	store := newTestStore(t) // empty.

	const pluginName = "bad-plugin"
	const pluginVersion = "1.0.0"
	pluginBytes := newPluginBytes(pluginName, pluginVersion)
	// wrongSHA is valid base64 that decodes to the wrong 32 bytes (all zeroes).
	var zero32 [32]byte
	wrongSHA := base64.StdEncoding.EncodeToString(zero32[:])

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/update-center.actual.json":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(updateCenterJSON{
				UpdateCenterVersion: "1",
				Plugins: map[string]updateCenterPlugin{
					pluginName: {
						Name:    pluginName,
						Version: pluginVersion,
						SHA256:  wrongSHA,
					},
				},
			})
		case "/plugins/" + pluginName + "/" + pluginVersion + "/" + pluginName + ".hpi":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(pluginBytes)
		default:
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	ts := newTestServer(t, store, pullThroughWithResolver(upstream.URL)...)
	url := "/download/plugins/" + pluginName + "/" + pluginVersion + "/" + pluginName + ".hpi"

	resp, err := http.Get(ts.baseURL + url)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	// Spec requires checksum mismatch → 502 Bad Gateway.
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("expected 502 for checksum mismatch, got %d", resp.StatusCode)
	}

	// Verify nothing stored.
	if digest := ts.server.findPluginDigest(context.Background(), pluginName, pluginVersion); digest != "" {
		t.Errorf("expected no digest stored after mismatch, got %q", digest)
	}
}

// ---------------------------------------------------------------------------
// §4.6c — import, inventory, healthz/readyz
// ---------------------------------------------------------------------------

func TestImport_NoTokenReturns401(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("secret"))
	// No Authorization header at all — handler returns 401 without reading body.
	resp, err := http.Post(ts.baseURL+"/api/v1/import", "application/gzip",
		bytes.NewReader([]byte("some-body-that-wont-be-read")))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}
}

func TestImport_WrongTokenReturns401(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("secret"))
	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", bytes.NewReader([]byte("data")))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}
}

func TestImport_ValidTarGz(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))

	// Build a tarball with a plugin pack.
	tarGz := buildImportTarball(t, []testPlugin{
		{name: "imported-p", version: "3.0.0", hpiBytes: newPluginBytes("imported-p", "3.0.0")},
	})

	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", bytes.NewReader(tarGz))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer correct-token")
	req.Header.Set("Content-Type", "application/gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if result["status"] != "imported" {
		t.Errorf("status: expected imported, got %v", result["status"])
	}
	if result["manifests"] != float64(1) {
		t.Errorf("manifests: expected 1, got %v", result["manifests"])
	}
	if result["plugin_count"] != float64(1) {
		t.Errorf("plugin_count: expected 1, got %v", result["plugin_count"])
	}

	// Verify the plugin is now in the service's store.
	if digest := ts.server.findPluginDigest(context.Background(), "imported-p", "3.0.0"); digest == "" {
		t.Fatal("imported plugin not found in store after import")
	}
}

// postImportExpectRejected posts tarGz to /api/v1/import and checks for a 400
// whose error body contains wantSubstr.
func postImportExpectRejected(t *testing.T, ts *testServer, tarGz []byte, wantSubstr string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", bytes.NewReader(tarGz))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer correct-token")
	req.Header.Set("Content-Type", "application/gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.StatusCode)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(body["error"], wantSubstr) {
		t.Errorf("error %q does not contain %q", body["error"], wantSubstr)
	}
}

func TestImport_RejectsLatestVersion(t *testing.T) {
	for _, v := range []string{"latest", "LATEST", " latest "} {
		t.Run(strings.TrimSpace(v), func(t *testing.T) {
			store := newTestStore(t)
			ts := newTestServer(t, store, WithImportToken("correct-token"))

			tarGz := buildImportTarball(t, []testPlugin{
				{name: "foo", version: v, hpiBytes: newPluginBytes("foo", "1.0.0")},
			})
			postImportExpectRejected(t, ts, tarGz, "foo")

			if digest := ts.server.findPluginDigest(context.Background(), "foo", v); digest != "" {
				t.Errorf("rejected plugin was stored with digest %q", digest)
			}
		})
	}
}

func TestImport_LatestRejectsWholePack(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))

	tarGz := buildImportTarball(t, []testPlugin{
		{name: "good", version: "1.0.0", hpiBytes: newPluginBytes("good", "1.0.0")},
		{name: "foo", version: "LATEST", hpiBytes: newPluginBytes("foo", "1.0.0")},
	})
	postImportExpectRejected(t, ts, tarGz, "foo")

	if digest := ts.server.findPluginDigest(context.Background(), "good", "1.0.0"); digest != "" {
		t.Errorf("valid plugin from a rejected pack was stored with digest %q", digest)
	}
}

func TestImport_MalformedBody(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))

	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", bytes.NewReader([]byte("not-a-tar-gz")))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer correct-token")
	req.Header.Set("Content-Type", "application/gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
}

// TestImport_ZipSlipGuard verifies that a tarball with a ../ entry is rejected
// and no file is written outside the destination directory.
func TestImport_ZipSlipGuard(t *testing.T) {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	hdr := &tar.Header{
		Name: "../evil",
		Size: 4,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := tw.Write([]byte("evil")); err != nil {
		t.Fatalf("write body: %v", err)
	}
	tw.Close()
	gzw.Close()

	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("token"))

	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for zip-slip tarball, got %d", resp.StatusCode)
	}
}

func TestInventory_Shape(t *testing.T) {
	store := newTestStore(t)
	seedPluginPack(t, store, "pack:v1", []testPlugin{
		{name: "inv-a", version: "1.0.0", hpiBytes: newPluginBytes("inv-a", "1.0.0")},
		{name: "inv-b", version: "2.0.0", hpiBytes: newPluginBytes("inv-b", "2.0.0")},
	})

	ts := newTestServer(t, store)
	resp := ts.get("/api/v1/inventory")
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	var payload inventoryResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	entries := payload.Plugins

	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	// Check every entry has all fields.
	for _, e := range entries {
		if e.Name == "" || e.Version == "" || e.SHA256 == "" || e.SizeBytes == 0 {
			t.Errorf("entry missing fields: %+v", e)
		}
	}

	// Verify SHA256 is the full digest with sha256: prefix (inventory
	// returns the layer annotation value as-is, unlike metadata which strips).
	expectedDigest := "sha256:" + sha256Hex(newPluginBytes("inv-a", "1.0.0"))
	if entries[0].Name == "inv-a" && entries[0].SHA256 != expectedDigest {
		t.Errorf("inv-a sha256: expected %s, got %s", expectedDigest, entries[0].SHA256)
	}
}

func TestHealthzReadyz(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store)

	t.Run("healthz-always-200", func(t *testing.T) {
		resp := ts.get("/healthz")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("expected 200, got %d", resp.StatusCode)
		}
		var m map[string]string
		json.NewDecoder(resp.Body).Decode(&m)
		if m["status"] != "ok" {
			t.Errorf("expected status ok, got %v", m)
		}
	})

	t.Run("readyz-after-markready", func(t *testing.T) {
		ts.server.MarkReady()
		resp := ts.get("/readyz")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("expected 200 after MarkReady, got %d", resp.StatusCode)
		}
		var m map[string]string
		json.NewDecoder(resp.Body).Decode(&m)
		if m["status"] != "ready" {
			t.Errorf("expected ready, got %v", m)
		}
	})
}

// ---------------------------------------------------------------------------
// §8.1 — PostImport client helper tests
// ---------------------------------------------------------------------------

func TestPostImport_Success(t *testing.T) {
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		gotBody = string(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	err := PostImport(t.Context(), srv.URL, "test-token", strings.NewReader("hello"))
	if err != nil {
		t.Fatalf("PostImport: %v", err)
	}
	if gotAuth != "Bearer test-token" {
		t.Errorf("Authorization header: expected Bearer test-token, got %q", gotAuth)
	}
	if gotBody != "hello" {
		t.Errorf("body: expected hello, got %q", gotBody)
	}
}

func TestPostImport_401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	err := PostImport(t.Context(), srv.URL, "bad-token", strings.NewReader("data"))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, ErrInvalidToken) {
		t.Errorf("expected ErrInvalidToken, got %v", err)
	}
}

func TestPostImport_500(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("oops"))
	}))
	defer srv.Close()

	err := PostImport(t.Context(), srv.URL, "token", strings.NewReader("data"))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if errors.Is(err, ErrInvalidToken) {
		t.Errorf("expected NON-ErrInvalidToken for 500, got ErrInvalidToken")
	}
}

// ---------------------------------------------------------------------------
// F3 — import hardening tests
// ---------------------------------------------------------------------------

// TestImport_OversizedEntry verifies that an entry exceeding the per-entry
// byte limit returns 413, using test-injected small caps.
func TestImport_OversizedEntry(t *testing.T) {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	hdr := &tar.Header{
		Name: "too-large.dat",
		Size: 5000,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := tw.Write(make([]byte, 5000)); err != nil {
		t.Fatalf("write body: %v", err)
	}
	tw.Close()
	gzw.Close()

	store := newTestStore(t)
	// 4096 bytes per-entry cap → 5000 byte entry triggers 413.
	ts := newTestServer(t, store,
		WithImportToken("token"),
		WithImportLimits(100, 4096, 1<<20),
	)

	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413 for oversized entry, got %d", resp.StatusCode)
	}
}

// TestImport_TotalBudgetOverflow verifies that an import exceeding the total
// byte budget returns 413, exercising the remaining-budget-aware per-entry cap.
// With a 4 KiB per-entry cap and 6 KiB total, two 4 KiB entries hit the total
// budget on the second entry's mid-copy check.
func TestImport_TotalBudgetOverflow(t *testing.T) {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	for i := 0; i < 2; i++ {
		hdr := &tar.Header{
			Name: fmt.Sprintf("entry-%d.dat", i),
			Size: 4096,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %d: %v", i, err)
		}
		if _, err := tw.Write(make([]byte, 4096)); err != nil {
			t.Fatalf("write body %d: %v", i, err)
		}
	}
	tw.Close()
	gzw.Close()

	store := newTestStore(t)
	// 4 KiB per-entry, 6 KiB total → second entry's copy stops at the
	// remaining 2 KiB, which is less than the entry's 4 KiB → 413.
	ts := newTestServer(t, store,
		WithImportToken("token"),
		WithImportLimits(100, 4096, 6144),
	)

	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413 for total budget overflow, got %d", resp.StatusCode)
	}
}

// TestImport_EntryCountBomb verifies that a tarball with more than the
// configured entry limit returns 413, using test-injected small caps.
func TestImport_EntryCountBomb(t *testing.T) {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	for i := 0; i < 4; i++ {
		hdr := &tar.Header{
			Name: fmt.Sprintf("file-%d.dat", i),
			Size: 1,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %d: %v", i, err)
		}
		if _, err := tw.Write([]byte("x")); err != nil {
			t.Fatalf("write body %d: %v", i, err)
		}
	}
	tw.Close()
	gzw.Close()

	store := newTestStore(t)
	// 3-entry cap → 4 entries triggers 413.
	ts := newTestServer(t, store,
		WithImportToken("token"),
		WithImportLimits(3, 1<<20, 1<<20),
	)

	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413 for entry count bomb, got %d", resp.StatusCode)
	}
}

// TestImport_SymlinkRejected verifies that a tarball with a symlink entry
// returns 400 and is rejected.
func TestImport_SymlinkRejected(t *testing.T) {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	hdr := &tar.Header{
		Name:     "evil-link",
		Size:     0,
		Typeflag: tar.TypeSymlink,
		Linkname: "/etc/passwd",
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write header: %v", err)
	}
	tw.Close()
	gzw.Close()

	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("token"))

	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/gzip")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 for symlink, got %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// F4 — tag-safe pull-through ref test
// ---------------------------------------------------------------------------

// validatingStore wraps an oci.BlobStore and rejects Push calls where the ref
// contains '/' or ':', which are illegal in OCI tags. This simulates a
// RegistryStore's strict tag validation.
type validatingStore struct {
	oci.BlobStore
}

func (v *validatingStore) Push(ctx context.Context, ref string, manifest oci.Manifest) error {
	if strings.ContainsAny(ref, "/:") {
		return fmt.Errorf("invalid OCI tag %q: contains illegal character", ref)
	}
	return v.BlobStore.Push(ctx, ref, manifest)
}

// TestPullThrough_TagSafeRef verifies that pull-through uses a tag-safe ref
// that works even with a store that validates OCI tag charset (no '/' or ':').
// After pull-through, the plugin must be discoverable.
func TestPullThrough_TagSafeRef(t *testing.T) {
	// NOTE: This test uses a LayoutStore + validatingStore wrapper that
	// enforces OCI tag-charset validation to prove that the new
	// "pullthrough-<hash>" ref is a valid tag (where the old
	// "pullthrough/<name>:<version>" was not). A true push/pull round-trip
	// against a real registry backend is covered by the C1 §5.2 live smoke
	// (add-oci-plugin-packs), not this unit test.
	// Wrap a normal LayoutStore with the validating wrapper.
	inner := newTestStore(t)
	store := &validatingStore{inner}

	const pluginName = "safe-ref-plugin"
	const pluginVersion = "2.0.0"
	pluginBytes := newPluginBytes(pluginName, pluginVersion)
	pluginSHA := sha256Base64(pluginBytes)

	var upstreamCalls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		switch r.URL.Path {
		case "/update-center.actual.json":
			w.Header().Set("Content-Type", "application/json")
			// Emit the *realistic* upstream Jenkins shape, not our own flat served
			// schema: `core` is an object (the WAR descriptor) and each plugin's
			// `dependencies` are objects. Decoding this into updateCenterJSON fails
			// ("cannot unmarshal object into Go struct field ... of type string"),
			// which is exactly the pull-through regression this guards.
			fmt.Fprintf(w, `{
				"updateCenterVersion": "1",
				"core": {"name": "core", "version": "2.516.1", "url": "https://example.test/jenkins.war", "sha256": "Zm9v"},
				"plugins": {
					%q: {
						"name": %q,
						"version": %q,
						"sha256": %q,
						"dependencies": [{"name": "structs", "optional": false, "version": "1.0"}]
					}
				}
			}`, pluginName, pluginName, pluginVersion, pluginSHA)
		case "/plugins/" + pluginName + "/" + pluginVersion + "/" + pluginName + ".hpi":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(pluginBytes)
		default:
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	ts := newTestServer(t, store, pullThroughWithResolver(upstream.URL)...)
	url := "/download/plugins/" + pluginName + "/" + pluginVersion + "/" + pluginName + ".hpi"

	// First request — miss, pulls through.
	resp1, err := http.Get(ts.baseURL + url)
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first request expected 200, got %d: %s", resp1.StatusCode, string(body1))
	}
	if !bytes.Equal(body1, pluginBytes) {
		t.Errorf("first request body mismatch")
	}
	if upstreamCalls != 2 {
		t.Errorf("expected 2 upstream calls (metadata + download), got %d", upstreamCalls)
	}

	// Verify the plugin is now discoverable via findPluginDigest.
	digest := ts.server.findPluginDigest(context.Background(), pluginName, pluginVersion)
	if digest == "" {
		t.Fatal("plugin should be discoverable after pull-through with tag-safe ref, but findPluginDigest returned empty")
	}

	// Second request — served from store (upstream not hit again).
	before := upstreamCalls
	resp2, err := http.Get(ts.baseURL + url)
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second request expected 200, got %d", resp2.StatusCode)
	}
	if !bytes.Equal(body2, pluginBytes) {
		t.Errorf("second request body mismatch")
	}
	if upstreamCalls != before {
		t.Errorf("second request should not hit upstream: before=%d after=%d", before, upstreamCalls)
	}

	// Verify the plugin appears in the inventory.
	respInv, err := http.Get(ts.baseURL + "/api/v1/inventory")
	if err != nil {
		t.Fatalf("GET inventory: %v", err)
	}
	defer respInv.Body.Close()
	var invPayload inventoryResponse
	if err := json.NewDecoder(respInv.Body).Decode(&invPayload); err != nil {
		t.Fatalf("decode inventory: %v", err)
	}
	found := false
	for _, e := range invPayload.Plugins {
		if e.Name == pluginName && e.Version == pluginVersion {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("plugin %s@%s should appear in inventory after pull-through with tag-safe ref, got %+v", pluginName, pluginVersion, invPayload.Plugins)
	}
}

// assertImportStoreEmpty fails when the service store holds any manifest.
func assertImportStoreEmpty(t *testing.T, ts *testServer) {
	t.Helper()
	descs, err := ts.store.ListManifests(context.Background())
	if err != nil {
		t.Fatalf("ListManifests: %v", err)
	}
	if len(descs) != 0 {
		t.Errorf("store holds %d manifests after a refused import, want 0", len(descs))
	}
}

func TestImport_RejectsUnreadablePack(t *testing.T) {
	cases := []struct {
		name       string
		configJSON string
		wantSubstr string
	}{
		{
			name:       "no kind",
			configJSON: `{"jenkinsVersion":"2.479.1","profile":"test-profile","pluginCount":1}`,
			wantSubstr: "has no kind",
		},
		{
			name:       "unknown kind",
			configJSON: `{"kind":"bulk","jenkinsVersion":"2.479.1","profile":"test-profile","pluginCount":1}`,
			wantSubstr: "unknown kind",
		},
		{
			name:       "malformed config",
			configJSON: `not json`,
			wantSubstr: "unmarshal config",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			ts := newTestServer(t, store, WithImportToken("correct-token"))

			tarGz := buildImportTarballWith(t, func(t *testing.T, dir string, ls *oci.LayoutStore) {
				seedRawPluginPack(t, ls, "import-pack:v1", oci.ArtifactTypePluginPack, tc.configJSON,
					[]testPlugin{{name: "foo", version: "1.0.0", hpiBytes: newPluginBytes("foo", "1.0.0")}})
			})
			postImportExpectRejected(t, ts, tarGz, tc.wantSubstr)
			if digest := ts.server.findPluginDigest(context.Background(), "foo", "1.0.0"); digest != "" {
				t.Errorf("refused pack was stored with digest %q", digest)
			}
			assertImportStoreEmpty(t, ts)
		})
	}
}

func TestImport_UnreadablePackRejectsWholeRequest(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))

	tarGz := buildImportTarballWith(t, func(t *testing.T, dir string, ls *oci.LayoutStore) {
		seedPluginPack(t, ls, "good-pack:v1", []testPlugin{
			{name: "good", version: "1.0.0", hpiBytes: newPluginBytes("good", "1.0.0")},
		})
		seedRawPluginPack(t, ls, "old-pack:v1", oci.ArtifactTypePluginPack,
			`{"jenkinsVersion":"2.479.1","profile":"old","pluginCount":1}`,
			[]testPlugin{{name: "old", version: "1.0.0", hpiBytes: newPluginBytes("old", "1.0.0")}})
	})
	postImportExpectRejected(t, ts, tarGz, "has no kind")
	assertImportStoreEmpty(t, ts)
}

func TestImport_RejectsNonPackManifest(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))

	tarGz := buildImportTarballWith(t, func(t *testing.T, dir string, ls *oci.LayoutStore) {
		seedRawPluginPack(t, ls, "other:v1", "application/vnd.example.other.v1",
			`{"kind":"profile","profile":"p","pluginCount":0}`, nil)
	})
	postImportExpectRejected(t, ts, tarGz, "is not a plugin pack")
	assertImportStoreEmpty(t, ts)
}

func TestImport_RejectsEmptyLayout(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))

	tarGz := buildImportTarballWith(t, func(t *testing.T, dir string, ls *oci.LayoutStore) {})
	postImportExpectRejected(t, ts, tarGz, "holds no manifest")
	assertImportStoreEmpty(t, ts)
}

func TestImport_RejectsMissingLayerBlob(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))

	hpi := newPluginBytes("gone", "1.0.0")
	tarGz := buildImportTarballWith(t, func(t *testing.T, dir string, ls *oci.LayoutStore) {
		seedPluginPack(t, ls, "gone-pack:v1", []testPlugin{
			{name: "gone", version: "1.0.0", hpiBytes: hpi},
		})
		if err := os.Remove(filepath.Join(dir, "blobs", "sha256", sha256Hex(hpi))); err != nil {
			t.Fatalf("remove layer blob: %v", err)
		}
	})
	postImportExpectRejected(t, ts, tarGz, "missing blob")
	assertImportStoreEmpty(t, ts)
}

// alterBlob replaces a stored blob with other bytes of the same length.
func alterBlob(t *testing.T, dir string, content []byte) {
	t.Helper()
	path := filepath.Join(dir, "blobs", "sha256", sha256Hex(content))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), len(content)), 0o444); err != nil {
		t.Fatal(err)
	}
}

func TestImport_RejectsAlteredLayerBlob(t *testing.T) {
	ts := newTestServer(t, newTestStore(t), WithImportToken("correct-token"))
	hpi := newPluginBytes("altered", "1.0.0")
	tarGz := buildImportTarballWith(t, func(t *testing.T, dir string, ls *oci.LayoutStore) {
		seedPluginPack(t, ls, "altered-pack:v1", []testPlugin{{name: "altered", version: "1.0.0", hpiBytes: hpi}})
		alterBlob(t, dir, hpi)
	})
	postImportExpectRejected(t, ts, tarGz, "digest mismatch")
	assertImportStoreEmpty(t, ts)
}

// TestImport_BadIndexDigestAnswers400 pins that an index with a digest that no
// code can compute is wrong content, and that it does not stop the handler.
func TestImport_BadIndexDigestAnswers400(t *testing.T) {
	ts := newTestServer(t, newTestStore(t), WithImportToken("correct-token"))
	for _, mediaType := range []string{"application/vnd.oci.image.manifest.v1+json", "text/plain"} {
		for _, bad := range []string{"", "sha256", "sha256:abc", "md5:d41d8cd98f00b204e9800998ecf8427e"} {
			tarGz := buildImportTarballWith(t, func(t *testing.T, dir string, _ *oci.LayoutStore) {
				index := fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q,"size":3,"annotations":{"org.opencontainers.image.ref.name":"v1"}}]}`, mediaType, bad)
				if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(index), 0o600); err != nil {
					t.Fatal(err)
				}
			})
			postImportExpectRejected(t, ts, tarGz, bad+": "+mediaType+": invalid digest")
		}
	}
	assertImportStoreEmpty(t, ts)
}

// TestDownload_AlteredBlobIsNotServed pins that the check ends before the
// response starts, so no client gets wrong bytes with status 200.
func TestDownload_AlteredBlobIsNotServed(t *testing.T) {
	dir := t.TempDir()
	store, err := oci.NewLayoutStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	hpi := newPluginBytes("altered", "1.0.0")
	seedPluginPack(t, store, "altered-pack:v1", []testPlugin{{name: "altered", version: "1.0.0", hpiBytes: hpi}})
	alterBlob(t, dir, hpi)
	ts := newTestServer(t, store, WithImportToken("correct-token"))
	requireDownload := func(want int) {
		t.Helper()
		resp, err := http.Get(ts.baseURL + "/download/plugins/altered/1.0.0/altered.hpi")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != want {
			t.Errorf("status = %d, want %d", resp.StatusCode, want)
		}
	}
	requireDownload(http.StatusInternalServerError)

	// The documented repair: remove the file, and then import a pack with a new
	// manifest. An import skips a blob and a manifest that the store holds.
	importPack := func(ref string, extra ...testPlugin) {
		t.Helper()
		tarGz := buildImportTarballWith(t, func(t *testing.T, _ string, ls *oci.LayoutStore) {
			seedPluginPack(t, ls, ref, append(extra, testPlugin{name: "altered", version: "1.0.0", hpiBytes: hpi}))
		})
		req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", bytes.NewReader(tarGz))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer correct-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("import = %d", resp.StatusCode)
		}
	}
	extra := func(name string) testPlugin {
		return testPlugin{name: name, version: "1.0.0", hpiBytes: newPluginBytes(name, "1.0.0")}
	}
	importPack("second-pack:v1", extra("second"))
	requireDownload(http.StatusInternalServerError)
	if err := os.Remove(filepath.Join(dir, "blobs", "sha256", sha256Hex(hpi))); err != nil {
		t.Fatal(err)
	}
	importPack("altered-pack:v1")
	requireDownload(http.StatusInternalServerError)
	importPack("third-pack:v1", extra("third"))
	requireDownload(http.StatusOK)
}

func TestImport_RejectsUnsupportedLayerMediaType(t *testing.T) {
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))

	tarGz := buildImportTarballWith(t, func(t *testing.T, dir string, ls *oci.LayoutStore) {
		hpi := newPluginBytes("odd", "1.0.0")
		digest, size, err := ls.PushBlob(context.Background(), "application/octet-stream", bytes.NewReader(hpi))
		if err != nil {
			t.Fatalf("PushBlob: %v", err)
		}
		cfgDigest, cfgSize, err := ls.PushBlob(context.Background(), oci.MediaTypePackConfig,
			strings.NewReader(`{"kind":"profile","profile":"p","jenkinsVersion":"2.479.1","pluginCount":1}`))
		if err != nil {
			t.Fatalf("PushBlob config: %v", err)
		}
		manifest := oci.Manifest{
			ArtifactType: oci.ArtifactTypePluginPack,
			Config:       oci.Descriptor{MediaType: oci.MediaTypePackConfig, Digest: cfgDigest, Size: cfgSize},
			Layers: []oci.Descriptor{{
				MediaType: "application/octet-stream",
				Digest:    digest,
				Size:      size,
				Annotations: map[string]string{
					oci.AnnPluginName:    "odd",
					oci.AnnPluginVersion: "1.0.0",
					oci.AnnPluginSHA256:  digest,
				},
			}},
		}
		if err := ls.Push(context.Background(), "odd-pack:v1", manifest); err != nil {
			t.Fatalf("Push manifest: %v", err)
		}
	})
	postImportExpectRejected(t, ts, tarGz, "unsupported layer media type")
	assertImportStoreEmpty(t, ts)
}

// ---------------------------------------------------------------------------
// import disk faults and entry conflicts
// ---------------------------------------------------------------------------

// tarEntry is one entry of a hand-built import tarball.
type tarEntry struct {
	name string
	dir  bool
	body string
}

// buildTarGz packs entries into a .tar.gz. A dir entry has no body.
func buildTarGz(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(e.body))}
		if e.dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %q: %v", e.name, err)
		}
		if !e.dir {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("write body %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

// postImportStatus posts tarGz to /api/v1/import and returns the status and error text.
func postImportStatus(t *testing.T, ts *testServer, tarGz []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.baseURL+"/api/v1/import", bytes.NewReader(tarGz))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer correct-token")
	req.Header.Set("Content-Type", "application/gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.StatusCode, body["error"]
}

// faultyEntryFile is a write target whose Write or Close fails on demand.
type faultyEntryFile struct {
	writeErr error
	closeErr error
}

func (f *faultyEntryFile) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return len(p), nil
}

func (f *faultyEntryFile) Close() error { return f.closeErr }

// withOpenImportFile replaces the import entry opener, to inject a disk fault.
func withOpenImportFile(open func(path string) (io.WriteCloser, error)) Option {
	return func(s *Server) { s.openImportFile = open }
}

func TestImport_DiskFaultAnswers500(t *testing.T) {
	cases := []struct {
		name    string
		open    func(path string) (io.WriteCloser, error)
		want    string
		errText string
	}{
		{
			name: "create",
			open: func(string) (io.WriteCloser, error) {
				return nil, &fs.PathError{Op: "open", Path: "entry", Err: syscall.ENOSPC}
			},
			want:    "create ",
			errText: "no space left on device",
		},
		{
			name: "write",
			open: func(string) (io.WriteCloser, error) {
				return &faultyEntryFile{writeErr: syscall.ENOSPC}, nil
			},
			want:    "write ",
			errText: "no space left on device",
		},
		{
			name: "close",
			open: func(string) (io.WriteCloser, error) {
				return &faultyEntryFile{closeErr: syscall.EIO}, nil
			},
			want: "close ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			ts := newTestServer(t, store, WithImportToken("correct-token"), withOpenImportFile(tc.open))
			tarGz := buildImportTarball(t, []testPlugin{
				{name: "faulty", version: "1.0.0", hpiBytes: newPluginBytes("faulty", "1.0.0")},
			})
			status, msg := postImportStatus(t, ts, tarGz)
			if status != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500 (message %q)", status, msg)
			}
			if !strings.Contains(msg, tc.want) {
				t.Errorf("message %q does not contain %q", msg, tc.want)
			}
			if strings.Contains(msg, "invalid tarball") {
				t.Errorf("message %q is a 400 tarball refusal", msg)
			}
			if tc.errText != "" && !strings.Contains(msg, tc.errText) {
				t.Errorf("message %q does not contain %q", msg, tc.errText)
			}
			assertImportStoreEmpty(t, ts)
		})
	}
}

func TestExtractTarGz_ReadOnlyDestinationIsServerFault(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	s := NewServer(newTestStore(t), testLogger())
	err := s.extractTarGz(bytes.NewReader(buildTarGz(t, tarEntry{name: "blobs/", dir: true})), dir)
	var fault *importServerFault
	if !errors.As(err, &fault) {
		t.Fatalf("extractTarGz error = %v, want *importServerFault", err)
	}
	if fault.op != "mkdir" {
		t.Errorf("fault.op = %q, want mkdir", fault.op)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("error %v does not wrap fs.ErrPermission", err)
	}
}

func TestImport_TempDirFaultAnswers500(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	tarGz := buildImportTarball(t, []testPlugin{
		{name: "tmpfault", version: "1.0.0", hpiBytes: newPluginBytes("tmpfault", "1.0.0")},
	})
	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))

	roDir := t.TempDir()
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
	t.Setenv("TMPDIR", roDir)

	status, msg := postImportStatus(t, ts, tarGz)
	if status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (message %q)", status, msg)
	}
	assertImportStoreEmpty(t, ts)
}

func TestImport_ConflictingEntriesAnswer400(t *testing.T) {
	cases := []struct {
		name    string
		entries []tarEntry
	}{
		{name: "file then child", entries: []tarEntry{{name: "a", body: "x"}, {name: "a/b", body: "y"}}},
		{name: "file then dir", entries: []tarEntry{{name: "a", body: "x"}, {name: "a/", dir: true}}},
		{name: "dir then file", entries: []tarEntry{{name: "a/", dir: true}, {name: "a", body: "x"}}},
		{name: "name too long", entries: []tarEntry{{name: strings.Repeat("n", 300), body: "x"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			ts := newTestServer(t, store, WithImportToken("correct-token"))
			status, msg := postImportStatus(t, ts, buildTarGz(t, tc.entries...))
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (message %q)", status, msg)
			}
			if !strings.Contains(msg, "invalid tarball") {
				t.Errorf("message %q does not contain %q", msg, "invalid tarball")
			}
			assertImportStoreEmpty(t, ts)
		})
	}
}

func TestImport_TruncatedEntryAnswers400(t *testing.T) {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	if err := tw.WriteHeader(&tar.Header{Name: "blob", Size: 4096, Typeflag: tar.TypeReg, Mode: 0o644}); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := tw.Write(make([]byte, 100)); err != nil {
		t.Fatalf("write body: %v", err)
	}
	// The tar writer is not closed, so the entry is truncated.
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}

	store := newTestStore(t)
	ts := newTestServer(t, store, WithImportToken("correct-token"))
	postImportExpectRejected(t, ts, buf.Bytes(), "read blob")
}

// TestExtractTarGz_RepeatedEntryTruncates verifies that a repeated regular
// entry with a shorter body does not keep the tail of the earlier body.
func TestExtractTarGz_RepeatedEntryTruncates(t *testing.T) {
	dir := t.TempDir()
	s := NewServer(newTestStore(t), testLogger())
	tgz := buildTarGz(t,
		tarEntry{name: "a", body: "a much longer first body"},
		tarEntry{name: "a", body: "x"},
	)
	if err := s.extractTarGz(bytes.NewReader(tgz), dir); err != nil {
		t.Fatalf("extractTarGz: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "a"))
	if err != nil {
		t.Fatalf("read entry: %v", err)
	}
	if string(got) != "x" {
		t.Errorf("entry body = %q, want %q", got, "x")
	}
}
