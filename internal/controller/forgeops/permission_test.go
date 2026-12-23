package forgeops

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
)

// permClient adds the collaborator permission read to the fake forge client.
type permClient struct {
	*fakeClient
	permission string
	err        error
	login      string
}

func (p *permClient) CollaboratorPermission(_ context.Context, _ forge.Repo, login string) (string, error) {
	p.login = login
	return p.permission, p.err
}

func permReq(login string) forgeapi.PermissionRequest {
	return forgeapi.PermissionRequest{Tenant: "payments", Repo: testRepoURL, Login: login}
}

func TestPermission_ReturnsForgePermission(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	fx.kind = forge.KindGitHub
	c := &permClient{fakeClient: pushable(), permission: "write"}
	oneWriter(fx, c.fakeClient)
	fx.clients[forge.NewToken([]byte("tok-a"))] = c
	rep := fx.ops.Permission(context.Background(), permReq("alice"))
	if !rep.OK || rep.Permission != "write" {
		t.Fatalf("reply %+v", rep)
	}
	if c.login != "alice" {
		t.Fatalf("login sent = %q, want alice", c.login)
	}
}

func TestPermission_InvalidLogin(t *testing.T) {
	for _, login := range []string{"", "a/b", "-lead", "has space", strings.Repeat("a", 101), "helper[bot]", ".."} {
		fx := newFixture(t, "agents-payments")
		noForgeCall(fx)
		if rep := fx.ops.Permission(context.Background(), permReq(login)); rep.OK || rep.Code != forgeapi.CodeInvalidRequest {
			t.Fatalf("login %q: reply %+v, want invalid_request", login, rep)
		}
	}
}

func TestPermission_NoMatchingCredential(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	rep := fx.ops.Permission(context.Background(), permReq("alice"))
	if rep.OK || rep.Code != forgeapi.CodeNoMatchingCredential {
		t.Fatalf("reply %+v, want no_matching_credential", rep)
	}
}

func TestPermission_ClientWithoutReaderUnsupported(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	fx.kind = forge.KindGitHub
	oneWriter(fx, pushable())
	rep := fx.ops.Permission(context.Background(), permReq("alice"))
	if rep.OK || rep.Code != forgeapi.CodeForgeUnsupported {
		t.Fatalf("reply %+v, want forge_unsupported", rep)
	}
}

func TestPermission_ForgeErrorMapped(t *testing.T) {
	fx := newFixture(t, "agents-payments")
	fx.kind = forge.KindGitHub
	c := &permClient{fakeClient: pushable(), err: errors.New("boom")}
	oneWriter(fx, c.fakeClient)
	fx.clients[forge.NewToken([]byte("tok-a"))] = c
	rep := fx.ops.Permission(context.Background(), permReq("alice"))
	if rep.OK || rep.Code != forgeapi.CodeForgeUnreachable {
		t.Fatalf("reply %+v, want forge_unreachable", rep)
	}
}

// TestPermission_Logins checks that a user name with a dot or an underscore
// reaches the forge. Gitea and Forgejo permit both, and a managed GitHub user
// holds an underscore.
func TestPermission_Logins(t *testing.T) {
	for _, kind := range []forge.Kind{forge.KindGitHub, forge.KindGitea} {
		for _, login := range []string{"ann.lee", "ann_lee", "_ann", strings.Repeat("a", 40)} {
			fx := newFixture(t, "agents-payments")
			fx.kind = kind
			c := &permClient{fakeClient: pushable(), permission: "write"}
			oneWriter(fx, c.fakeClient)
			fx.clients[forge.NewToken([]byte("tok-a"))] = c
			if rep := fx.ops.Permission(context.Background(), permReq(login)); !rep.OK || c.login != login {
				t.Fatalf("%s login %q: reply %+v, sent %q", kind, login, rep, c.login)
			}
		}
	}
}

// TestPermission_ForbiddenMovesToTheNextCredential checks the fallback. The first
// readable credential has no administration access, and the second has it.
func TestPermission_ForbiddenMovesToTheNextCredential(t *testing.T) {
	for _, kind := range []forge.Kind{forge.KindGitHub, forge.KindGitea} {
		fx := newFixture(t, "agents-payments")
		fx.kind = kind
		a := &permClient{fakeClient: pushable(), err: forge.ErrForbidden}
		b := &permClient{fakeClient: pushable(), permission: "admin"}
		twoCredentials(fx, a, b)
		if rep := fx.ops.Permission(context.Background(), permReq("alice")); !rep.OK || rep.Permission != "admin" {
			t.Fatalf("%s: reply %+v", kind, rep)
		}
	}
}

// TestPermission_EachCredentialRefused checks the definite answer when the forge
// refuses each credential, and that a fault of one credential stays a fault.
func TestPermission_EachCredentialRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		a, b, probe error
		want        string
	}{
		"403 and 403":            {a: forge.ErrForbidden, b: forge.ErrForbidden, want: forgeapi.CodePermissionUnreadable},
		"403 and 404":            {a: forge.ErrForbidden, b: forge.ErrNotFound, want: forgeapi.CodePermissionUnreadable},
		"403 and a fault":        {a: forge.ErrForbidden, b: errors.New("boom"), want: forgeapi.CodeForgeUnreachable},
		"403 and a 5xx":          {a: forge.ErrForbidden, b: &forge.StatusError{Status: 502}, want: forgeapi.CodeForgeUnreachable},
		"403 and a rate limit":   {a: forge.ErrForbidden, b: &forge.RateLimitError{}, want: forgeapi.CodeForgeUnreachable},
		"403 and a failed probe": {a: forge.ErrForbidden, probe: errors.New("boom"), want: forgeapi.CodeForgeUnreachable},
	} {
		fx := newFixture(t, "agents-payments")
		a := &permClient{fakeClient: pushable(), err: tc.a}
		b := &permClient{fakeClient: pushable(), permission: "admin", err: tc.b}
		b.repoErr = tc.probe
		twoCredentials(fx, a, b)
		if rep := fx.ops.Permission(context.Background(), permReq("alice")); rep.OK || rep.Code != tc.want {
			t.Errorf("%s: reply %+v, want %s", name, rep, tc.want)
		}
	}
}
