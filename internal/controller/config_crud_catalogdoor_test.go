package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

const (
	doorTestNS      = "tenant-a"
	doorTestSource  = "git-src"
	doorTestSecret  = "git-src-catalog-webhook"
	doorTestToken   = "tok-123"
	doorTestSigning = "sig-456"
)

// catalogDoorCRUD builds a ConfigCRUD with one webhook-enabled source and its
// Secret. mutate changes the fixture before the store is seeded. The logger
// writes to the returned buffer.
func catalogDoorCRUD(t *testing.T, mutate func(fc *fakeConfigCRUDClient, src *v1alpha1.CatalogSource)) (*ConfigCRUD, *fakeConfigCRUDClient, *bytes.Buffer) {
	t.Helper()
	fc := newFakeClient()
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: doorTestSource, Namespace: doorTestNS, UID: types.UID("u1")},
		Spec: v1alpha1.CatalogSourceSpec{
			RepoURL:  "https://user:pw@forge.example.com/org/catalog",
			Revision: "main",
			Webhook:  &v1alpha1.CatalogSourceWebhookSpec{Enabled: true},
		},
	}
	key := doorTestNS + "/" + doorTestSecret
	fc.secrets[key] = map[string][]byte{"token": []byte(doorTestToken), "secret": []byte(doorTestSigning)}
	fc.secretLabels = map[string]map[string]string{key: {v1alpha1.CatalogWebhookUIDLabel: "u1"}}
	fc.sources[doorTestSource] = src
	if mutate != nil {
		mutate(fc, src)
	}
	cc, _ := newTestConfigCRUD(fc, "test-ns", nil)
	var buf bytes.Buffer
	cc.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	return cc, fc, &buf
}

// askCatalogDoor sends one request and returns the raw reply and its decoded form.
func askCatalogDoor(t *testing.T, cc *ConfigCRUD, ns, name, token string) ([]byte, bus.CatalogDoorResponse) {
	t.Helper()
	req, err := json.Marshal(bus.CatalogDoorRequest{Namespace: ns, Name: name, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	raw := cc.HandleCatalogDoor(req)
	var resp bus.CatalogDoorResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("reply is not JSON: %v", err)
	}
	return raw, resp
}

// countingDoorClient counts the Secret reads of the door.
type countingDoorClient struct {
	*fakeConfigCRUDClient
	reads int
}

func (c *countingDoorClient) ReadSecretMeta(ctx context.Context, name, namespace string) (map[string]string, map[string][]byte, bool, error) {
	c.reads++
	return c.fakeConfigCRUDClient.ReadSecretMeta(ctx, name, namespace)
}

// countingDoorStore counts the object reads of the door.
type countingDoorStore struct {
	crdstore.Backend
	reads int
}

func (s *countingDoorStore) GetObject(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	s.reads++
	return s.Backend.GetObject(ctx, gvr, namespace, name)
}

func TestHandleCatalogDoor_MatchAnswersSecretURLAndRevision(t *testing.T) {
	cc, _, buf := catalogDoorCRUD(t, nil)

	_, resp := askCatalogDoor(t, cc, doorTestNS, doorTestSource, doorTestToken)

	if resp.Code != "" {
		t.Fatalf("code = %q, want none", resp.Code)
	}
	if resp.Secret != doorTestSigning {
		t.Errorf("secret does not match the stored signing secret")
	}
	if resp.RepoURL != "https://user:pw@forge.example.com/org/catalog" || resp.Revision != "main" {
		t.Errorf("repoURL or revision = %q %q, want the spec values", resp.RepoURL, resp.Revision)
	}
	if buf.Len() != 0 {
		t.Errorf("the log is not empty: %s", buf.String())
	}
}

// TestHandleCatalogDoor_RefusalsAreIdentical pins that every refusal sends the
// same reply and writes no log line.
func TestHandleCatalogDoor_RefusalsAreIdentical(t *testing.T) {
	key := doorTestNS + "/" + doorTestSecret
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, doorTestSecret, errors.New("denied"))
	cases := []struct {
		name   string
		ns     string
		source string
		token  string
		mutate func(fc *fakeConfigCRUDClient, src *v1alpha1.CatalogSource)
	}{
		{name: "wrong token", ns: doorTestNS, source: doorTestSource, token: "wrong"},
		{name: "empty token", ns: doorTestNS, source: doorTestSource, token: ""},
		{name: "unknown source", ns: doorTestNS, source: "absent", token: doorTestToken},
		{name: "webhook off", ns: doorTestNS, source: doorTestSource, token: doorTestToken,
			mutate: func(_ *fakeConfigCRUDClient, src *v1alpha1.CatalogSource) { src.Spec.Webhook.Enabled = false }},
		{name: "no secret", ns: doorTestNS, source: doorTestSource, token: doorTestToken,
			mutate: func(fc *fakeConfigCRUDClient, _ *v1alpha1.CatalogSource) { delete(fc.secrets, key) }},
		{name: "empty secret key", ns: doorTestNS, source: doorTestSource, token: doorTestToken,
			mutate: func(fc *fakeConfigCRUDClient, _ *v1alpha1.CatalogSource) {
				fc.secrets[key] = map[string][]byte{"token": []byte(doorTestToken)}
			}},
		{name: "secret without the owner label", ns: doorTestNS, source: doorTestSource, token: doorTestToken,
			mutate: func(fc *fakeConfigCRUDClient, _ *v1alpha1.CatalogSource) { fc.secretLabels = nil }},
		{name: "forbidden secret read", ns: doorTestNS, source: doorTestSource, token: doorTestToken,
			mutate: func(fc *fakeConfigCRUDClient, _ *v1alpha1.CatalogSource) { fc.secretMetaErr = forbidden }},
		{name: "namespace dot-dot", ns: "..", source: doorTestSource, token: doorTestToken},
		{name: "namespace percent", ns: "a%b", source: doorTestSource, token: doorTestToken},
		{name: "namespace slash", ns: "a/b", source: doorTestSource, token: doorTestToken},
		{name: "source dot-dot", ns: doorTestNS, source: "..", token: doorTestToken},
		{name: "source percent", ns: doorTestNS, source: "a%b", token: doorTestToken},
		{name: "source slash", ns: doorTestNS, source: "a/b", token: doorTestToken},
	}

	cc, _, _ := catalogDoorCRUD(t, nil)
	want, _ := askCatalogDoor(t, cc, doorTestNS, doorTestSource, "wrong")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cc, _, buf := catalogDoorCRUD(t, tc.mutate)
			got, resp := askCatalogDoor(t, cc, tc.ns, tc.source, tc.token)
			if resp.Code != bus.CodeNotFound {
				t.Fatalf("code = %q, want %q", resp.Code, bus.CodeNotFound)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("reply = %s, want %s", got, want)
			}
			if buf.Len() != 0 {
				t.Errorf("the log is not empty: %s", buf.String())
			}
		})
	}
}

