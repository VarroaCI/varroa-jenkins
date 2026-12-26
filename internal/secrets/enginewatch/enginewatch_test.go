package enginewatch

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

func TestStartFollowsTheObjects(t *testing.T) {
	gvr := v1alpha1.SchemeGroupVersion.WithResource("secretsengines")
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "varroa.dev/v1alpha1", "kind": "SecretsEngine", "metadata": map[string]any{"name": "main"},
		"status": map[string]any{"identity": map[string]any{"issuer": "https://varroa.example.test/api/v1/identity",
			"keys": []any{map[string]any{"kid": "a", "state": "current", "publicKeyPEM": "p", "since": "2030-01-02T03:04:05Z"}}}},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "SecretsEngineList"}, object)
	engines := Start(t.Context(), dyn)
	// The first reads can come before the first list of the informer.
	for range 500 {
		if got, known := engines.Current(); known {
			if len(got) != 1 {
				t.Fatalf("the first list has %d objects, want 1", len(got))
			}
			if id := got[0].Status.Identity; id == nil || len(id.Keys) != 1 || id.Keys[0].KID != "a" || id.Keys[0].Since == nil {
				t.Errorf("identity %+v", id)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the cache does not get the object")
}
