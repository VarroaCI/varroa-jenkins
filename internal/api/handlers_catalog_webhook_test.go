package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// catalogPushBody is a push of main to the source of the door fakes.
const catalogPushBody = `{"ref":"refs/heads/main","after":"abc","repository":{"full_name":"Org/Catalog","default_branch":"main"}}`

// doorClusters answers the cluster list of the door tests.
type doorClusters struct {
	Brood
	err error
}

func (d doorClusters) Clusters(context.Context) ([]ClusterInfo, error) {
	return []ClusterInfo{{ClusterInfo: bus.ClusterInfo{Name: "core"}}, {ClusterInfo: bus.ClusterInfo{Name: "cluster-b"}}}, d.err
}

// catalogDoorBrood answers the door check and records each sync request.
type catalogDoorBrood struct {
	ConfigBrood
	doorErr, syncErr error
	doors            int
	syncs            []bus.CatalogSyncRequest
}

func (f *catalogDoorBrood) CatalogDoor(_ context.Context, _, _, name, token string) (bus.CatalogDoorResponse, error) {
	f.doors++
	if f.doorErr != nil {
		return bus.CatalogDoorResponse{}, f.doorErr
	}
	if token != "tok" || name != "src" {
		return bus.CatalogDoorResponse{}, &BroodError{Code: bus.CodeNotFound}
	}
	return bus.CatalogDoorResponse{Secret: "sec", RepoURL: "git@forge.example.com:org/catalog.git", Revision: "main"}, nil
}

func (f *catalogDoorBrood) SyncCatalogSource(_ context.Context, _ string, req bus.CatalogSyncRequest) error {
	f.syncs = append(f.syncs, req)
	return f.syncErr
}

// catalogDoorServer builds a Server whose log writes to logs.
func catalogDoorServer(brood Brood, cb ConfigBrood, logs *bytes.Buffer) *Server {
	return &Server{deps: &Dependencies{
		Brood:       brood,
		ConfigBrood: cb,
		Logger:      slog.New(slog.NewTextHandler(logs, nil)),
	}}
}

// catalogHeaders returns the headers of a delivery of forge with event. The
// signature covers body with the secret "sec".
func catalogHeaders(forge, event string, body []byte) map[string]string {
	switch forge {
	case "github":
		return map[string]string{
			"X-GitHub-Event":      event,
			"X-GitHub-Delivery":   "delivery-1",
			"X-Hub-Signature-256": githubSignature("sec", body),
		}
	case "gitea":
		return map[string]string{"X-Gitea-Event": event, "X-Gitea-Signature": giteaHexSignature("sec", body)}
	case "forgejo":
		return map[string]string{"X-Forgejo-Event": event, "X-Forgejo-Signature": giteaHexSignature("sec", body)}
	}
	return nil
}

func postCatalogDoor(srv *Server, path string, headers map[string]string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.HandleHibernationDispatch(rec, req)
	return rec
}

