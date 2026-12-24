package v1alpha1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestTenantDeepCopyIsolatesStaleNamespaces mutates a deep copy of a populated
// Tenant and asserts the original stays unchanged. DeepCopy for this kind is
// hand-written, so this round trip is its only acceptance.
func TestTenantDeepCopyIsolatesStaleNamespaces(t *testing.T) {
	orig := Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Status: TenantStatus{
			Placement: &TenantPlacementStatus{
				Cluster: "core", Cell: "cell-a", CellNamespace: "cells-ns", Generation: 1,
			},
			Pipelines: &TenantPipelinesStatus{
				WebhookToken: "tok", WebhookSecret: "sec", AgentNamespace: "payments-ns",
			},
			Conditions: []TenantCondition{{
				Type: TenantConditionPlaced, Status: metav1.ConditionTrue, Reason: TenantReasonTenantPlaced,
			}},
			StaleAgentServiceNamespaces: []string{"ns-a", "ns-b"},
			StaleAgentNamespaces:        []string{"agents-a", "agents-b"},
		},
	}

	copied := orig.DeepCopy()
	copied.Status.StaleAgentServiceNamespaces[0] = "changed"
	copied.Status.StaleAgentServiceNamespaces = append(copied.Status.StaleAgentServiceNamespaces, "ns-c")
	copied.Status.StaleAgentNamespaces[0] = "changed"
	copied.Status.StaleAgentNamespaces = append(copied.Status.StaleAgentNamespaces, "agents-c")
	copied.Status.Placement.Cell = "cell-b"

	if orig.Status.StaleAgentServiceNamespaces[0] != "ns-a" {
		t.Errorf("the copy changed the original entry: %v", orig.Status.StaleAgentServiceNamespaces)
	}
	if len(orig.Status.StaleAgentServiceNamespaces) != 2 {
		t.Errorf("the copy changed the original length: %v", orig.Status.StaleAgentServiceNamespaces)
	}
	if orig.Status.Placement.Cell != "cell-a" {
		t.Errorf("the copy changed the original placement: %+v", orig.Status.Placement)
	}
	if orig.Status.StaleAgentNamespaces[0] != "agents-a" || len(orig.Status.StaleAgentNamespaces) != 2 {
		t.Errorf("the copy changed the original stale agent namespaces: %v", orig.Status.StaleAgentNamespaces)
	}
}

// TestTenantDeepCopyKeepsNilStaleNamespaces asserts that an absent list stays
// absent, so a copy never writes an empty list into a status patch.
func TestTenantDeepCopyKeepsNilStaleNamespaces(t *testing.T) {
	orig := Tenant{ObjectMeta: metav1.ObjectMeta{Name: "payments"}}
	if got := orig.DeepCopy().Status.StaleAgentServiceNamespaces; got != nil {
		t.Errorf("the copy holds %v, want nil", got)
	}
	if got := orig.DeepCopy().Status.StaleAgentNamespaces; got != nil {
		t.Errorf("the copy holds stale agent namespaces %v, want nil", got)
	}
}
