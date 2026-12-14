package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/auth/local"
	"github.com/varroaci/varroa-jenkins/internal/signing"
)

// sessionCheckDirectory is a local.Directory over two maps that a test edits.
type sessionCheckDirectory struct {
	users  map[string]*v1alpha1.User
	groups map[string][]string
}

func (d *sessionCheckDirectory) User(name string) (*v1alpha1.User, error) {
	return d.users[name], nil
}

func (d *sessionCheckDirectory) GroupsOf(member string) ([]string, error) {
	return d.groups[member], nil
}

const (
	sessionCheckIssuer   = "https://varroa.example"
	sessionCheckClientID = "varroa"
)

// newSessionCheckServer serves the production router behind the auth
// middleware with a real local provider over dir.
func newSessionCheckServer(t *testing.T, dir *sessionCheckDirectory) (*httptest.Server, *signing.Signer) {
	t.Helper()
	signer, err := signing.New()
	if err != nil {
		t.Fatalf("signing.New: %v", err)
	}
	lp := local.New(signer, nil, dir, "varroa-system", sessionCheckIssuer, sessionCheckClientID, time.Hour, "")
	router := NewRouter(&Dependencies{Logger: slog.Default()})
	srv := httptest.NewServer(auth.AuthMiddleware(lp, nil, nil, nil, nil, router, slog.Default()))
	t.Cleanup(srv.Close)
	return srv, signer
}

// localSessionToken signs a local session token for alex with stale groups.
// An empty uid or a zero pwdAt leaves that claim out.
func localSessionToken(t *testing.T, signer *signing.Signer, uid string, pwdAt int64) string {
	t.Helper()
	claims := map[string]any{
		"iss":                sessionCheckIssuer,
		"aud":                sessionCheckClientID,
		"sub":                "alex",
		"preferred_username": "alex",
		"groups":             []string{"varroa-admins"},
		"iat":                time.Now().Unix(),
		"exp":                time.Now().Add(time.Hour).Unix(),
	}
	if uid != "" {
		claims["varroa_uid"] = uid
	}
	if pwdAt != 0 {
		claims["varroa_pwd_at"] = pwdAt
	}
	tok, err := signer.SignJWT(claims)
	if err != nil {
		t.Fatalf("SignJWT: %v", err)
	}
	return tok
}

// checkSession sends one session check with the token as a bearer header.
func checkSession(t *testing.T, srv *httptest.Server, token string) (int, localSessionCheckResponse) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/auth/session", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body localSessionCheckResponse
	if resp.StatusCode == http.StatusOK {
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return resp.StatusCode, body
}

func alexUser(uid string) *v1alpha1.User {
	return &v1alpha1.User{ObjectMeta: metav1.ObjectMeta{Name: "alex", Namespace: "varroa-system", UID: types.UID(uid)}}
}

// The route answers the present groups of the account, not the groups of
// the token, and refuses the session once the account is gone or replaced.
func TestSessionCheck_FollowsTheAccount(t *testing.T) {
	dir := &sessionCheckDirectory{
		users:  map[string]*v1alpha1.User{"alex": alexUser("uid-1")},
		groups: map[string][]string{"alex": {"varroa-admins"}},
	}
	srv, signer := newSessionCheckServer(t, dir)
	token := localSessionToken(t, signer, "uid-1", 0)

	status, body := checkSession(t, srv, token)
	if status != http.StatusOK || body.Subject != "alex" || !slices.Equal(body.Groups, []string{"varroa-admins"}) {
		t.Fatalf("live account: status %d body %+v, want 200 alex [varroa-admins]", status, body)
	}

	dir.groups["alex"] = []string{"developers"}
	status, body = checkSession(t, srv, token)
	if status != http.StatusOK || !slices.Equal(body.Groups, []string{"developers"}) {
		t.Fatalf("demoted account: status %d body %+v, want 200 [developers]", status, body)
	}

	delete(dir.groups, "alex")
	status, body = checkSession(t, srv, token)
	if status != http.StatusOK || body.Groups == nil || len(body.Groups) != 0 {
		t.Fatalf("account without groups: status %d body %+v, want 200 and an empty list", status, body)
	}

	delete(dir.users, "alex")
	if status, _ := checkSession(t, srv, token); status != http.StatusUnauthorized {
		t.Fatalf("deleted account: status %d, want 401", status)
	}

	dir.users["alex"] = alexUser("uid-2")
	if status, _ := checkSession(t, srv, token); status != http.StatusUnauthorized {
		t.Fatalf("account created again: status %d, want 401", status)
	}
}

