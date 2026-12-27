package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agent"
	"github.com/varroaci/varroa-jenkins/internal/agent/store"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/snapshot"
	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// memBundles is a bucket in memory. A write that fails leaves no object.
type memBundles struct {
	mu      sync.Mutex
	objects map[string][]byte
	// before runs before the read of a body, and err replaces a success.
	before func()
	err    error
}

func (m *memBundles) Put(_ context.Context, name string, r io.Reader) error {
	if m.before != nil {
		m.before()
	}
	raw, err := io.ReadAll(r)
	if err = errors.Join(err, m.err); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objects == nil {
		m.objects = map[string][]byte{}
	}
	m.objects[name] = raw
	return nil
}

func (m *memBundles) Delete(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, name)
	return nil
}

func (m *memBundles) Names(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Keys(m.objects)), nil
}

func (m *memBundles) get(id uuid.UUID) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.objects[id.String()]
	return raw, ok
}

// bundleRun returns a fixture with one running run of the snapshot, a bucket, and
// a function that sends a bundle.
func bundleRun(t *testing.T, snap snapshot.Snapshot, limit int64) (*tenantAgentFixture, uuid.UUID, *memBundles, func(body string) int) {
	t.Helper()
	f, _ := newAgentTaskFixture(t, nil)
	bucket := &memBundles{}
	f.deps.AgentTaskBundles, f.deps.AgentTaskMaxBundleBytes = bucket, limit
	f.router = NewRouter(f.deps)
	values, err := snap.Context()
	if err != nil {
		t.Fatal(err)
	}
	id := addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), func(s *agent.Session) { s.Context = values })
	return f, uuid.MustParse(id), bucket, func(body string) int {
		return reportCall(f, auth.CredentialAgentTask, id, http.MethodPut, id+"/bundle", body).Code
	}
}

var pullRequestSnapshot = snapshot.Snapshot{Outputs: v1alpha1.AgentTaskOutputs{PullRequest: &v1alpha1.AgentTaskPullRequest{}}}

// TestTaskBundleIsStoredOneTime covers an accepted bundle, its event, and the
// refusal of a second one.
func TestTaskBundleIsStoredOneTime(t *testing.T) {
	f, id, bucket, put := bundleRun(t, pullRequestSnapshot, 1<<20)
	body := strings.Repeat("bundle", 1000)
	if code := put(body); code != http.StatusNoContent {
		t.Fatalf("bundle = %d", code)
	}
	if code := put("other"); code != http.StatusConflict {
		t.Errorf("a second bundle = %d, want 409", code)
	}
	if got, _ := bucket.get(id); string(got) != body {
		t.Errorf("the object holds %d bytes, want the first bundle", len(got))
	}
	evs := runEvents(t, f, id)
	sum := sha256.Sum256([]byte(body))
	want := `{"bundle_size":6000,"bundle_sha256":"` + hex.EncodeToString(sum[:]) + `"}`
	if len(evs) != 1 || evs[0].Type != agent.EventResult || !jsonEqual(string(evs[0].Payload), want) {
		t.Fatalf("events = %+v, want one result event %s", evs, want)
	}
	if runRow(t, f, id).ReportedAt == nil {
		t.Error("the bundle did not set reported_at")
	}

	// The result file is a second result event, and the two forms stay apart.
	sid := id.String()
	if code := reportCall(f, auth.CredentialAgentTask, sid, http.MethodPut, sid+"/result", `{"title":"x"}`).Code; code != http.StatusNoContent {
		t.Fatalf("result after the bundle = %d", code)
	}
	evs = runEvents(t, f, id)
	for i, want := range []string{`"bundle_sha256"`, `"result":{"title":"x"}`} {
		if frame, err := assistantEventFrame(evs[i], true); err != nil || !strings.Contains(string(frame), want) {
			t.Errorf("frame %d = %s, %v; want %s", i, frame, err, want)
		}
	}
}

func jsonEqual(a, b string) bool {
	var x, y map[string]any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil || len(x) != len(y) {
		return false
	}
	for k, v := range x {
		if y[k] != v {
			return false
		}
	}
	return true
}

