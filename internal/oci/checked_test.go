package oci

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const checkedManifest = `{"schemaVersion":2,"layers":[]}`

// requireMismatch checks that err names both digests, holds no URL query, and
// is no verdict on the artifact.
func requireMismatch(t *testing.T, err error, got, want godigest.Digest) {
	t.Helper()
	if err == nil {
		t.Fatal("wrong bytes gave no error")
	}
	if !strings.Contains(err.Error(), got.String()) || !strings.Contains(err.Error(), want.String()) {
		t.Errorf("error %q does not name %s and %s", err, got, want)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error %q holds the URL query", err)
	}
	if errors.Is(err, ErrInvalidArtifact) {
		t.Errorf("error %q is ErrInvalidArtifact", err)
	}
}

// requireEmptyDir checks that a read leaves no temporary file.
func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%d temporary files stay, want 0", len(entries))
	}
}

// TestRegistryStore_ChecksTheBytes pins that a store compares the received
// bytes with the digest, also when each response header is right.
func TestRegistryStore_ChecksTheBytes(t *testing.T) {
	right := []byte(checkedManifest)
	wrong := bytes.Replace(right, []byte("2"), []byte("3"), 1)
	want, got := godigest.FromBytes(right), godigest.FromBytes(wrong)

	for name, tt := range map[string]struct {
		header, chunked bool
	}{
		"digest header":             {header: true},
		"no digest header":          {},
		"digest header and chunked": {header: true, chunked: true},
	} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			body := right
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/blobs/") && r.URL.RawQuery == "" {
					http.Redirect(w, r, r.URL.Path+"?sig=s3cret", http.StatusTemporaryRedirect)
					return
				}
				w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
				if tt.header {
					w.Header().Set("Docker-Content-Digest", want.String())
				}
				if !tt.chunked || r.Method == http.MethodHead {
					w.Header().Set("Content-Length", strconv.Itoa(len(body)))
				}
				if r.Method == http.MethodHead {
					return
				}
				_, _ = w.Write(body[:1])
				w.(http.Flusher).Flush()
				_, _ = w.Write(body[1:])
			}))
			defer srv.Close()
			repo := srv.Listener.Addr().String() + "/repo"
			store, err := NewRegistryStore(repo+":v1", RegistryOptions{Insecure: true})
			if err != nil {
				t.Fatal(err)
			}
			tag, pin := repo+":v1", repo+"@"+want.String()

			for _, ref := range []string{tag, pin} {
				if _, err := store.Pull(t.Context(), ref); err != nil {
					t.Errorf("right manifest at %s: %v", ref, err)
				}
			}
			rc, err := store.FetchBlob(t.Context(), want.String())
			if err != nil {
				t.Fatalf("right blob: %v", err)
			}
			if data, err := io.ReadAll(rc); err != nil || !bytes.Equal(data, right) {
				t.Errorf("right blob gives %q, %v", data, err)
			}
			if err := rc.Close(); err != nil {
				t.Error(err)
			}

			body = wrong
			_, err = store.Pull(t.Context(), pin)
			requireMismatch(t, err, got, want)
			// With no digest header, the bytes are the only source of the digest of a tag.
			if tt.header {
				_, err = store.Pull(t.Context(), tag)
				requireMismatch(t, err, got, want)
			}
			_, err = store.FetchBlob(t.Context(), want.String())
			requireMismatch(t, err, got, want)
			requireEmptyDir(t, tmp)
		})
	}
}

// TestRegistryStore_BrokenBlobDownload pins that a cut download gives an error
// and no reader.
func TestRegistryStore_BrokenBlobDownload(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("cut"))
	}))
	defer srv.Close()
	store, err := NewRegistryStore(srv.Listener.Addr().String()+"/repo:v1", RegistryOptions{Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.FetchBlob(t.Context(), godigest.FromString("cut").String())
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("error = %v, want an unexpected EOF", err)
	}
	requireEmptyDir(t, tmp)
}

