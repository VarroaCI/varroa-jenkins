package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller/sharding"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
	"github.com/varroaci/varroa-jenkins/internal/transport"
)

// raceTickLimit bounds the ticks that a test runs until the StatefulSet
// holds a replica again.
const raceTickLimit = 12

// goneTransport reports no mite for any controller, as after the pod of the
// controller stopped.
type goneTransport struct{ captureTransport }

func (g *goneTransport) Info(_, _ string) (transport.MiteInfo, bool, error) {
	return transport.MiteInfo{}, false, nil
}

// ownerReplica returns the replica that owns ns/mine. Its transport holds no
// mite.
func ownerReplica(client *testClient) *Reconciler {
	ring := sharding.NewRing(256)
	set := sharding.NewShardSet()
	set.Add(ring.ShardFor("ns/mine"))
	rec := shardedReplica(client, ring, set)
	rec.miteTransport = &goneTransport{}
	return rec
}

// tickUntilScaledUp runs ticks of rec until the StatefulSet prefix holds a
// replica, at most raceTickLimit times.
func tickUntilScaledUp(t *testing.T, rec *Reconciler, client *testClient, prefix string) {
	t.Helper()
	for i := 0; i < raceTickLimit && client.stsReplicas[prefix] != 1; i++ {
		if _, err := rec.Reconcile(context.Background(), mineRequest); err != nil {
			t.Fatalf("tick %d: %v", i+1, err)
		}
	}
}

// storedController reads ns/mine from the store.
func storedController(t *testing.T, client *testClient) *v1alpha1.Controller {
	t.Helper()
	got, err := crdstore.Get[v1alpha1.Controller](context.Background(), client.store, "mine", "ns")
	if err != nil {
		t.Fatalf("read ns/mine: %v", err)
	}
	return got
}

// TestReconcile_WakeAfterHibernateFenceRestoresReplicas covers a wake that
// lands after the scale fence of a hibernate tick and before its end write.
// The end write conflicts, and the StatefulSet is at 0. The fence write must
// store phase Hibernated, so the next tick leaves Hibernated for Pending and
// the StatefulSet holds a replica again.
func TestReconcile_WakeAfterHibernateFenceRestoresReplicas(t *testing.T) {
	client := newTestClientWithBundle()
	client.statusToStore = true
	rec := ownerReplica(client)
	cr := idleConnectedController()
	cr.Status.Hibernated = true
	crdstore.MustSeed(client.store, cr)
	prefix := controllerPrefix(cr)
	client.stsReplicas = map[string]int32{prefix: 1}
	client.stsRV = map[string]int{prefix: 1}
	woke := false
	client.afterScaleFence = func() {
		if woke {
			return
		}
		woke = true
		rec.WakeHibernatedController(context.Background(), "ns", "mine")
	}

	res, err := rec.Reconcile(context.Background(), mineRequest)
	if err != nil {
		t.Fatalf("hibernate tick: %v", err)
	}
	if res.RequeueAfter != tickConflictRequeue {
		t.Fatalf("RequeueAfter = %v, want %v: the end write did not conflict", res.RequeueAfter, tickConflictRequeue)
	}
	if client.stsReplicas[prefix] != 0 {
		t.Fatalf("StatefulSet replicas after the hibernate tick = %d, want 0", client.stsReplicas[prefix])
	}
	got := storedController(t, client)
	if got.Status.Hibernated {
		t.Fatal("status.hibernated = true, want false after the wake")
	}
	if got.Status.Phase != v1alpha1.ControllerPhaseHibernated {
		t.Fatalf("stored phase = %s, want Hibernated from the fence write", got.Status.Phase)
	}

	tickUntilScaledUp(t, rec, client, prefix)
	if client.stsReplicas[prefix] != 1 {
		t.Fatalf("StatefulSet replicas = %d after %d ticks, want 1", client.stsReplicas[prefix], raceTickLimit)
	}
}

// TestReconcile_ScaledDownAwakeControllerProvisionsAgain covers a controller
// that already sits in the state the race leaves: phase Running, the mite
// stream lost, status.hibernated false, no pod, and a StatefulSet at 0. The
// tick must move it to Pending, and provisioning must scale it up.
func TestReconcile_ScaledDownAwakeControllerProvisionsAgain(t *testing.T) {
	client := newTestClientWithBundle()
	client.statusToStore = true
	rec := ownerReplica(client)
	cr := idleConnectedController()
	cr.Status.Phase = v1alpha1.ControllerPhaseRunning
	started := metav1.NewTime(time.Now().Add(-3 * time.Hour))
	cr.Status.ProvisioningStartedAt = &started
	cr.Status.Conditions = append(cr.Status.Conditions, v1alpha1.ControllerCondition{
		Type:               v1alpha1.ConditionMiteConnected,
		Status:             metav1.ConditionFalse,
		Reason:             v1alpha1.ReasonStreamLost,
		LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
	})
	crdstore.MustSeed(client.store, cr)
	prefix := controllerPrefix(cr)
	client.stsReplicas = map[string]int32{prefix: 0}
	client.stsRV = map[string]int{prefix: 1}
	// The mite env of the StatefulSet is current, so no transport env roll
	// moves the controller.
	client.stsContainerEnv = map[string]map[string]string{overlay.MiteContainerName: {
		"VARROA_CA_PEM":   rec.caPEM,
		"VARROA_ENDPOINT": rec.varroaEndpoint,
	}}

	tickUntilScaledUp(t, rec, client, prefix)
	if client.stsReplicas[prefix] != 1 {
		t.Fatalf("StatefulSet replicas = %d after %d ticks, want 1", client.stsReplicas[prefix], raceTickLimit)
	}
}

// TestReconcile_HibernatedControllerStaysScaledDown pins the guard of the
// self-heal: a hibernated controller at 0 replicas stays at 0.
func TestReconcile_HibernatedControllerStaysScaledDown(t *testing.T) {
	client := newTestClientWithBundle()
	client.statusToStore = true
	rec := ownerReplica(client)
	cr := idleConnectedController()
	cr.Status.Phase = v1alpha1.ControllerPhaseHibernated
	cr.Status.Hibernated = true
	crdstore.MustSeed(client.store, cr)
	prefix := controllerPrefix(cr)
	client.stsReplicas = map[string]int32{prefix: 0}

	for i := 0; i < 3; i++ {
		if _, err := rec.Reconcile(context.Background(), mineRequest); err != nil {
			t.Fatalf("tick %d: %v", i+1, err)
		}
	}
	if client.stsReplicas[prefix] != 0 {
		t.Fatalf("StatefulSet replicas = %d, want 0 for a hibernated controller", client.stsReplicas[prefix])
	}
	if got := storedController(t, client); got.Status.Phase != v1alpha1.ControllerPhaseHibernated {
		t.Fatalf("stored phase = %s, want Hibernated", got.Status.Phase)
	}
}
