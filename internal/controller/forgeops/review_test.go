package forgeops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// postedReview is one CreateReview call.
type postedReview struct {
	number   int
	commit   string
	body     string
	comments []forge.ReviewComment
}

// pullClient adds the pull request calls to the fake forge client. errs holds the
// answer of each CreateReview call in order.
type pullClient struct {
	*fakeClient
	pull    forge.PullInfo
	pullErr error
	errs    []error
	posts   []postedReview
}

func (p *pullClient) PullRequest(context.Context, forge.Repo, int) (forge.PullInfo, error) {
	return p.pull, p.pullErr
}

func (p *pullClient) CreateReview(_ context.Context, _ forge.Repo, number int, commit, body string, comments []forge.ReviewComment) (string, error) {
	p.posts = append(p.posts, postedReview{number, commit, body, comments})
	if n := len(p.posts); n <= len(p.errs) && p.errs[n-1] != nil {
		return "", p.errs[n-1]
	}
	return testRepoURL + "/pulls/7#review", nil
}

const testFooter = "Posted by the Varroa task review, run r-1."

func reviewReq() forgeapi.ReviewRequest {
	return forgeapi.ReviewRequest{
		Tenant: "payments", Repo: testRepoURL, Number: 7, Commit: testSHA, Body: "summary",
		Comments: []forgeapi.ReviewComment{{Path: "a.go", Line: 3, Body: "nit"}},
		Actor:    "agent:default/payments/tasks/review", SessionID: "r-1", Footer: testFooter,
	}
}

func oneReviewer(fx *fixture, c *pullClient) {
	oneWriter(fx, c.fakeClient)
	fx.clients[forge.NewToken([]byte("tok-a"))] = c
}

func TestPullInfo(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	c := &pullClient{fakeClient: pushable(), pull: forge.PullInfo{State: forge.PullOpen, URL: "https://forge.example/o/r/pulls/7",
		HeadSHA: "h", HeadRef: "f", BaseSHA: "b", BaseRef: "main", Fork: true}}
	c.info.Push = false
	// The base branch moved after the start head, so TargetSHA is newer than BaseSHA.
	c.branches = map[string]string{"main": "b2"}
	oneReviewer(fx, c)
	req := forgeapi.PullInfoRequest{Tenant: "payments", Repo: testRepoURL, Number: 7}
	got := fx.ops.PullInfo(context.Background(), req)
	want := forgeapi.PullInfoReply{Status: forgeapi.Status{OK: true}, State: forge.PullOpen, URL: "https://forge.example/o/r/pulls/7",
		HeadSHA: "h", HeadRef: "f", BaseSHA: "b", BaseRef: "main", TargetSHA: "b2", Fork: true}
	if got != want {
		t.Fatalf("reply %+v, want %+v", got, want)
	}
	c.branches = map[string]string{}
	if got := fx.ops.PullInfo(context.Background(), req); got.OK || got.Code != forgeapi.CodeNotFound {
		t.Fatalf("absent base branch: %+v", got)
	}
	c.branches = map[string]string{"main": "b2"}
	c.pullErr = forge.ErrNotFound
	if got := fx.ops.PullInfo(context.Background(), req); got.OK || got.Code != forgeapi.CodeNotFound {
		t.Fatalf("missing pull request: %+v", got)
	}
	req.Number = 0
	if got := fx.ops.PullInfo(context.Background(), req); got.Code != forgeapi.CodeInvalidRequest {
		t.Fatalf("number 0: %+v", got)
	}
}

func TestReview_PostsLineComments(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	c := &pullClient{fakeClient: pushable()}
	c.info.Push = false
	oneReviewer(fx, c)
	rep := fx.ops.Review(context.Background(), reviewReq())
	if !rep.OK || rep.URL == "" || len(c.posts) != 1 {
		t.Fatalf("reply %+v, posts %d", rep, len(c.posts))
	}
	p := c.posts[0]
	if p.number != 7 || p.commit != testSHA || len(p.comments) != 1 || p.comments[0] != (forge.ReviewComment{Path: "a.go", Line: 3, Body: "nit"}) {
		t.Fatalf("post %+v", p)
	}
	if !strings.HasPrefix(p.body, "summary") || !strings.HasSuffix(p.body, testFooter) {
		t.Fatalf("body %q", p.body)
	}
	log := fx.logBuf.String()
	if strings.Contains(log, "summary") || strings.Contains(log, "nit") || strings.Contains(log, "tok-a") {
		t.Fatalf("the log holds review text or a credential: %s", log)
	}
}

func TestReview_RefusedLineCommentsBecomeText(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	c := &pullClient{fakeClient: pushable(), errs: []error{forge.ErrConflict}}
	oneReviewer(fx, c)
	rep := fx.ops.Review(context.Background(), reviewReq())
	if !rep.OK || len(c.posts) != 2 {
		t.Fatalf("reply %+v, posts %d", rep, len(c.posts))
	}
	p := c.posts[1]
	if len(p.comments) != 0 || !strings.Contains(p.body, "a.go:3") || !strings.Contains(p.body, "nit") || !strings.HasSuffix(p.body, testFooter) {
		t.Fatalf("second post %+v", p)
	}
}

func TestReview_ConflictWithNoLineCommentIsRefused(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	c := &pullClient{fakeClient: pushable(), errs: []error{forge.ErrConflict, forge.ErrConflict}}
	oneReviewer(fx, c)
	req := reviewReq()
	req.Comments = nil
	if rep := fx.ops.Review(context.Background(), req); rep.OK || rep.Code != forgeapi.CodeInvalidRequest || len(c.posts) != 1 {
		t.Fatalf("reply %+v, posts %d", rep, len(c.posts))
	}
}

