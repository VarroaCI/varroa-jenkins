package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// unavailableResolver answers every tenant read with the record store error
// of an unreachable placement read.
type unavailableResolver struct{}

func (unavailableResolver) Resolve(context.Context, *auth.Claims, string) ([]TenantRef, error) {
	return nil, fmt.Errorf("%w: list placements", recordstore.ErrUnavailable)
}

func (unavailableResolver) ResolveRun(context.Context, *auth.Claims, recordstore.Run) (TenantRef, error) {
	return TenantRef{}, nil
}

// TestOpenPullRequest_KeepsTheRecordStoreCode proves the tool passes the
// record_store_unreachable code of a fault on, and does not answer internal.
func TestOpenPullRequest_KeepsTheRecordStoreCode(t *testing.T) {
	authz := pipelineGrantAuthorizer([]string{"read", "write"}, "alpha")
	srv := NewServer(&Dependencies{
		RecordStore:    newFakeRecordReader(),
		TenantResolver: unavailableResolver{},
		Authorizer:     authz,
		ForgeRelay:     unusedForgeRelay{},
		Logger:         quietLogger(),
	})
	_, serr := srv.OpenPullRequest(context.Background(), testClaims(), OpenPullRequestArgs{Tenant: "alpha"})
	if serr == nil || !strings.HasPrefix(serr.Message, codeRecordStoreUnreachable+": ") {
		t.Fatalf("open_pull_request = %v, want the record_store_unreachable code", serr)
	}
}

// failingTenantStore answers each Tenant read with an error that is not
// NotFound, as an API server that does not answer does.
func failingTenantStore(t *testing.T) *crdstore.Fake {
	t.Helper()
	store := crdstore.NewFake()
	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatalf("GVRFor[Tenant]: %v", err)
	}
	store.FailAlways("get", gvr, errors.New("etcdserver: request timed out"))
	return store
}

// unusedForgeRelay fails the test through a nil method call when a tool
// reaches the forge after a resolver fault.
type unusedForgeRelay struct{ ForgeRelay }

// TestFailedTenantRead_TranscriptCheckCannotDecide proves the grant check of
// an open Tenant agent transcript answers grantUnknown when the Tenant read
// fails, so the stream stays open.
func TestFailedTenantRead_TranscriptCheckCannotDecide(t *testing.T) {
	f := newTenantAgentFixture(t)
	sess := f.newTenantSession(t, agent.StateCompleted)
	f.deps.TenantResolver = NewTenantTenantResolver(failingTenantStore(t), fakeResolverBrood{}, f.deps.Authorizer)
	srv := NewServer(f.deps)

	if got := srv.assistantStreamCheck(f.reader, sess, true)(context.Background()); got != grantUnknown {
		t.Fatalf("check = %d, want grantUnknown (%d)", got, grantUnknown)
	}
}

// TestFailedTenantRead_MintsAnswer503 proves the pipelines: and assistant:
// mints answer 503 when the Tenant read fails, so the dashboard keeps trying
// and does not count a refusal. The pipelines: stream answers the same.
func TestFailedTenantRead_MintsAnswer503(t *testing.T) {
	t.Run("pipelines", func(t *testing.T) {
		authz := pipelineGrantAuthorizer([]string{"read"}, "alpha")
		srv := NewServer(&Dependencies{
			RecordStore:    newFakeRecordReader(),
			TenantResolver: NewTenantTenantResolver(failingTenantStore(t), fakeResolverBrood{}, authz),
			Authorizer:     authz,
			RunFanout:      &runFanoutStub{},
			TicketIssuer:   newTicketIssuerForTest(t),
			Logger:         quietLogger(),
		})
		if code := mintStatus(srv, testClaims(), "pipelines:alpha"); code != http.StatusServiceUnavailable {
			t.Fatalf("mint = %d, want 503", code)
		}
		code := openStatus(t, testClaims(), "/pipelines/alpha/stream", func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("tenant", "alpha")
			srv.handleTenantRunStream(w, r)
		})
		if code != http.StatusServiceUnavailable {
			t.Fatalf("stream open = %d, want 503", code)
		}
	})
	t.Run("assistant", func(t *testing.T) {
		f := newTenantAgentFixture(t)
		sess := f.newTenantSession(t, agent.StateCompleted)
		f.deps.TenantResolver = NewTenantTenantResolver(failingTenantStore(t), fakeResolverBrood{}, f.deps.Authorizer)
		f.deps.TicketIssuer = newTicketIssuerForTest(t)
		srv := NewServer(f.deps)
		if code := mintStatus(srv, f.reader, "assistant:"+sess.ID.String()); code != http.StatusServiceUnavailable {
			t.Fatalf("mint = %d, want 503", code)
		}
	})
}

