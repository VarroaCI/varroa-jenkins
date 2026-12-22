package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// failingGetStore answers every object read with an error that is not a
// not-found error.
type failingGetStore struct{ crdstore.Backend }

func (failingGetStore) GetObject(context.Context, schema.GroupVersionResource, string, string) (*unstructured.Unstructured, error) {
	return nil, errors.New("apiserver is not available")
}

func tenantDoorFixture(t *testing.T, status *v1alpha1.TenantPipelinesStatus) *ConfigCRUD {
	t.Helper()
	cc, st := newTestConfigCRUD(newFakeClient(), "test-ns", nil)
	off := false
	crdstore.MustSeed(st, &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{
			Triggers: &v1alpha1.TenantTriggersSpec{CommentPattern: "^/retest$", ChecksRerun: &off},
		}},
		Status: v1alpha1.TenantStatus{
			Pipelines: status,
			Placement: &v1alpha1.TenantPlacementStatus{Cluster: "member-b", CellNamespace: "cells", Cell: "cell-0"},
		},
	})
	return cc
}

func askTenantDoor(t *testing.T, cc *ConfigCRUD, tenant, token string) ([]byte, bus.TenantDoorResponse) {
	t.Helper()
	req, err := json.Marshal(bus.TenantDoorRequest{Tenant: tenant, Token: token})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	raw := cc.HandleTenantDoor(req)
	var resp bus.TenantDoorResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	return raw, resp
}

func TestHandleTenantDoor_MatchingTokenAnswersSecretPlacementAndTriggers(t *testing.T) {
	cc := tenantDoorFixture(t, &v1alpha1.TenantPipelinesStatus{WebhookToken: "tok", WebhookSecret: "secret"})
	_, resp := askTenantDoor(t, cc, "payments", "tok")
	if resp.Code != "" || resp.WebhookSecret != "secret" {
		t.Fatalf("code = %q, secret matches = %v", resp.Code, resp.WebhookSecret == "secret")
	}
	if resp.CellNamespace != "cells" || resp.Cell != "cell-0" {
		t.Fatalf("cell = %s/%s, want cells/cell-0", resp.CellNamespace, resp.Cell)
	}
	if resp.CommentPattern != "^/retest$" || resp.ChecksRerun == nil || *resp.ChecksRerun {
		t.Fatalf("triggers = %q %v, want the spec values", resp.CommentPattern, resp.ChecksRerun)
	}
}

// TestHandleTenantDoor_RefusalsAreIdentical pins that a caller cannot tell an
// unknown Tenant from a wrong token, and that no refusal carries the secret.
func TestHandleTenantDoor_RefusalsAreIdentical(t *testing.T) {
	cc := tenantDoorFixture(t, &v1alpha1.TenantPipelinesStatus{WebhookToken: "tok", WebhookSecret: "secret"})
	want, resp := askTenantDoor(t, cc, "absent", "tok")
	if resp.Code != bus.CodeNotFound {
		t.Fatalf("code = %q, want %q", resp.Code, bus.CodeNotFound)
	}
	for _, token := range []string{"wrong", ""} {
		if got, _ := askTenantDoor(t, cc, "payments", token); !bytes.Equal(got, want) {
			t.Errorf("token %q reply = %s, want %s", token, got, want)
		}
	}
	noToken := tenantDoorFixture(t, &v1alpha1.TenantPipelinesStatus{WebhookSecret: "secret"})
	if got, _ := askTenantDoor(t, noToken, "payments", ""); !bytes.Equal(got, want) {
		t.Errorf("empty stored token reply = %s, want %s", got, want)
	}
	noStatus := tenantDoorFixture(t, nil)
	if got, _ := askTenantDoor(t, noStatus, "payments", ""); !bytes.Equal(got, want) {
		t.Errorf("no pipelines status reply = %s, want %s", got, want)
	}
}

func TestHandleTenantDoor_ReadFaultAnswersInternal(t *testing.T) {
	cc := tenantDoorFixture(t, nil)
	cc.Store = failingGetStore{cc.Store}
	if _, resp := askTenantDoor(t, cc, "payments", "tok"); resp.Code != bus.CodeInternal {
		t.Fatalf("code = %q, want %q", resp.Code, bus.CodeInternal)
	}
}

func TestHandleTenantDoor_InvalidRequest(t *testing.T) {
	cc := tenantDoorFixture(t, nil)
	if _, resp := askTenantDoor(t, cc, "", "tok"); resp.Code != bus.CodeInvalid {
		t.Fatalf("code = %q, want %q", resp.Code, bus.CodeInvalid)
	}
}