// A session from before the UID claim gets 401, as on every BFF request.
func TestSessionCheck_RefusesTokenWithoutUID(t *testing.T) {
	dir := &sessionCheckDirectory{
		users:  map[string]*v1alpha1.User{"alex": alexUser("uid-1")},
		groups: map[string][]string{"alex": {"varroa-admins"}},
	}
	srv, signer := newSessionCheckServer(t, dir)
	if status, _ := checkSession(t, srv, localSessionToken(t, signer, "", 0)); status != http.StatusUnauthorized {
		t.Fatalf("token without varroa_uid: status %d, want 401", status)
	}
}

// A password write after the sign-in refuses the session, as on every BFF
// request. A session of the new password passes.
func TestSessionCheck_RefusesSessionOfAnEarlierPassword(t *testing.T) {
	first := time.Now().Add(-time.Hour).Truncate(time.Second)
	user := alexUser("uid-1")
	user.Status.Credentials = &v1alpha1.UserCredentials{LastChanged: &metav1.Time{Time: first}}
	dir := &sessionCheckDirectory{
		users:  map[string]*v1alpha1.User{"alex": user},
		groups: map[string][]string{"alex": {"varroa-admins"}},
	}
	srv, signer := newSessionCheckServer(t, dir)
	old := localSessionToken(t, signer, "uid-1", first.Unix())
	if status, _ := checkSession(t, srv, old); status != http.StatusOK {
		t.Fatalf("session of the present password: status %d, want 200", status)
	}

	second := first.Add(time.Minute)
	user.Status.Credentials.LastChanged = &metav1.Time{Time: second}
	if status, _ := checkSession(t, srv, old); status != http.StatusUnauthorized {
		t.Fatalf("session of the earlier password: status %d, want 401", status)
	}
	if status, _ := checkSession(t, srv, localSessionToken(t, signer, "uid-1", second.Unix())); status != http.StatusOK {
		t.Fatalf("session of the new password: status %d, want 200", status)
	}
}

// The route answers only for a local session sent as a bearer header.
func TestSessionCheck_RefusesOtherCredentials(t *testing.T) {
	srv := NewServer(&Dependencies{Logger: slog.Default()})
	localClaims := &auth.Claims{Subject: "alex", Groups: []string{"varroa-admins"}, UserUID: "uid-1"}
	cases := []struct {
		name   string
		claims *auth.Claims
		header string
		want   int
	}{
		{"local session as bearer", localClaims, "Bearer a.b.c", http.StatusOK},
		{"no claims", nil, "Bearer a.b.c", http.StatusUnauthorized},
		{"claims without a UID", &auth.Claims{Subject: "alex", Groups: []string{"g"}}, "Bearer a.b.c", http.StatusUnauthorized},
		{"api key", localClaims, "Bearer vk_0123456789abc.secret", http.StatusUnauthorized},
		{"cookie only", localClaims, "", http.StatusUnauthorized},
		{"empty bearer", localClaims, "Bearer ", http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/session", nil)
			if c.header != "" {
				req.Header.Set("Authorization", c.header)
			}
			if c.claims != nil {
				req = req.WithContext(auth.ContextWithClaims(req.Context(), c.claims))
			}
			rec := httptest.NewRecorder()
			srv.HandleSessionCheck(rec, req)
			if rec.Code != c.want {
				t.Fatalf("status %d, want %d; body %s", rec.Code, c.want, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
		})
	}
}

// localSessionClaims is the contract-test identity of a local account
// session. The contract server maps the token "valid-local-token" to it.
var localSessionClaims = &auth.Claims{Subject: "alex", Groups: []string{"varroa-admins"}, UserUID: "uid-alex"}