func TestReview_ForbiddenMovesToTheNextCredential(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	a := &pullClient{fakeClient: pushable(), errs: []error{forge.ErrForbidden}}
	b := &pullClient{fakeClient: pushable()}
	twoCredentials(fx, a, b)
	if rep := fx.ops.Review(context.Background(), reviewReq()); !rep.OK || len(b.posts) != 1 {
		t.Fatalf("reply %+v, posts %d", rep, len(b.posts))
	}
}

func TestReview_OtherErrorStops(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	a := &pullClient{fakeClient: pushable(), errs: []error{errors.New("connection reset")}}
	b := &pullClient{fakeClient: pushable()}
	twoCredentials(fx, a, b)
	if rep := fx.ops.Review(context.Background(), reviewReq()); rep.OK || rep.Code != forgeapi.CodeOutcomeUnknown || len(b.posts) != 0 {
		t.Fatalf("reply %+v, posts %d", rep, len(b.posts))
	}
	// A request that never left the operator has a known result.
	a.posts, a.errs = nil, []error{fmt.Errorf("dial: %w", forge.ErrNotSent)}
	if rep := fx.ops.Review(context.Background(), reviewReq()); rep.OK || rep.Code != forgeapi.CodeForgeUnreachable || len(b.posts) != 0 {
		t.Fatalf("not sent: reply %+v, posts %d", rep, len(b.posts))
	}
}

// TestReview_ForgeStoresAndLosesTheAnswer runs the real client against a forge
// that stores the review before it fails.
func TestReview_ForgeStoresAndLosesTheAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		status int // 0 means that the forge never answers
		want   string
		stored int
	}{
		"stores and answers 504": {http.StatusGatewayTimeout, forgeapi.CodeOutcomeUnknown, 1},
		"stores and answers 502": {http.StatusBadGateway, forgeapi.CodeOutcomeUnknown, 1},
		"never answers":          {0, forgeapi.CodeOutcomeUnknown, 1},
		// The second request holds the line comments as text.
		"refuses with 422": {http.StatusUnprocessableEntity, forgeapi.CodeInvalidRequest, 2},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		var posts atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `{"default_branch":"main","permissions":{"push":true,"pull":true}}`)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			posts.Add(1)
			if tc.status == 0 {
				cancel()
				<-r.Context().Done()
				return
			}
			w.WriteHeader(tc.status)
		}))
		fx := newFixture(t, "agents-payments")
		oneWriter(fx, pushable())
		h := srv.Client()
		tr := h.Transport.(*http.Transport).Clone()
		tr.TLSClientConfig.ServerName = "example.com"
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}
		h.Transport = tr
		fx.ops.newClient = func(kind forge.Kind, host string, tok forge.Token, _ *http.Client) forge.Client {
			return forge.New(kind, host, tok, h)
		}
		rep := fx.ops.Review(ctx, reviewReq())
		if rep.OK || rep.Code != tc.want || int(posts.Load()) != tc.stored {
			t.Errorf("%s: reply %+v, %d posts; want %s and %d", name, rep, posts.Load(), tc.want, tc.stored)
		}
		cancel()
		tr.CloseIdleConnections()
		srv.Close()
	}
}

func TestReview_InvalidRequest(t *testing.T) {
	for name, mutate := range map[string]func(*forgeapi.ReviewRequest){
		"no tenant":     func(r *forgeapi.ReviewRequest) { r.Tenant = "" },
		"no number":     func(r *forgeapi.ReviewRequest) { r.Number = 0 },
		"branch commit": func(r *forgeapi.ReviewRequest) { r.Commit = "main" },
		"no footer":     func(r *forgeapi.ReviewRequest) { r.Footer = "" },
		"long body":     func(r *forgeapi.ReviewRequest) { r.Body = strings.Repeat("x", forgeapi.MaxReviewBody+1) },
		"line zero":     func(r *forgeapi.ReviewRequest) { r.Comments[0].Line = 0 },
		"many comments": func(r *forgeapi.ReviewRequest) {
			r.Comments = make([]forgeapi.ReviewComment, forgeapi.MaxReviewComments+1)
		},
	} {
		fx := newFixture(t, "agents-payments")
		noForgeCall(fx)
		req := reviewReq()
		mutate(&req)
		if rep := fx.ops.Review(context.Background(), req); rep.OK || rep.Code != forgeapi.CodeInvalidRequest {
			t.Errorf("%s: reply %+v", name, rep)
		}
	}
}

// TestReviewText_CutKeepsTheFooter checks the size limit of a text review.
func TestReviewText_CutKeepsTheFooter(t *testing.T) {
	comments := make([]forgeapi.ReviewComment, forgeapi.MaxReviewComments)
	for i := range comments {
		comments[i] = forgeapi.ReviewComment{Path: "a.go", Line: i + 1, Body: strings.Repeat("\u00e9", forgeapi.MaxReviewCommentBody/2)}
	}
	got := reviewText("summary", comments, testFooter)
	if len(got) > maxReviewText || !strings.HasSuffix(got, testFooter) || !strings.Contains(got, reviewCutNote) || strings.ToValidUTF8(got, "?") != got {
		t.Fatalf("length %d, end %q", len(got), got[len(got)-80:])
	}
}
