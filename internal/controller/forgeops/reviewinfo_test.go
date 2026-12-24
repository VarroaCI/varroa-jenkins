package forgeops

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// reviewClient adds the review read to the fake forge client. It records the limit
// of each call, and it answers review or err.
type reviewClient struct {
	*fakeClient
	review forge.Review
	err    error
	limits []int
}

func (r *reviewClient) Review(_ context.Context, _ forge.Repo, _ int, _ int64, _ string, limit int) (forge.Review, error) {
	r.limits = append(r.limits, limit)
	return r.review, r.err
}

func reviewInfoReq() forgeapi.ReviewInfoRequest {
	return forgeapi.ReviewInfoRequest{Tenant: "payments", Repo: testRepoURL, Number: 7, ID: 11, Reviewer: "bob"}
}

func TestBoundReview(t *testing.T) {
	comments := func(n int, body string) (out []forge.ReviewComment) {
		for range n {
			out = append(out, forge.ReviewComment{Path: "a.go", Line: 3, Body: body})
		}
		return out
	}
	for name, c := range map[string]struct {
		in        forge.Review
		comments  int
		truncated bool
	}{
		"a short review": {forge.Review{Reviewer: "bob", Body: "text", URL: "u", Comments: comments(3, "why")}, 3, false},
		"50 comments":    {forge.Review{Comments: comments(50, "why")}, 50, false},
		"51 comments":    {forge.Review{Comments: comments(51, "why")}, 50, true},
		"a long body":    {forge.Review{Body: strings.Repeat("é", forgeapi.MaxReviewInfoBytes), Comments: comments(1, "why")}, 0, true},
		"long comments":  {forge.Review{Body: "text", Comments: comments(5, strings.Repeat("x", 5000))}, 4, true},
		"no text":        {forge.Review{Reviewer: "bob"}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			got := boundReview(c.in)
			size := len(got.Body)
			for _, rc := range got.Comments {
				size += len(rc.Path) + len(rc.Body)
			}
			if !got.OK || len(got.Comments) != c.comments || got.Truncated != c.truncated || size > forgeapi.MaxReviewInfoBytes || !utf8.ValidString(got.Body) {
				t.Errorf("%d comments, truncated %t, %d bytes", len(got.Comments), got.Truncated, size)
			}
		})
	}
}

// TestBoundReview_CutsNoCharacter checks that the cut of a text by bytes keeps each
// UTF-8 character whole.
func TestBoundReview_CutsNoCharacter(t *testing.T) {
	// 16383 ASCII bytes put the limit inside the two-byte character that follows.
	body := strings.Repeat("a", forgeapi.MaxReviewInfoBytes-1) + "é" + "tail"
	got := boundReview(forge.Review{Body: body})
	if !got.Truncated || !utf8.ValidString(got.Body) || len(got.Body) > forgeapi.MaxReviewInfoBytes {
		t.Fatalf("body of %d bytes, truncated %t, valid %t", len(got.Body), got.Truncated, utf8.ValidString(got.Body))
	}
}

func TestReviewInfo(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	c := &reviewClient{fakeClient: pushable(), review: forge.Review{Reviewer: "bob", Body: "text", URL: "u",
		Comments: []forge.ReviewComment{{Path: "a.go", Line: 3, Body: "why"}}}}
	oneWriter(fx, c.fakeClient)
	fx.clients[forge.NewToken([]byte("tok-a"))] = c

	got := fx.ops.ReviewInfo(context.Background(), reviewInfoReq())
	want := forgeapi.ReviewInfoReply{Status: forgeapi.Status{OK: true}, Author: "bob", Body: "text", URL: "u",
		Comments: []forgeapi.ReviewComment{{Path: "a.go", Line: 3, Body: "why"}}}
	if got.Status != want.Status || got.Author != want.Author || got.Body != want.Body || got.URL != want.URL ||
		len(got.Comments) != 1 || got.Comments[0] != want.Comments[0] || got.Truncated {
		t.Fatalf("reply %+v, want %+v", got, want)
	}
	if len(c.limits) != 1 || c.limits[0] != forgeapi.MaxReviewInfoComments+1 {
		t.Fatalf("limits %v, want one call with %d", c.limits, forgeapi.MaxReviewInfoComments+1)
	}

	t.Run("no reviewer", func(t *testing.T) {
		req := reviewInfoReq()
		req.Reviewer = ""
		if got := fx.ops.ReviewInfo(context.Background(), req); got.OK || got.Code != forgeapi.CodeInvalidRequest {
			t.Fatalf("no reviewer: %+v", got)
		}
	})

	t.Run("unknown review", func(t *testing.T) {
		c.err = forge.ErrNotFound
		defer func() { c.err = nil }()
		if got := fx.ops.ReviewInfo(context.Background(), reviewInfoReq()); got.OK || got.Code != forgeapi.CodeNotFound {
			t.Fatalf("unknown repository or review: %+v", got)
		}
	})

	t.Run("repository no credential reads", func(t *testing.T) {
		fx := newFixture(t, "agents-payments")
		c := &reviewClient{fakeClient: pushable()}
		c.info.Push = false
		c.repoErr = forge.ErrNotFound
		oneWriter(fx, c.fakeClient)
		fx.clients[forge.NewToken([]byte("tok-a"))] = c
		got := fx.ops.ReviewInfo(context.Background(), reviewInfoReq())
		if got.OK || got.Code != forgeapi.CodeForgeAuthFailed {
			t.Fatalf("reply %+v; want code forge_auth_failed", got)
		}
		if len(c.limits) != 0 {
			t.Fatalf("the review was read %d times, want none", len(c.limits))
		}
	})

	t.Run("no review read", func(t *testing.T) {
		fx2 := newFixture(t, "agents-payments")
		oneWriter(fx2, pushable())
		if got := fx2.ops.ReviewInfo(context.Background(), reviewInfoReq()); got.OK || got.Code != forgeapi.CodeForgeUnsupported {
			t.Fatalf("a client with no review read: %+v", got)
		}
	})
}