// TestHandleCatalogDoor_InvalidNameReadsNothing pins that a name that is not a
// DNS name is refused before any read. The fake client does not refuse such a
// name, so the counters prove the check.
func TestHandleCatalogDoor_InvalidNameReadsNothing(t *testing.T) {
	cases := []struct {
		name   string
		ns     string
		source string
	}{
		{name: "namespace dot-dot", ns: "..", source: doorTestSource},
		{name: "namespace percent", ns: "a%b", source: doorTestSource},
		{name: "namespace slash", ns: "a/b", source: doorTestSource},
		{name: "source dot-dot", ns: doorTestNS, source: ".."},
		{name: "source percent", ns: doorTestNS, source: "a%b"},
		{name: "source slash", ns: doorTestNS, source: "a/b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cc, fc, buf := catalogDoorCRUD(t, nil)
			client := &countingDoorClient{fakeConfigCRUDClient: fc}
			store := &countingDoorStore{Backend: cc.Store}
			cc.Client, cc.Store = client, store

			_, resp := askCatalogDoor(t, cc, tc.ns, tc.source, doorTestToken)

			if resp.Code != bus.CodeNotFound {
				t.Fatalf("code = %q, want %q", resp.Code, bus.CodeNotFound)
			}
			if client.reads != 0 || store.reads != 0 {
				t.Errorf("reads = %d secret, %d object; want 0 and 0", client.reads, store.reads)
			}
			if buf.Len() != 0 {
				t.Errorf("the log is not empty: %s", buf.String())
			}
		})
	}
}

func TestHandleCatalogDoor_ReadFaultAnswersInternal(t *testing.T) {
	cc, fc, buf := catalogDoorCRUD(t, nil)
	fc.secretMetaErr = errors.New("down")

	_, resp := askCatalogDoor(t, cc, doorTestNS, doorTestSource, doorTestToken)

	if resp.Code != bus.CodeInternal {
		t.Fatalf("code = %q, want %q", resp.Code, bus.CodeInternal)
	}
	if strings.Contains(buf.String(), doorTestToken) {
		t.Errorf("the log holds the request token: %s", buf.String())
	}
}

func TestHandleCatalogDoor_ReadsBothObjects(t *testing.T) {
	cc, fc, _ := catalogDoorCRUD(t, func(fc *fakeConfigCRUDClient, _ *v1alpha1.CatalogSource) {
		delete(fc.secrets, doorTestNS+"/"+doorTestSecret)
	})
	client := &countingDoorClient{fakeConfigCRUDClient: fc}
	store := &countingDoorStore{Backend: cc.Store}
	cc.Client, cc.Store = client, store

	askCatalogDoor(t, cc, doorTestNS, doorTestSource, doorTestToken)

	if client.reads != 1 {
		t.Errorf("secret reads = %d, want 1", client.reads)
	}
	if store.reads != 1 {
		t.Errorf("object reads = %d, want 1", store.reads)
	}
}
