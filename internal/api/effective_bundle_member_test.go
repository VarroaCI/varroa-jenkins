package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// starterBrood serves rows and the member clusters member-b and member-c. Their
// operator namespaces are varroa-member and varroa-other. clusterReads counts
// Clusters calls.
type starterBrood struct {
	*storeBrood
	rows         []ClusterController
	clusterReads int
}

func (b *starterBrood) Clusters(context.Context) ([]ClusterInfo, error) {
	b.clusterReads++
	return []ClusterInfo{
		{ClusterInfo: bus.ClusterInfo{Name: "core"}, Core: true, Healthy: true},
		{ClusterInfo: bus.ClusterInfo{Name: "member-b", OperatorNamespace: "varroa-member"}, Healthy: true},
		{ClusterInfo: bus.ClusterInfo{Name: "member-c", OperatorNamespace: "varroa-other"}, Healthy: true},
	}, nil
}

func (b *starterBrood) ListAll(context.Context, string, string) ([]ClusterController, []ClusterFanoutStatus, error) {
	return b.rows, nil, nil
}

func (b *starterBrood) Get(_ context.Context, cluster, ns, name string) (*v1alpha1.Controller, error) {
	for _, r := range b.rows {
		if r.Cluster == cluster && r.CR.Namespace == ns && r.CR.Name == name {
			return r.CR, nil
		}
	}
	return nil, &BroodError{Code: bus.CodeNotFound, Msg: "controller not found"}
}

func starterServer(rows ...ClusterController) (*Server, *starterBrood) {
	store := crdstore.NewFake()
	for _, r := range rows {
		if r.Cluster == "core" {
			crdstore.MustSeed(store, r.CR)
		}
	}
	brood := &starterBrood{storeBrood: newStoreBrood(store, "member-b", "member-c"), rows: rows}
	return NewServer(&Dependencies{
		Store:             store,
		Brood:             brood,
		Authorizer:        adminTestAuthorizer(),
		OperatorNamespace: "varroa-system",
		Logger:            slog.Default(),
	}), brood
}

func starterRow(cluster, name string, ref *v1alpha1.ComposedBundleRef) ClusterController {
	return ClusterController{Cluster: cluster, CR: &v1alpha1.Controller{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant-a"},
		Spec:       v1alpha1.ControllerSpec{ComposedBundleRef: ref},
	}}
}

// listStarterControllers returns the items of a controller list of every cluster.
func listStarterControllers(t *testing.T, srv *Server) []controllerResponse {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/controllers", nil)
	srv.handleControllersFiltered(w, req.WithContext(contextWithClaims(req.Context(), adminClaims)), "")
	if w.Code != http.StatusOK {
		t.Fatalf("list: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var list struct {
		Items []controllerResponse `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	return list.Items
}

// The starter bundle of a controller is in the operator namespace of the
// cluster of that controller, in the list and in the detail.
func TestEffectiveBundle_StarterUsesOperatorNamespaceOfCluster(t *testing.T) {
	want := map[string]effectiveBundleJSON{
		"core/tenant-a/local":      {Name: v1alpha1.StarterBundleName, Namespace: "varroa-system", BuiltIn: true},
		"member-b/tenant-a/remote": {Name: v1alpha1.StarterBundleName, Namespace: "varroa-member", BuiltIn: true},
		"member-b/tenant-a/named":  {Name: "base", Namespace: "tenant-a"},
		"member-c/tenant-a/remote": {Name: v1alpha1.StarterBundleName, Namespace: "varroa-other", BuiltIn: true},
	}
	rows := []ClusterController{
		starterRow("core", "local", nil),
		starterRow("member-b", "remote", nil),
		starterRow("member-b", "named", &v1alpha1.ComposedBundleRef{Name: "base"}),
		starterRow("member-c", "remote", nil),
	}
	srv, _ := starterServer(rows...)

	got := map[string]effectiveBundleJSON{}
	items := listStarterControllers(t, srv)
	for _, it := range items {
		if it.EffectiveBundle == nil {
			t.Fatalf("list %s/%s: no effectiveBundle", it.Cluster, it.Name)
		}
		got[it.Cluster+"/"+it.Namespace+"/"+it.Name] = *it.EffectiveBundle
	}
	if len(items) != len(want) || !maps.Equal(got, want) {
		t.Errorf("list of %d items = %+v, want %+v", len(items), got, want)
	}

	for _, row := range rows {
		key := row.Cluster + "/tenant-a/" + row.CR.Name
		w := httptest.NewRecorder()
		path := fmt.Sprintf("/clusters/%s/controllers/tenant-a/%s", row.Cluster, row.CR.Name)
		req := httptest.NewRequest(http.MethodGet, path, nil)
		srv.handleControllerDetail(w, req.WithContext(contextWithClaims(req.Context(), adminClaims)), row.Cluster, "tenant-a", row.CR.Name)
		if w.Code != http.StatusOK {
			t.Fatalf("detail %s: expected 200, got %d: %s", key, w.Code, w.Body.String())
		}
		var detail controllerDetailResponse
		if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
			t.Fatalf("decode detail %s: %v", key, err)
		}
		if detail.EffectiveBundle == nil || *detail.EffectiveBundle != want[key] {
			t.Errorf("detail %s: effectiveBundle = %+v, want %+v", key, detail.EffectiveBundle, want[key])
		}
	}
}

// The controller list reads the membership one time for each member cluster
// with rows, and never for the core cluster.
func TestEffectiveBundle_ListReadsMembershipOncePerCluster(t *testing.T) {
	const rowsPerCluster = 3
	for _, tc := range []struct {
		clusters []string
		want     int
	}{
		{[]string{"core"}, 0},
		{[]string{"core", "member-b"}, 1},
		{[]string{"core", "member-b", "member-c"}, 2},
	} {
		t.Run(strings.Join(tc.clusters, ","), func(t *testing.T) {
			rows := make([]ClusterController, 0, rowsPerCluster*len(tc.clusters))
			for i := range rowsPerCluster {
				for _, cluster := range tc.clusters {
					rows = append(rows, starterRow(cluster, fmt.Sprintf("c%d", i), nil))
				}
			}
			srv, brood := starterServer(rows...)
			if n := len(listStarterControllers(t, srv)); n != len(rows) {
				t.Fatalf("items = %d, want %d", n, len(rows))
			}
			if brood.clusterReads != tc.want {
				t.Errorf("membership reads = %d, want %d", brood.clusterReads, tc.want)
			}
		})
	}
}
