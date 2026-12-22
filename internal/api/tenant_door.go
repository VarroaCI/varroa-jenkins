package api

import (
	"context"
	"net/http"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// openTenantDoor finds the Tenant that a webhook URL names and checks the door
// token. It answers the Tenant and the cluster that holds it with status 200.
// Status 401 covers an unknown Tenant and a wrong token alike. Status 503 means
// that the door cannot decide, because the record store or the member operator
// does not answer.
//
// A Tenant of the local cluster wins over a member Tenant of the same name, as
// in TenantResolver. The local read never asks a member after a wrong token.
func (s *Server) openTenantDoor(ctx context.Context, token, tenant string) (*v1alpha1.Tenant, string, int) {
	tm, err := crdstore.Get[v1alpha1.Tenant](ctx, s.deps.Store, tenant, "")
	if k8serrors.IsNotFound(err) {
		return s.openMemberTenantDoor(ctx, token, tenant)
	}
	if err != nil {
		return nil, "", http.StatusUnauthorized
	}
	// An empty stored token means no pipelines tenancy, or credentials that the
	// placement pass has not minted yet.
	if tm.Status.Pipelines == nil || tm.Status.Pipelines.WebhookToken == "" ||
		!constantTimeEqual(token, tm.Status.Pipelines.WebhookToken) {
		return nil, "", http.StatusUnauthorized
	}
	return tm, s.deps.Brood.LocalCluster(), http.StatusOK
}

// openMemberTenantDoor checks the door token of a Tenant that a member cluster
// holds. The placement row names the member, and the operator of that member
// compares the token. The answered Tenant holds only the fields that the door
// reads. Its webhook secret lives for this request and is stored nowhere.
//
// Rows on two or more member clusters are ambiguous and answer 401, because no
// pipeline route serves such a tenant.
func (s *Server) openMemberTenantDoor(ctx context.Context, token, tenant string) (*v1alpha1.Tenant, string, int) {
	if s.deps.RecordStore == nil || s.deps.ConfigBrood == nil {
		return nil, "", http.StatusUnauthorized
	}
	rows, err := s.deps.RecordStore.ListTenantPlacements(ctx, tenant)
	if err != nil {
		s.deps.Logger.Warn("tenant door placement lookup failed", "tenant", tenant, "error", err)
		return nil, "", http.StatusServiceUnavailable
	}
	local := s.deps.Brood.LocalCluster()
	cluster := ""
	for _, row := range rows {
		if !livePlacementRow(row, local) {
			continue
		}
		if cluster != "" {
			s.deps.Logger.Warn("tenant door refused, two member clusters hold the tenant",
				"tenant", tenant, "clusters", []string{cluster, row.Cluster})
			return nil, "", http.StatusUnauthorized
		}
		cluster = row.Cluster
	}
	if cluster == "" {
		return nil, "", http.StatusUnauthorized
	}

	door, err := s.deps.ConfigBrood.TenantDoor(ctx, cluster, tenant, token)
	if err != nil {
		if isConfigNotFound(err) {
			return nil, "", http.StatusUnauthorized
		}
		s.deps.Logger.Warn("tenant door check failed on the member cluster",
			"tenant", tenant, "cluster", cluster, "error", err)
		return nil, "", http.StatusServiceUnavailable
	}
	return &v1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: tenant},
		Spec: v1alpha1.TenantSpec{Pipelines: &v1alpha1.TenantPipelinesSpec{
			Triggers: &v1alpha1.TenantTriggersSpec{
				CommentPattern: door.CommentPattern,
				ChecksRerun:    door.ChecksRerun,
			},
		}},
		Status: v1alpha1.TenantStatus{
			Pipelines: &v1alpha1.TenantPipelinesStatus{WebhookSecret: door.WebhookSecret},
			Placement: &v1alpha1.TenantPlacementStatus{
				Cluster:       cluster,
				CellNamespace: door.CellNamespace,
				Cell:          door.Cell,
			},
		},
	}, cluster, http.StatusOK
}