// TestPushMatchesSource checks the ref rules of a source.
func TestPushMatchesSource(t *testing.T) {
	const url = "https://forge.example.com/org/catalog.git"
	tests := []struct {
		name     string
		repoURL  string
		revision string
		push     forgeDelivery
		want     bool
	}{
		{name: "branch of the revision", repoURL: url, revision: "main", push: forgeDelivery{Ref: "refs/heads/main", Repository: ghRepository{FullName: "org/catalog"}}, want: true},
		{name: "tag of the same name", repoURL: url, revision: "main", push: forgeDelivery{Ref: "refs/tags/main", Repository: ghRepository{FullName: "org/catalog"}}, want: true},
		{name: "other branch", repoURL: url, revision: "main", push: forgeDelivery{Ref: "refs/heads/dev", Repository: ghRepository{FullName: "org/catalog"}}, want: false},
		{name: "default branch", repoURL: url, push: forgeDelivery{Ref: "refs/heads/trunk", Repository: ghRepository{FullName: "org/catalog", DefaultBranch: "trunk"}}, want: true},
		{name: "no default branch named", repoURL: url, push: forgeDelivery{Ref: "refs/heads/", Repository: ghRepository{FullName: "org/catalog"}}, want: false},
		{name: "full ref revision", repoURL: url, revision: "refs/heads/main", push: forgeDelivery{Ref: "refs/heads/main", Repository: ghRepository{FullName: "org/catalog"}}, want: true},
		{name: "pinned commit revision", repoURL: url, revision: "0123456789abcdef0123456789abcdef01234567", push: forgeDelivery{Ref: "refs/heads/main", Repository: ghRepository{FullName: "org/catalog"}}, want: false},
		{name: "deleted ref", repoURL: url, revision: "main", push: forgeDelivery{Ref: "refs/heads/main", Deleted: true, Repository: ghRepository{FullName: "org/catalog"}}, want: false},
		{name: "zero after", repoURL: url, revision: "main", push: forgeDelivery{Ref: "refs/heads/main", After: "0000000000000000000000000000000000000000", Repository: ghRepository{FullName: "org/catalog"}}, want: false},
		{name: "no ref", repoURL: url, revision: "main", push: forgeDelivery{Repository: ghRepository{FullName: "org/catalog"}}, want: false},
		{name: "no full name", repoURL: url, revision: "main", push: forgeDelivery{Ref: "refs/heads/main"}, want: false},
		{name: "scp form and case", repoURL: "git@forge.example.com:org/catalog.git", revision: "main", push: forgeDelivery{Ref: "refs/heads/main", Repository: ghRepository{FullName: "Org/Catalog"}}, want: true},
		{name: "other owner", repoURL: "https://forge.example.com/my-org/catalog", revision: "main", push: forgeDelivery{Ref: "refs/heads/main", Repository: ghRepository{FullName: "org/catalog"}}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pushMatchesSource(tt.push, tt.repoURL, tt.revision); got != tt.want {
				t.Errorf("pushMatchesSource() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCatalogWebhook_ThreeForges checks that a signed push of each forge syncs
// the source once, and that one changed byte refuses the request.
func TestCatalogWebhook_ThreeForges(t *testing.T) {
	body := []byte(catalogPushBody)
	path := v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "src")
	for _, forge := range []string{"github", "gitea", "forgejo"} {
		t.Run(forge, func(t *testing.T) {
			var logs bytes.Buffer
			door := &catalogDoorBrood{}
			srv := catalogDoorServer(doorClusters{}, door, &logs)
			rec := postCatalogDoor(srv, path, catalogHeaders(forge, "push", body), body)
			if rec.Code != http.StatusAccepted || rec.Body.String() != `{"status":"accepted"}` {
				t.Fatalf("status = %d, body = %s; want 202 accepted", rec.Code, rec.Body)
			}
			if len(door.syncs) != 1 || door.syncs[0].Trigger != bus.CatalogSyncTriggerWebhook {
				t.Fatalf("syncs = %+v, want one webhook sync", door.syncs)
			}
			changed := append(append([]byte{}, body...), ' ')
			if rec := postCatalogDoor(srv, path, catalogHeaders(forge, "push", body), changed); rec.Code != http.StatusUnauthorized {
				t.Errorf("changed body status = %d, want 401", rec.Code)
			}
		})
	}
}

// TestCatalogWebhook_RefusalsAreIdentical checks that each refusal of the token,
// the source, the cluster, and the signature gives the same answer and writes
// no log line.
func TestCatalogWebhook_RefusalsAreIdentical(t *testing.T) {
	body := []byte(catalogPushBody)
	good := catalogHeaders("github", "push", body)
	tests := []struct {
		name    string
		path    string
		headers map[string]string
	}{
		{name: "wrong token", path: v1alpha1.CatalogWebhookPath("bad", "core", "tenant-a", "src"), headers: good},
		{name: "unknown source", path: v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "other"), headers: good},
		{name: "wrong signature", path: v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "src"), headers: map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": "sha256=00"}},
		{name: "no signature", path: v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "src"), headers: map[string]string{"X-GitHub-Event": "push"}},
		{name: "gitlab token", path: v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "src"), headers: map[string]string{"X-Gitlab-Event": "Push Hook", "X-Gitlab-Token": "sec"}},
		{name: "no forge header", path: v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "src"), headers: nil},
		{name: "unknown cluster", path: v1alpha1.CatalogWebhookPath("tok", "nope", "tenant-a", "src"), headers: good},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			door := &catalogDoorBrood{}
			srv := catalogDoorServer(doorClusters{}, door, &logs)
			rec := postCatalogDoor(srv, tt.path, tt.headers, body)
			if rec.Code != http.StatusUnauthorized || rec.Body.String() != `{"error":"unauthorized"}` {
				t.Errorf("status = %d, body = %s; want 401 unauthorized", rec.Code, rec.Body)
			}
			if len(door.syncs) != 0 {
				t.Errorf("syncs = %d, want none", len(door.syncs))
			}
			if logs.Len() != 0 {
				t.Errorf("log = %q, want none", logs.String())
			}
		})
	}
}

// TestCatalogWebhook_WildcardClusterReachesNoBus checks that a cluster name that
// is not in the fleet list never reaches the door request.
func TestCatalogWebhook_WildcardClusterReachesNoBus(t *testing.T) {
	var logs bytes.Buffer
	door := &catalogDoorBrood{}
	srv := catalogDoorServer(doorClusters{}, door, &logs)
	path := v1alpha1.CatalogWebhookPath("tok", ">", "tenant-a", "src")
	body := []byte(catalogPushBody)
	rec := postCatalogDoor(srv, path, catalogHeaders("github", "push", body), body)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
	if door.doors != 0 {
		t.Errorf("CatalogDoor calls = %d, want none", door.doors)
	}
}