// TestFailedTenantRead_ToolsPassTheFaultOn proves the callers that answer
// one refusal for every resolver error pass a fault on as a 5xx, and never
// answer a wrong 404 or 403.
func TestFailedTenantRead_ToolsPassTheFaultOn(t *testing.T) {
	authz := pipelineGrantAuthorizer([]string{"read", "write"}, "alpha")
	srv := NewServer(&Dependencies{
		RecordStore:    newFakeRecordReader(),
		TenantResolver: NewTenantTenantResolver(failingTenantStore(t), fakeResolverBrood{}, authz),
		Authorizer:     authz,
		ForgeRelay:     unusedForgeRelay{},
		Logger:         quietLogger(),
	})
	ctx := context.Background()

	if _, serr := srv.ReadRepoFile(ctx, testClaims(), ReadRepoFileArgs{Tenant: "alpha"}); serr == nil || serr.Status != http.StatusServiceUnavailable {
		t.Errorf("read_repo_file = %v, want 503", serr)
	}
	if _, serr := srv.OpenPullRequest(ctx, testClaims(), OpenPullRequestArgs{Tenant: "alpha"}); serr == nil || serr.Status != http.StatusServiceUnavailable {
		t.Errorf("open_pull_request = %v, want 503", serr)
	}
	lookup := assistantTenantLookup{s: srv, claims: testClaims()}
	if tenant, err := lookup.TenantTenant(ctx, "alpha"); err == nil {
		t.Errorf("the data level lookup answered %q and no error; it must fail closed", tenant)
	}

	// The note, issue, and webhook callers need a Tenant agent that holds the
	// output. Each case reaches the resolver, so its 503 carries the message.
	f := newTenantAgentFixture(t)
	f.source.items[0].Spec.Outputs = v1alpha1.TenantAgentOutputs{
		Notes: true, Webhook: true, Issues: &v1alpha1.TenantAgentIssueOutput{},
	}
	f.deps.TenantResolver = NewTenantTenantResolver(failingTenantStore(t), fakeResolverBrood{}, f.deps.Authorizer)
	f.deps.ForgeRelay = unusedForgeRelay{}
	f.deps.RunNotePoster = unusedRunNotePoster{}
	f.deps.WebhookEnqueuer = unusedWebhookEnqueuer{}
	tenantSrv := NewServer(f.deps)
	assertFault := func(name string, serr *ServiceError) {
		t.Helper()
		if serr == nil || serr.Status != http.StatusServiceUnavailable || !strings.Contains(serr.Message, "cannot read the tenant now") {
			t.Errorf("%s = %v, want the 503 fault of the failed Tenant read", name, serr)
		}
	}
	_, _, serr := tenantSrv.PostNote(ctx, f.writer, PostNoteArgs{Tenant: "team-a", Job: "app", Body: "note"})
	assertFault("post_note by tenant", serr)
	_, _, serr = tenantSrv.OpenIssue(ctx, f.writer, OpenIssueArgs{Tenant: "team-a", Title: "t", Body: "b"})
	assertFault("open_issue", serr)
	_, _, serr = tenantSrv.SendWebhook(ctx, f.writer, SendWebhookArgs{Tenant: "team-a", Body: json.RawMessage(`{"a":1}`)})
	assertFault("send_webhook", serr)
}

// unusedRunNotePoster fails any call. The failing Tenant read must stop a
// caller before it posts.
type unusedRunNotePoster struct{}

func (unusedRunNotePoster) PostRunNote(context.Context, recordstore.RunNotePostRequest) (recordstore.RunNotePostResponse, error) {
	return recordstore.RunNotePostResponse{}, errors.New("the note was posted past a failed Tenant read")
}

// unusedWebhookEnqueuer fails any call. The failing Tenant read must stop a
// caller before it enqueues.
type unusedWebhookEnqueuer struct{}

func (unusedWebhookEnqueuer) Enqueue(context.Context, recordstore.TenantAgentWebhookRequest) (recordstore.TenantAgentWebhookResponse, error) {
	return recordstore.TenantAgentWebhookResponse{}, errors.New("the webhook was queued past a failed Tenant read")
}
