package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// refreshJenkins is a Jenkins that records the refresh of the declarations and each
// created item, in their order. refresh answers the first of them.
type refreshJenkins struct {
	refresh func(http.ResponseWriter, *http.Request)
	mu      sync.Mutex
	calls   []string
}

func (j *refreshJenkins) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	note := func(call string) {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.calls = append(j.calls, call)
	}
	w.Header().Set("X-Jenkins-Session", "session-1")
	switch {
	case strings.HasPrefix(r.URL.Path, "/crumbIssuer"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"crumb":"c","crumbRequestField":"Jenkins-Crumb"}`)
	case r.URL.Path == "/varroa-run/refresh-secrets":
		note(r.Method + " refresh")
		if j.refresh != nil {
			j.refresh(w, r)
		}
	case strings.HasPrefix(r.URL.Path, "/createItem"):
		note("create")
	case strings.HasSuffix(r.URL.Path, "/config.xml") && r.Method == http.MethodGet:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (j *refreshJenkins) got() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.calls)
}

func newRefreshMite(t *testing.T, refresh func(http.ResponseWriter, *http.Request)) (*Agent, *refreshJenkins) {
	t.Helper()
	t.Setenv("CASC_JENKINS_CONFIG", t.TempDir())
	j := &refreshJenkins{refresh: refresh}
	srv := httptest.NewServer(j)
	t.Cleanup(srv.Close)
	a := newTestAgentWithJenkins(t, srv.URL)
	return a, j
}

func itemsCommand(hash, folder string) *mitev1.DesiredStateCommand {
	return &mitev1.DesiredStateCommand{
		DesiredStateHash: hash, SecretsEngine: true,
		ItemsYaml:        "items:\n  - kind: folder\n    name: " + folder + "\n",
		MiteJenkinsToken: "eyJtest-token", MiteJenkinsTokenExp: 9999999999,
	}
}

// waitCalls waits until Jenkins got n calls.
func (j *refreshJenkins) waitCalls(t *testing.T, n int) []string {
	t.Helper()
	for deadline := time.Now().Add(secretsTestWait); ; time.Sleep(5 * time.Millisecond) {
		if got := j.got(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("calls %q, want %d", j.got(), n)
		}
	}
}

// TestRefreshBeforeItems pins that the plugin has the present declarations before
// the mite makes an item, and that a confirmed revision gives no second call. A new
// revision gives one call at once.
func TestRefreshBeforeItems(t *testing.T) {
	a, j := newRefreshMite(t, nil)
	// storeSecretsState makes its call in a goroutine that can start after the command
	// stores the token. The state is set here, so only the command makes a call for r1.
	a.setSecrets(secretsState{mode: secretsOn, revision: "r1"})
	if a.refreshPluginSecrets(t.Context(), a.pluginWait) || len(j.got()) != 0 {
		t.Fatalf("calls %q with no token, want none", j.got())
	}
	if res := a.handleDesiredState(t.Context(), itemsCommand("h1", "payments")); !res.ItemsSuccess {
		t.Fatalf("items: %s", res.ItemsError)
	}
	if got := j.got(); !slices.Equal(got, []string{"POST refresh", "create"}) {
		t.Fatalf("calls %q, want the refresh and then the item", got)
	}
	a.handleDesiredState(t.Context(), itemsCommand("h2", "search"))
	if got := j.got(); !slices.Equal(got, []string{"POST refresh", "create", "create"}) {
		t.Fatalf("calls %q, want no second refresh", got)
	}
	a.handleDesiredState(t.Context(), itemsCommand("h2", "search"))
	a.storeSecretsState(&mitev1.SecretsState{Revision: "r1"})
	a.storeSecretsState(&mitev1.SecretsState{Revision: "r2"})
	if got := j.waitCalls(t, 4); !slices.Equal(got[3:], []string{"POST refresh"}) {
		t.Fatalf("calls %q, want one refresh for the new revision", got)
	}
}

// TestItemsApplyWithoutAnswer pins that the items arrive when the plugin does not
// answer, and when it is older and has no such route.
func TestItemsApplyWithoutAnswer(t *testing.T) {
	if pluginRefreshWait != 2*time.Second {
		t.Errorf("the limit is %v, want 2 seconds", pluginRefreshWait)
	}
	for name, refresh := range map[string]func(http.ResponseWriter, *http.Request){
		"no answer":       func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"an older plugin": http.NotFound,
	} {
		t.Run(name, func(t *testing.T) {
			a, j := newRefreshMite(t, refresh)
			a.pluginWait = 50 * time.Millisecond
			a.storeSecretsState(&mitev1.SecretsState{Revision: "r1"})
			if res := a.handleDesiredState(t.Context(), itemsCommand("h1", "payments")); !res.ItemsSuccess {
				t.Fatalf("items: %s", res.ItemsError)
			}
			if got := j.got(); !slices.Contains(got, "create") {
				t.Errorf("calls %q, want the item", got)
			}
			if a.refreshPluginSecrets(t.Context(), 50*time.Millisecond) {
				t.Error("the plugin counts as confirmed")
			}
		})
	}
}

// TestNoRefreshWithFeatureOff pins that a mite that knows no engine calls nothing.
func TestNoRefreshWithFeatureOff(t *testing.T) {
	a, j := newRefreshMite(t, nil)
	for _, on := range []bool{false, true} {
		cmd := itemsCommand(fmt.Sprint(on), "payments")
		cmd.SecretsEngine = on
		a.noteDesiredSecretsEngine(on)
		if a.handleDesiredState(t.Context(), cmd); slices.Contains(j.got(), "POST refresh") {
			t.Errorf("secrets_engine %v: calls %q, want no refresh", on, j.got())
		}
	}
	if !slices.Contains(j.got(), "create") {
		t.Errorf("calls %q, want the item", j.got())
	}
}
