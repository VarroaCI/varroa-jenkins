package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// liveJenkins is a Jenkins stub that holds the state it accepted: the two
// CASC documents of the last accepted reload, and the config of each item.
type liveJenkins struct {
	*httptest.Server
	cascDir string

	mu       sync.Mutex
	docs     map[string]string
	items    map[string]string
	reloads  int
	onReload func()
}

// newLiveJenkins refuses a document that holds a refused mark, refuses an item
// config that holds REFUSED-ITEM, and answers 503 to a read of the item broken.
func newLiveJenkins(t *testing.T) *liveJenkins {
	t.Helper()
	j := &liveJenkins{cascDir: filepath.Join(t.TempDir(), "casc"), docs: map[string]string{}, items: map[string]string{}}
	t.Setenv("CASC_JENKINS_CONFIG", j.cascDir)
	j.Server = httptest.NewServer(http.HandlerFunc(j.serve))
	t.Cleanup(j.Close)
	return j
}

func (j *liveJenkins) serve(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	w.Header().Set("X-Jenkins-Session", "sess-1")
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/job/"), "/config.xml")
	isItem := strings.HasPrefix(r.URL.Path, "/job/") && strings.HasSuffix(r.URL.Path, "/config.xml")
	switch {
	case strings.HasPrefix(r.URL.Path, "/crumbIssuer"):
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"crumb":"c","crumbRequestField":"Jenkins-Crumb"}`)
	case r.URL.Path == "/configuration-as-code/reload":
		j.reloads++
		if j.onReload != nil {
			j.onReload()
		}
		read := map[string]string{}
		for _, doc := range []string{"config.yaml", "rbac.yaml"} {
			data, _ := os.ReadFile(filepath.Join(j.cascDir, doc))
			read[doc] = string(data)
			if strings.Contains(read[doc], "REFUSED-") {
				fmt.Fprint(w, "<html><body><h1>Error loading configuration</h1><p>refused</p></body></html>")
				return
			}
		}
		j.docs = read
		http.Redirect(w, r, "/configuration-as-code/", http.StatusFound)
	case isItem && r.Method == http.MethodGet:
		if name == "broken" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if _, ok := j.items[name]; !ok {
			w.WriteHeader(http.StatusNotFound)
		}
	case isItem, r.URL.Path == "/createItem":
		if !isItem {
			name = r.URL.Query().Get("name")
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "REFUSED-ITEM") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		j.items[name] = string(body)
	}
}

func (j *liveJenkins) reloadCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.reloads
}

// check compares the live documents and the script of the item app.
func (j *liveJenkins) check(t *testing.T, config, rbac, appScript string) {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.docs["config.yaml"] != config {
		t.Errorf("live config.yaml = %q, want %q", j.docs["config.yaml"], config)
	}
	if j.docs["rbac.yaml"] != rbac {
		t.Errorf("live rbac.yaml = %q, want %q", j.docs["rbac.yaml"], rbac)
	}
	if !strings.Contains(j.items["app"], appScript) {
		t.Errorf("live item app = %q, want the script %q", j.items["app"], appScript)
	}
}

// pipelineItems renders one pipeline item for each name and script pair.
func pipelineItems(pairs ...string) string {
	var b strings.Builder
	b.WriteString("items:\n")
	for i := 0; i < len(pairs); i += 2 {
		fmt.Fprintf(&b, "  - kind: pipeline\n    name: %s\n    definition:\n      script: '%s'\n", pairs[i], pairs[i+1])
	}
	return b.String()
}

func partialCommand(hash, config, rbac, items string, reload bool) *mitev1.DesiredStateCommand {
	return &mitev1.DesiredStateCommand{
		DesiredStateHash:    hash,
		JcascYaml:           config,
		RbacYaml:            rbac,
		ItemsYaml:           items,
		Reload:              reload,
		MiteJenkinsToken:    "eyJtest-token",
		MiteJenkinsTokenExp: 9999999999,
	}
}

const (
	configA = "jenkins: {systemMessage: a}"
	configB = "jenkins: {systemMessage: b}"
	rbacA   = "roles: {reader: [Overall/Read]}"
	rbacB   = "roles: {reader: [Overall/Read, Job/Configure]}"
)

// TestPutBackAfterPartialApply applies A, then a B that Jenkins takes only in
// part, then A again. Jenkins must hold A after the third push. The commands
// carry no reload flag, so each push passes both the composite gate and the
// section check.
func TestPutBackAfterPartialApply(t *testing.T) {
	itemsA := pipelineItems("app", "script-a")
	refused := pipelineItems("app", "script-a", "bad", "REFUSED-ITEM")
	cases := []struct {
		name                string
		config, rbac, items string
		// The live state after B, which proves that B landed in part.
		liveConfig, liveRBAC, liveApp string
	}{
		{"config lands and an item is refused", configB, rbacA, refused, configB, rbacA, "script-a"},
		{"a granted right lands and an item is refused", configA, rbacB, refused, configA, rbacB, "script-a"},
		{"config lands and rbac is refused", configB, rbacB + " # REFUSED-RBAC", itemsA, configB, rbacA, "script-a"},
		{"rbac lands and config is refused", configB + " # REFUSED-CONFIG", rbacB, itemsA, configA, rbacB, "script-a"},
		{"config lands and the items do not parse", configB, rbacA, "items: [", configB, rbacA, "script-a"},
		{"one item lands and another is refused", configA, rbacA, pipelineItems("app", "script-b", "bad", "REFUSED-ITEM"), configA, rbacA, "script-b"},
		{"one item lands and the walk aborts", configA, rbacA, pipelineItems("app", "script-b", "broken", "x"), configA, rbacA, "script-b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := newLiveJenkins(t)
			agent := newTestAgentWithJenkins(t, j.URL)
			a := partialCommand("hash-a", configA, rbacA, itemsA, false)

			if res := agent.handleDesiredState(context.Background(), a); !agent.allComponentsSucceeded(res, a) {
				t.Fatalf("first apply of A failed: %+v", res)
			}
			j.check(t, configA, rbacA, "script-a")

			b := partialCommand("hash-b", tc.config, tc.rbac, tc.items, false)
			if res := agent.handleDesiredState(context.Background(), b); agent.allComponentsSucceeded(res, b) {
				t.Fatalf("B must fail in part, got %+v", res)
			}
			j.check(t, tc.liveConfig, tc.liveRBAC, tc.liveApp)

			if res := agent.handleDesiredState(context.Background(), a); !agent.allComponentsSucceeded(res, a) {
				t.Fatalf("second apply of A failed: %+v", res)
			}
			j.check(t, configA, rbacA, "script-a")
			if got := agent.readMarker().composite; got != "hash-a" {
				t.Errorf("marker composite = %q, want hash-a", got)
			}
		})
	}
}

// TestMarkerDropsClaimsBeforeTheWrite reads the marker while Jenkins reloads.
// A mite that stops at that moment must leave a marker that claims neither
// document, and that still claims the items.
func TestMarkerDropsClaimsBeforeTheWrite(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	items := pipelineItems("app", "script-a")
	agent.handleDesiredState(context.Background(), partialCommand("hash-a", configA, rbacA, items, true))

	var during appliedMarker
	j.onReload = func() { during = agent.readMarker() }
	agent.handleDesiredState(context.Background(), partialCommand("hash-b", configB, rbacA, items, true))

	if during.composite != incompleteComposite || during.session != "sess-1" {
		t.Errorf("marker during the reload = %+v, want an incomplete marker of sess-1", during)
	}
	for _, name := range []string{"config", "rbac"} {
		if _, ok := during.sections[name]; ok {
			t.Errorf("marker claims %s during the reload", name)
		}
	}
	if _, ok := during.sections["items"]; !ok {
		t.Error("marker lost the items section, which this apply does not write")
	}
	if got := agent.readMarker(); got.composite != "hash-b" || len(got.sections) != 3 {
		t.Errorf("marker after the apply = %+v, want hash-b with three sections", got)
	}
}

// TestPartialApplyKeepsUntouchedSections proves that a failed items apply
// causes no JCasC reload on the next push.
func TestPartialApplyKeepsUntouchedSections(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	a := partialCommand("hash-a", configA, rbacA, pipelineItems("app", "script-a"), true)
	agent.handleDesiredState(context.Background(), a)
	before := j.reloadCount()

	agent.handleDesiredState(context.Background(), partialCommand("hash-b", configA, rbacA, "items: [", true))
	agent.handleDesiredState(context.Background(), a)
	if got := j.reloadCount(); got != before {
		t.Errorf("reloads = %d, want %d: the documents did not change", got, before)
	}
}

// TestFailedRehydrationDropsItsClaim proves the rule for the rehydration
// section, which writes to the Jenkins home and not to the Jenkins API.
func TestFailedRehydrationDropsItsClaim(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	agent.jenkinsHomeDir = t.TempDir()
	items := pipelineItems("app", "script-a")
	a := partialCommand("hash-a", configA, rbacA, items, true)
	a.Rehydration = &mitev1.RehydrationBundle{ContentHash: "bundle-a"}
	agent.handleDesiredState(context.Background(), a)
	if got := agent.readMarker().sections["rehydration"]; got != "bundle-a" {
		t.Fatalf("rehydration claim after A = %q, want bundle-a", got)
	}

	b := partialCommand("hash-b", configA, rbacA, items, true)
	b.Rehydration = &mitev1.RehydrationBundle{ContentHash: "bundle-b", Files: []*mitev1.RehydrationFile{{Path: "../outside"}}}
	if res := agent.handleDesiredState(context.Background(), b); res.RehydrationSuccess {
		t.Fatalf("bundle B must fail, got %+v", res)
	}
	marker := agent.readMarker()
	if _, ok := marker.sections["rehydration"]; ok {
		t.Error("marker claims a rehydration bundle after a failed one")
	}
	if len(marker.sections) != 3 {
		t.Errorf("sections = %v, want config, rbac, and items", marker.sections)
	}
}

// TestIncompleteMarkerOpensTheGatesAfterRestart restarts the mite after a
// partial apply. The items of the earlier apply are in the home, so the items
// gate, the tenant gate, and the schedule export gate open.
func TestIncompleteMarkerOpensTheGatesAfterRestart(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	a := partialCommand("hash-a", configA, rbacA, pipelineItems("app", "script-a"), true)
	a.Cell = true
	a.TenantHomes = []*mitev1.TenantHomes{{Tenant: "app"}}
	agent.handleDesiredState(context.Background(), a)
	b := partialCommand("hash-b", configB, rbacA, "items: [", true)
	b.Cell = true
	b.TenantHomes = a.TenantHomes
	agent.handleDesiredState(context.Background(), b)

	restarted := newTestAgentWithJenkins(t, j.URL)
	restarted.miteDir = agent.miteDir
	if restarted.isConvergedToLatest() {
		t.Error("an incomplete marker reports convergence")
	}
	if !restarted.scheduleExportOpen() {
		t.Error("the schedule export gate stays closed")
	}
	restarted.openItemsGateFromMarker(context.Background())
	if !restarted.itemsApplied() || !restarted.tenantItemsReady("app/build") {
		t.Error("the items gate or the tenant gate stays closed")
	}
	if res := restarted.handleDesiredState(context.Background(), a); !restarted.allComponentsSucceeded(res, a) {
		t.Fatalf("apply of A after the restart failed: %+v", res)
	}
	j.check(t, configA, rbacA, "script-a")
}

// TestUnwritableMarkerStopsTheApply proves that the mite writes nothing to
// Jenkins while the marker on disk still claims the old sections.
func TestUnwritableMarkerStopsTheApply(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	items := pipelineItems("app", "script-a")
	agent.handleDesiredState(context.Background(), partialCommand("hash-a", configA, rbacA, items, true))
	blocker := agent.lastAppliedHashPath() + ".tmp"
	if err := os.Mkdir(blocker, 0755); err != nil {
		t.Fatal(err)
	}

	b := partialCommand("hash-b", configB, rbacB, items, true)
	res := agent.handleDesiredState(context.Background(), b)
	if res.ConfigSuccess || res.RbacSuccess || res.ItemsSuccess || !strings.Contains(res.ItemsError, "nothing was applied") {
		t.Fatalf("result = %+v, want a failure that says nothing was applied", res)
	}
	if res.ConfigError != "" || res.RbacError != "" {
		t.Errorf("config error %q and rbac error %q read as a refusal", res.ConfigError, res.RbacError)
	}
	j.check(t, configA, rbacA, "script-a")

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	agent.handleDesiredState(context.Background(), b)
	j.check(t, configB, rbacB, "script-a")
}

// TestMarkerCarriesNoClaimOfAnEarlierBoot proves that an apply in a new boot
// does not stamp the new session on a section that its command does not carry.
func TestMarkerCarriesNoClaimOfAnEarlierBoot(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	agent.writeMarker(appliedMarker{composite: "hash-a", session: "sess-0", sections: map[string]string{"items": "h"}})

	agent.handleDesiredState(context.Background(), partialCommand("hash-b", configA, rbacA, "", true))
	marker := agent.readMarker()
	if _, ok := marker.sections["items"]; ok || marker.session != "sess-1" {
		t.Errorf("marker = %+v, want session sess-1 and no items section", marker)
	}
}

// TestUnreadableMarkerStopsTheApply proves that a read failure is not the same
// as no marker. The file can still claim the sections of the earlier apply.
func TestUnreadableMarkerStopsTheApply(t *testing.T) {
	j := newLiveJenkins(t)
	agent := newTestAgentWithJenkins(t, j.URL)
	items := pipelineItems("app", "script-a")
	agent.handleDesiredState(context.Background(), partialCommand("hash-a", configA, rbacA, items, true))

	// A directory at the path fails the read on every platform and for root.
	aside := agent.lastAppliedHashPath() + ".aside"
	if err := os.Rename(agent.lastAppliedHashPath(), aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(agent.lastAppliedHashPath(), 0755); err != nil {
		t.Fatal(err)
	}
	b := partialCommand("hash-b", configB, rbacB, items, true)
	res := agent.handleDesiredState(context.Background(), b)
	if res.ConfigSuccess || !strings.Contains(res.ItemsError, "read the convergence marker") {
		t.Errorf("result = %+v, want a failure that names the marker read", res)
	}
	j.check(t, configA, rbacA, "script-a")

	if err := os.Remove(agent.lastAppliedHashPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(aside, agent.lastAppliedHashPath()); err != nil {
		t.Fatal(err)
	}
	agent.handleDesiredState(context.Background(), b)
	j.check(t, configB, rbacB, "script-a")
}

// TestIncompleteMarkerOfOneLineParses drops the claims of a legacy marker with
// no session. The file then has one line, which is not the legacy form.
func TestIncompleteMarkerOfOneLineParses(t *testing.T) {
	agent := newTestAgent(t)
	if _, err := agent.dropMarkerClaims(appliedMarker{composite: "hash-a"}, []string{"items"}); err != nil {
		t.Fatal(err)
	}
	if got := agent.readMarker(); got.composite != incompleteComposite || got.session != "" {
		t.Errorf("marker = %+v, want composite %q and no session", got, incompleteComposite)
	}
}
