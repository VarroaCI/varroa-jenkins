package mcp

import (
	"context"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// podLogRecorder is the Kubernetes client of a test. It records the pod that
// each log read names. Its other methods are never called by get_controller_logs.
type podLogRecorder struct {
	controller.ResourceClient
	pods []string
}

func (c *podLogRecorder) StreamPodLogs(_ context.Context, _, podName string, _ corev1.PodLogOptions) (io.ReadCloser, error) {
	c.pods = append(c.pods, podName)
	return io.NopCloser(strings.NewReader("")), nil
}

// A controller whose name starts with a digit reads the pod that the operator
// names. The tool never builds the pod name by hand.
func TestGetControllerLogs_DigitNamedControllerReadsTheOperatorPod(t *testing.T) {
	deps := adminDeps()
	withControllerBrood(deps)
	client := &podLogRecorder{}
	deps.Client = client
	cr := &v1alpha1.Controller{ObjectMeta: metav1.ObjectMeta{
		Name: "1ci", Namespace: "ns", UID: types.UID("abcdef12-0000-0000-0000-000000000000"),
	}}
	crdstore.MustSeed(deps.Store.(*crdstore.Fake), cr)

	tr := callWithClaims(t, deps, mcpAdminClaims, "get_controller_logs", map[string]any{
		"namespace": "ns", "name": "1ci",
	})
	if tr.IsError {
		t.Fatalf("tool errored: %s", toolText(tr))
	}
	want := controller.PodName(cr, 0)
	if want != "c-1ci-abcdef12-0" {
		t.Fatalf("PodName = %q, want c-1ci-abcdef12-0", want)
	}
	if len(client.pods) != 1 || client.pods[0] != want {
		t.Errorf("log reads = %v, want one read of %q", client.pods, want)
	}
}