// TestCatalogWebhook_OtherAnswers checks the answers of the requests that are
// not a refusal of a credential.
func TestCatalogWebhook_OtherAnswers(t *testing.T) {
	body := []byte(catalogPushBody)
	const good = "/hibernation/tok/clusters/core/ns/tenant-a/catalogsources/src"
	ok := doorClusters{}
	tests := []struct {
		name      string
		brood     Brood
		door      *catalogDoorBrood
		method    string
		path      string
		headers   map[string]string
		body      []byte
		want      int
		wantAllow string
		wantSyncs int
	}{
		{name: "sub-path", brood: ok, door: &catalogDoorBrood{}, path: good + "/extra", headers: catalogHeaders("github", "push", body), body: body, want: http.StatusNotFound},
		{name: "empty token", brood: ok, door: &catalogDoorBrood{}, path: "/hibernation//clusters/core/ns/tenant-a/catalogsources/src", headers: catalogHeaders("github", "push", body), body: body, want: http.StatusNotFound},
		{name: "other action", brood: ok, door: &catalogDoorBrood{}, path: "/hibernation/tok/clusters/core/ns/tenant-a/bogus/src", headers: catalogHeaders("github", "push", body), body: body, want: http.StatusNotFound},
		{name: "GET", brood: ok, door: &catalogDoorBrood{}, method: http.MethodGet, path: good, want: http.StatusMethodNotAllowed, wantAllow: http.MethodPost},
		{name: "body over the limit", brood: ok, door: &catalogDoorBrood{}, path: good, body: bytes.Repeat([]byte("a"), maxWebhookBodyBytes+1), want: http.StatusRequestEntityTooLarge},
		{name: "signed ping", brood: ok, door: &catalogDoorBrood{}, path: good, headers: catalogHeaders("github", "ping", []byte(`{"zen":"ok"}`)), body: []byte(`{"zen":"ok"}`), want: http.StatusOK},
		{name: "signed form body", brood: ok, door: &catalogDoorBrood{}, path: good, headers: catalogHeaders("github", "push", []byte("payload=x")), body: []byte("payload=x"), want: http.StatusBadRequest},
		{name: "other ref", brood: ok, door: &catalogDoorBrood{}, path: good, headers: catalogHeaders("github", "push", []byte(strings.Replace(catalogPushBody, "main", "dev", 1))), body: []byte(strings.Replace(catalogPushBody, "main", "dev", 1)), want: http.StatusOK},
		{name: "cluster list fails", brood: doorClusters{err: errors.New("down")}, door: &catalogDoorBrood{}, path: good, headers: catalogHeaders("github", "push", body), body: body, want: http.StatusServiceUnavailable},
		{name: "no config bus", brood: ok, door: nil, path: good, headers: catalogHeaders("github", "push", body), body: body, want: http.StatusServiceUnavailable},
		{name: "door cluster unreachable", brood: ok, door: &catalogDoorBrood{doorErr: &ErrClusterUnreachable{Cluster: "core", Err: errors.New("no responders")}}, path: good, headers: catalogHeaders("github", "push", body), body: body, want: http.StatusServiceUnavailable},
		{name: "sync not found", brood: ok, door: &catalogDoorBrood{syncErr: &BroodError{Code: bus.CodeNotFound}}, path: good, headers: catalogHeaders("github", "push", body), body: body, want: http.StatusUnauthorized, wantSyncs: 1},
		{name: "sync internal error", brood: ok, door: &catalogDoorBrood{syncErr: &BroodError{Code: bus.CodeInternal}}, path: good, headers: catalogHeaders("github", "push", body), body: body, want: http.StatusServiceUnavailable, wantSyncs: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cb ConfigBrood
			if tt.door != nil {
				cb = tt.door
			}
			var logs bytes.Buffer
			srv := catalogDoorServer(tt.brood, cb, &logs)
			method := tt.method
			if method == "" {
				method = http.MethodPost
			}
			req := httptest.NewRequest(method, tt.path, bytes.NewReader(tt.body))
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			srv.HandleHibernationDispatch(rec, req)
			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d; body = %s", rec.Code, tt.want, rec.Body)
			}
			if tt.wantAllow != "" && rec.Header().Get("Allow") != tt.wantAllow {
				t.Errorf("Allow = %q, want %q", rec.Header().Get("Allow"), tt.wantAllow)
			}
			syncs := 0
			if tt.door != nil {
				syncs = len(tt.door.syncs)
			}
			if syncs != tt.wantSyncs {
				t.Errorf("sync requests = %d, want %d", syncs, tt.wantSyncs)
			}
		})
	}
}

