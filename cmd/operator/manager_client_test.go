package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// newTestManager builds a manager against api and does not start it. A cached
// read of its client then fails, and a direct read reaches api.
func newTestManager(t *testing.T, api *httptest.Server) manager.Manager {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(&rest.Config{Host: api.URL}, withManagerClient(manager.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		MapperProvider: func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
			mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
			mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
			return mapper, nil
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

// In managedNamespaces mode the operator may not list ConfigMaps in all
// namespaces, so a cached read of one never ends.
func TestManagerClientReadsConfigMapsDirectly(t *testing.T) {
	want := corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "jenkins", Name: "op-groovy-script"},
		Data:       map[string]string{"script": "println 1"},
	}
	var paths []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer api.Close()

	var got corev1.ConfigMap
	if err := newTestManager(t, api).GetClient().Get(t.Context(), crclient.ObjectKeyFromObject(&want), &got); err != nil {
		t.Fatalf("read the ConfigMap: %v", err)
	}
	if got.Data["script"] != "println 1" {
		t.Errorf("script = %q, want the stored script", got.Data["script"])
	}
	if len(paths) != 1 || paths[0] != "GET /api/v1/namespaces/jenkins/configmaps/op-groovy-script" {
		t.Errorf("requests = %q, want one read of the named ConfigMap", paths)
	}
}

func TestManagerClientBoundsItsReads(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	c, ok := newTestManager(t, api).GetClient().(boundedReads)
	if !ok || c.timeout != managerReadTimeout {
		t.Fatalf("the manager client is %T with the timeout %v, want boundedReads with %v", c, c.timeout, managerReadTimeout)
	}
}

// unsyncedReader waits like a cache whose informer never syncs.
type unsyncedReader struct{ crclient.Client }

func (unsyncedReader) Get(ctx context.Context, _ crclient.ObjectKey, _ crclient.Object, _ ...crclient.GetOption) error {
	<-ctx.Done()
	return ctx.Err()
}

func (unsyncedReader) List(ctx context.Context, _ crclient.ObjectList, _ ...crclient.ListOption) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestBoundedReadsEndAWaitForASync(t *testing.T) {
	c := boundedReads{Client: unsyncedReader{}, timeout: 10 * time.Millisecond}
	if err := c.Get(t.Context(), crclient.ObjectKey{Name: "x"}, &corev1.Secret{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Get = %v, want the deadline error", err)
	}
	if err := c.List(t.Context(), &corev1.SecretList{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("List = %v, want the deadline error", err)
	}
}