// TestLayoutStore_ChecksTheBytes pins the same check for a file that changed
// after the store wrote it.
func TestLayoutStore_ChecksTheBytes(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLayoutStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	digest, size, err := store.PushBlob(t.Context(), "text/plain", strings.NewReader("right"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Push(t.Context(), "v1", Manifest{Config: Descriptor{MediaType: "text/plain", Digest: digest, Size: size}}); err != nil {
		t.Fatal(err)
	}
	desc, err := store.Resolve(t.Context(), "v1")
	if err != nil {
		t.Fatal(err)
	}
	wrong := godigest.FromString("wrong")
	for _, d := range []string{digest, desc.Digest} {
		path := filepath.Join(dir, "blobs", "sha256", godigest.Digest(d).Encoded())
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("wrong"), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	for _, ref := range []string{"v1", desc.Digest} {
		_, err = store.Pull(t.Context(), ref)
		requireMismatch(t, err, wrong, godigest.Digest(desc.Digest))
	}
	_, err = store.FetchBlob(t.Context(), digest)
	requireMismatch(t, err, wrong, godigest.Digest(digest))
}

// badDigests are digest texts on which the digest library panics when a caller
// does not validate them first.
var badDigests = map[string]string{
	"empty":             "",
	"no separator":      "sha256",
	"no algorithm":      ":abc",
	"wrong length":      "sha256:abc",
	"unknown algorithm": "md5:d41d8cd98f00b204e9800998ecf8427e",
}

// TestRegistryStore_BadDigestHeader pins that a digest header that the binary
// cannot use gives an error that is no verdict on the artifact.
func TestRegistryStore_BadDigestHeader(t *testing.T) {
	for name, bad := range badDigests {
		for _, chunked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, chunked %v", name, chunked), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
					w.Header().Set("Docker-Content-Digest", bad)
					if !chunked || r.Method == http.MethodHead {
						w.Header().Set("Content-Length", strconv.Itoa(len(checkedManifest)))
					}
					if r.Method == http.MethodHead {
						return
					}
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					_, _ = io.WriteString(w, checkedManifest)
				}))
				defer srv.Close()
				repo := srv.Listener.Addr().String() + "/repo"
				store, err := NewRegistryStore(repo+":v1", RegistryOptions{Insecure: true})
				if err != nil {
					t.Fatal(err)
				}
				layout, err := NewLayoutStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				pin := repo + "@" + godigest.FromString(checkedManifest).String()
				for _, ref := range []string{repo + ":v1", pin} {
					_, pullErr := store.Pull(t.Context(), ref)
					copyErr := Copy(t.Context(), store, ref, layout, "copy")
					// An empty header counts as absent. Only a HEAD answer for a tag needs it.
					if bad == "" && (!chunked || ref == pin) {
						if pullErr != nil {
							t.Errorf("%s: %v, want no error", ref, pullErr)
						}
						continue
					}
					for _, err := range []error{pullErr, copyErr} {
						if err == nil || !strings.Contains(err.Error(), bad) || errors.Is(err, ErrInvalidArtifact) {
							t.Errorf("%s: error = %v, want a fault that names %q", ref, err, bad)
						}
					}
				}
			})
		}
	}
}

// TestRegistryStore_SHA512Header pins that a registry can name another
// algorithm that the binary has.
func TestRegistryStore_SHA512Header(t *testing.T) {
	digest := fmt.Sprintf("sha512:%x", sha512.Sum512([]byte(checkedManifest)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", digest)
		_, _ = io.WriteString(w, checkedManifest)
	}))
	defer srv.Close()
	store, err := NewRegistryStore(srv.Listener.Addr().String()+"/repo:v1", RegistryOptions{Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pull(t.Context(), "v1"); err != nil {
		t.Error(err)
	}
}

// TestLayoutStore_BadDigest pins that a layout from outside with a digest that
// the binary cannot use gives an error, in its index and in a manifest.
func TestLayoutStore_BadDigest(t *testing.T) {
	registry := httptest.NewServer(http.NotFoundHandler())
	defer registry.Close()
	remote, err := NewRegistryStore(registry.Listener.Addr().String()+"/repo:v1", RegistryOptions{Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	writeIndex := func(t *testing.T, mediaType, digest string) string {
		t.Helper()
		dir := t.TempDir()
		index := fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"mediaType":%q,"digest":%q,"size":3,"annotations":{%q:"v1"}}]}`,
			mediaType, digest, ocispec.AnnotationRefName)
		for name, content := range map[string]string{ocispec.ImageIndexFile: index, ocispec.ImageLayoutFile: `{"imageLayoutVersion":"1.0.0"}`} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	for name, bad := range badDigests {
		t.Run(name, func(t *testing.T) {
			if _, err := NewLayoutStore(writeIndex(t, ocispec.MediaTypeImageManifest, bad)); err == nil {
				t.Error("a layout with a bad manifest digest opens")
			}

			// The client reads no entry of another media type when it opens the layout.
			store, err := NewLayoutStore(writeIndex(t, "text/plain", bad))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Pull(t.Context(), "v1"); err == nil || !strings.Contains(err.Error(), bad+": text/plain: invalid digest") {
				t.Errorf("pull error = %v, want an invalid digest", err)
			}
			if _, err := store.FetchBlob(t.Context(), bad); err == nil {
				t.Error("a blob with a bad digest gave no error")
			}
			dst, err := NewLayoutStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, to := range []BlobStore{dst, remote} {
				if err := Copy(t.Context(), store, "v1", to, "v1"); err == nil {
					t.Errorf("copy to %T gave no error", to)
				}
			}

			// A valid manifest that names a bad layer digest.
			body := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"text/plain","digest":%q,"size":3},"layers":[]}`,
				ocispec.MediaTypeImageManifest, bad)
			digest := godigest.FromString(body)
			dir := writeIndex(t, "text/plain", digest.String())
			blobs := filepath.Join(dir, "blobs", "sha256")
			if err := os.MkdirAll(blobs, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(blobs, digest.Encoded()), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if store, err = NewLayoutStore(dir); err != nil {
				t.Fatal(err)
			}
			if _, _, err := ReadPluginPack(t.Context(), store, "v1"); err == nil || !strings.Contains(err.Error(), "parse digest") {
				t.Errorf("config error = %v, want a digest that does not parse", err)
			}
		})
	}
}