// TestCatalogWebhook_BrokenBodyAnswers400 checks that a body that cannot be read
// answers 400 before any credential check.
func TestCatalogWebhook_BrokenBodyAnswers400(t *testing.T) {
	var logs bytes.Buffer
	door := &catalogDoorBrood{}
	srv := catalogDoorServer(doorClusters{}, door, &logs)
	req := httptest.NewRequest(http.MethodPost, v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "src"),
		iotest.ErrReader(errors.New("closed")))
	rec := httptest.NewRecorder()
	srv.HandleHibernationDispatch(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
	if door.doors != 0 || len(door.syncs) != 0 {
		t.Errorf("door calls = %d, sync requests = %d; want none", door.doors, len(door.syncs))
	}
}

// TestCatalogWebhook_RateLimit checks the limit of accepted pushes of one source.
// Requests with a wrong signature do not count.
func TestCatalogWebhook_RateLimit(t *testing.T) {
	var logs bytes.Buffer
	door := &catalogDoorBrood{}
	srv := catalogDoorServer(doorClusters{}, door, &logs)
	path := v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "src")
	body := []byte(catalogPushBody)
	wrong := map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": "sha256=00"}
	for i := range 100 {
		if rec := postCatalogDoor(srv, path, wrong, body); rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong signature %d = %d, want 401", i, rec.Code)
		}
	}
	for i := range 60 {
		if rec := postCatalogDoor(srv, path, catalogHeaders("github", "push", body), body); rec.Code != http.StatusAccepted {
			t.Fatalf("push %d = %d, want 202", i, rec.Code)
		}
	}
	if rec := postCatalogDoor(srv, path, catalogHeaders("github", "push", body), body); rec.Code != http.StatusTooManyRequests {
		t.Errorf("push 61 = %d, want 429", rec.Code)
	}
	if len(door.syncs) != 60 {
		t.Errorf("sync requests = %d, want 60", len(door.syncs))
	}
	other := v1alpha1.CatalogWebhookPath("tok", "cluster-b", "tenant-a", "src")
	if rec := postCatalogDoor(srv, other, catalogHeaders("github", "push", body), body); rec.Code != http.StatusAccepted {
		t.Errorf("same source on cluster-b = %d, want 202", rec.Code)
	}
}

// TestCatalogWebhook_LogLine checks that one accepted push writes one line with
// the source and the delivery, and neither the token nor the secret.
func TestCatalogWebhook_LogLine(t *testing.T) {
	var logs bytes.Buffer
	door := &catalogDoorBrood{}
	srv := catalogDoorServer(doorClusters{}, door, &logs)
	body := []byte(catalogPushBody)
	rec := postCatalogDoor(srv, v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "src"), catalogHeaders("github", "push", body), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	out := logs.String()
	if strings.Count(out, "\n") != 1 {
		t.Errorf("log lines = %q, want exactly one", out)
	}
	for _, want := range []string{"cluster=core", "namespace=tenant-a", "name=src", "forge=github", "delivery=delivery-1"} {
		if !strings.Contains(out, want) {
			t.Errorf("log %q lacks %q", out, want)
		}
	}
	for _, secret := range []string{"tok", "sec"} {
		if strings.Contains(out, secret) {
			t.Errorf("log %q holds %q", out, secret)
		}
	}
}

// TestCatalogWebhook_PublishesNothing checks that an accepted push publishes no
// webhook or wake message. A sentinel on the same connection marks the end.
func TestCatalogWebhook_PublishesNothing(t *testing.T) {
	conn := tenantQueueTestBus(t)
	seen := make(chan string, 100)
	sub, err := conn.Subscribe(">", func(m *nats.Msg) { seen <- m.Subject })
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	var logs bytes.Buffer
	door := &catalogDoorBrood{}
	srv := catalogDoorServer(doorClusters{}, door, &logs)
	srv.deps.BusConn = conn
	body := []byte(catalogPushBody)
	if rec := postCatalogDoor(srv, v1alpha1.CatalogWebhookPath("tok", "core", "tenant-a", "src"), catalogHeaders("github", "push", body), body); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if err := conn.Publish("sentinel.done", nil); err != nil {
		t.Fatalf("sentinel: %v", err)
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case subj := <-seen:
			if subj == "sentinel.done" {
				return
			}
			if strings.HasPrefix(subj, "webhook.") || strings.HasPrefix(subj, "wake.") {
				t.Errorf("published %q, want no message", subj)
			}
		case <-timeout:
			t.Fatal("sentinel was not delivered")
		}
	}
}