// TestTaskBundleRefusals covers each run that has no bundle.
func TestTaskBundleRefusals(t *testing.T) {
	probe := pullRequestSnapshot
	probe.Probe = true
	fork := pullRequestSnapshot
	fork.Fork = true
	for name, tc := range map[string]struct {
		snap snapshot.Snapshot
		exit bool
	}{
		"no pull request output": {snap: snapshot.Snapshot{}},
		"a probe run":            {snap: probe},
		"a run for a fork":       {snap: fork},
		"after the exit code":    {snap: pullRequestSnapshot, exit: true},
	} {
		f, id, bucket, put := bundleRun(t, tc.snap, 1<<20)
		if tc.exit {
			if _, err := f.mem.SetExitCode(context.Background(), id, 0, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if code := put("bundle"); code != http.StatusConflict {
			t.Errorf("%s = %d, want 409", name, code)
		}
		if _, ok := bucket.get(id); ok || len(runEvents(t, f, id)) != 0 {
			t.Errorf("%s left an object or an event", name)
		}
	}
	f, id, _, put := bundleRun(t, pullRequestSnapshot, 1<<20)
	f.deps.AgentTaskBundles = nil
	f.router = NewRouter(f.deps)
	if code := put("bundle"); code != http.StatusServiceUnavailable || len(runEvents(t, f, id)) != 0 {
		t.Errorf("no bucket = %d, want 503", code)
	}
}

// TestTaskBundleAboveTheLimit checks that a body above the limit leaves no object
// and no mark, with and without a length header.
func TestTaskBundleAboveTheLimit(t *testing.T) {
	f, id, bucket, put := bundleRun(t, pullRequestSnapshot, 100)
	if code := put(strings.Repeat("a", 101)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("a large body = %d, want 413", code)
	}
	sid := id.String()
	req := reportRequest(auth.CredentialAgentTask, sid, http.MethodPut, sid+"/bundle", io.MultiReader(bytes.NewReader(make([]byte, 101))))
	req.ContentLength = -1
	if code := serve(f, req).Code; code != http.StatusRequestEntityTooLarge {
		t.Errorf("a large body with no length = %d, want 413", code)
	}
	if _, ok := bucket.get(id); ok || len(runEvents(t, f, id)) != 0 {
		t.Error("a large body left an object or an event")
	}
	if code := put(strings.Repeat("a", 100)); code != http.StatusNoContent {
		t.Errorf("a bundle after a refused one = %d, want 204", code)
	}
}

// TestTaskBundleFaults covers a fault of the bucket, an upload during another
// one, and a run that ends during the upload.
func TestTaskBundleFaults(t *testing.T) {
	f, id, bucket, put := bundleRun(t, pullRequestSnapshot, 100)
	bucket.err = errors.New("bucket is full")
	if code := put("a"); code != http.StatusServiceUnavailable {
		t.Errorf("a full bucket = %d, want 503", code)
	}
	bucket.err = nil
	bucket.before = func() {
		bucket.before = nil
		if code := put("b"); code != http.StatusServiceUnavailable {
			t.Errorf("an upload during another one = %d, want 503", code)
		}
	}
	if code := put("a"); code != http.StatusNoContent {
		t.Errorf("the upload after a fault = %d, want 204", code)
	}
	if got, _ := bucket.get(id); string(got) != "a" {
		t.Errorf("the object holds %q", got)
	}

	f, id, bucket, put = bundleRun(t, pullRequestSnapshot, 100)
	bucket.before = func() {
		done, _ := agent.NewEvent(agent.EventDone, agent.DonePayload{State: agent.StateCancelled})
		if _, err := f.mem.EndSession(context.Background(), id, store.EndInput{
			From: []agent.SessionState{agent.StateRunning}, State: agent.StateCancelled, Events: []agent.EventInput{done},
		}); err != nil {
			t.Error(err)
		}
	}
	if code := put("a"); code != http.StatusConflict {
		t.Errorf("a run that ended during the upload = %d, want 409", code)
	}
	if _, ok := bucket.get(id); ok || len(runEvents(t, f, id)) != 1 {
		t.Error("an ended run kept an object, or an event follows its done event")
	}
}

// TestSweepTaskBundles covers each kind of object: of an active run, of an ended
// run, and of no run.
func TestSweepTaskBundles(t *testing.T) {
	f, active, bucket, put := bundleRun(t, pullRequestSnapshot, 1<<20)
	if code := put("bundle"); code != http.StatusNoContent {
		t.Fatalf("bundle = %d", code)
	}
	ended := uuid.MustParse(addTaskRun(t, f, agent.KindAgentTask, reviewPrincipal, time.Now(), nil))
	if _, err := f.mem.CancelTaskRun(context.Background(), ended, "ann", time.Now()); err != nil {
		t.Fatal(err)
	}
	unknown := uuid.New()
	for _, name := range []string{ended.String(), unknown.String(), "x"} {
		if err := bucket.Put(context.Background(), name, strings.NewReader("a")); err != nil {
			t.Fatal(err)
		}
	}
	if err := SweepTaskBundles(context.Background(), bucket, f.mem); err != nil {
		t.Fatal(err)
	}
	if names, _ := bucket.Names(context.Background()); !slices.Equal(names, []string{active.String()}) {
		t.Errorf("objects = %v, want only the one of the active run %s", names, active)
	}
}
