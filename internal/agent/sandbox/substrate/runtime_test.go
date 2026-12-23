package substrate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/substrate/ateapi"
	v2 "github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2"
	"github.com/varroaci/varroa-jenkins/internal/agent/sandbox/v2/conformance"
)

const (
	testDigest = "@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	testRunID  = "0198f3c2-7c1e-7d7a-9f50-3b1f0a7c2d11"
)

func testConfig() RuntimeConfig {
	return RuntimeConfig{
		Atespace:       testAtespace,
		WorkerSelector: map[string]string{"pool": "varroa"},
		ShimImage:      "registry.invalid/shim" + testDigest,
		APIURL:         "https://dashboard.invalid/api/v1",
		TokenURL:       "https://token.invalid:8444/v1/token",
		DashboardHTTPS: true,
	}
}

func testSpec() v2.Spec {
	return v2.Spec{
		RunID:     testRunID,
		Image:     "registry.invalid/harness" + testDigest,
		Command:   []string{"harness", "run"},
		Env:       map[string]string{"MODE": "fast", "VARROA_RUN_ID": "other", "VARROA_BASE_COMMIT": "other"},
		Workspace: &v2.Workspace{Repository: "https://forge.invalid/a/b", BaseCommit: "0123456789abcdef0123456789abcdef01234567"},
		Rules: []v2.Rule{
			{Host: "dashboard.invalid", Port: 443, Scheme: "https", Inject: &v2.Injection{Audience: "varroa", Header: "Authorization", Prefix: "Bearer "}},
			{Host: "forge.invalid", Port: 443, Scheme: "https", Inject: &v2.Injection{Audience: "workspace", Header: "Authorization", Prefix: "Basic "}},
			{Host: "gateway.invalid", Scheme: "http", Inject: &v2.Injection{Audience: "reach/0", Header: "X-Api-Key"}},
			{Host: "*.plain.invalid"},
			{Host: "pinned.invalid", Port: 8443, Passthrough: true},
		},
		Limits:   v2.Limits{CPUMillis: 1500, MemoryBytes: 1 << 30},
		Deadline: time.Date(2026, 1, 2, 5, 4, 5, 0, time.FixedZone("", 2*3600)),
	}
}

// TestSubstrateConformance runs the shared contract checks against the adapter
// on the fake API.
func TestSubstrateConformance(t *testing.T) {
	t.Parallel()

	fakes := map[v2.Runtime]*fakeAPI{}
	conformance.Run(t, func() v2.Runtime {
		fake, c := startFake(t)
		rt := New(c, testConfig())
		fakes[rt] = fake
		return rt
	}, conformance.Options{
		Sandboxes: func(rt v2.Runtime) int {
			f := fakes[rt]
			f.mu.Lock()
			defer f.mu.Unlock()
			// A template or a policy with no actor also counts, so a leftover
			// object fails the check.
			return max(len(f.actors), len(f.templates), len(f.policies))
		},
		Allows: func(rt v2.Runtime, runID, host string, port int) bool {
			f := fakes[rt]
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, r := range f.policies[runID].GetRules() {
				if slices.Contains(r.GetHttps().GetHostnames(), host) && slices.Contains(r.GetHttps().GetPorts().GetNumbers(), int32(port)) {
					return true
				}
			}
			return false
		},
	})
}

// TestTemplateContent checks each part of the template of a run.
func TestTemplateContent(t *testing.T) {
	t.Parallel()

	tmpl := templateFor(testSpec(), testConfig())
	if tmpl.GetMetadata().GetName() != testRunID || tmpl.GetMetadata().GetAtespace() != testAtespace {
		t.Errorf("metadata = %v", tmpl.GetMetadata())
	}
	if !maps.Equal(tmpl.GetWorkerSelector().GetMatchLabels(), map[string]string{"pool": "varroa"}) {
		t.Errorf("worker selector = %v", tmpl.GetWorkerSelector())
	}
	if m := tmpl.GetSnapshotConfig().GetGoldenSnapshotConfig().GetMode(); m != ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_DISABLED {
		t.Errorf("golden snapshot mode = %v, want DISABLED", m)
	}
	if l := tmpl.GetResources().GetLimits(); l.GetCpuMillicores() != 1500 || l.GetMemoryBytes() != 1<<30 {
		t.Errorf("limits = %v", l)
	}

	if len(tmpl.GetContainers()) != 1 {
		t.Fatalf("%d containers, want 1", len(tmpl.GetContainers()))
	}
	main := tmpl.GetContainers()[0]
	if main.GetName() != "main" || main.GetImage() != testSpec().Image {
		t.Errorf("container = %s %s", main.GetName(), main.GetImage())
	}
	if want := []string{"/varroa/bin/varroa-task-shim", "--", "harness", "run"}; !slices.Equal(main.GetCommand(), want) || len(main.GetArgs()) != 0 {
		t.Errorf("command = %q %q, want %q", main.GetCommand(), main.GetArgs(), want)
	}

	env := map[string]string{}
	for _, e := range main.GetEnv() {
		env[e.GetName()] = e.GetValue()
	}
	wantEnv := map[string]string{
		"MODE":                "fast",
		"VARROA_RUN_ID":       testRunID,
		"VARROA_API_URL":      "https://dashboard.invalid/api/v1",
		"VARROA_BASE_COMMIT":  "0123456789abcdef0123456789abcdef01234567",
		"VARROA_RUN_DEADLINE": "2026-01-02T03:04:05Z",
	}
	if !maps.Equal(env, wantEnv) || len(main.GetEnv()) != len(wantEnv) {
		t.Errorf("env = %v, want %v", env, wantEnv)
	}

	volumes := map[string]*ateapi.Volume{}
	for _, v := range tmpl.GetVolumes() {
		volumes[v.GetName()] = v
	}
	paths := map[string]*ateapi.Volume{}
	for _, m := range main.GetVolumeMounts() {
		paths[m.GetMountPath()] = volumes[m.GetName()]
	}
	if len(paths) != 5 || len(volumes) != 5 {
		t.Fatalf("%d mounts and %d volumes, want 5 and 5", len(paths), len(volumes))
	}
	if paths["/varroa/bin"].GetImage().GetReference() != testConfig().ShimImage {
		t.Errorf("/varroa/bin = %v, want the shim image", paths["/varroa/bin"])
	}
	for _, p := range []string{"/workspace", "/varroa/in", "/varroa/out"} {
		if paths[p].GetDurableDir() == nil {
			t.Errorf("%s = %v, want a writable directory", p, paths[p])
		}
	}
	files := map[string]bool{}
	for _, src := range paths["/varroa/run"].GetSystemInfo().GetDataSources() {
		for _, item := range src.GetActorMetadata().GetItems() {
			files[item.GetPath()] = item.GetField() == ateapi.ActorMetadataField_ACTOR_METADATA_FIELD_NAME
		}
		if b := src.GetTrustBundle(); b != nil {
			files[b.GetPath()] = slices.Contains(b.GetNames(), "egress-mitm.ate.dev")
		}
	}
	if !maps.Equal(files, map[string]bool{"actor-name": true, "trust-bundle.pem": true}) {
		t.Errorf("files of /varroa/run = %v", files)
	}
	if err := admitTemplate(tmpl); err != nil {
		t.Errorf("the API refuses the template: %v", err)
	}
}

// TestTemplateWithNoWorkspaceOrSelector checks that no base commit and no empty
// selector are in the template.
func TestTemplateWithNoWorkspaceOrSelector(t *testing.T) {
	t.Parallel()

	spec, cfg := testSpec(), testConfig()
	spec.Workspace, cfg.WorkerSelector = nil, nil
	tmpl := templateFor(spec, cfg)
	if tmpl.GetWorkerSelector() != nil {
		t.Errorf("worker selector = %v, want nil", tmpl.GetWorkerSelector())
	}
	for _, e := range tmpl.GetContainers()[0].GetEnv() {
		if e.GetName() == "VARROA_BASE_COMMIT" {
			t.Errorf("VARROA_BASE_COMMIT = %q for a run with no workspace", e.GetValue())
		}
	}
}

// TestPolicyContent checks that the policy holds one rule for each rule of the
// spec and nothing else.
func TestPolicyContent(t *testing.T) {
	t.Parallel()

	ports := func(p int32) *ateapi.Ports { return &ateapi.Ports{Numbers: []int32{p}} }
	inject := func(audience, header, prefix string) *ateapi.HttpRuleEffects {
		return &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{{
			Header: header,
			Prefix: prefix,
			TokenExchange: &ateapi.TokenExchangeSource{
				TokenUrl:        "https://token.invalid:8444/v1/token",
				SubjectActorJwt: &ateapi.ActorJwtSource{Audiences: []string{"varroa-agent-tasks"}, ExpirationSeconds: 300},
				Audiences:       []string{audience},
			},
		}}}
	}
	want := &ateapi.EgressPolicy{
		Metadata: &ateapi.ResourceMetadata{Atespace: testAtespace, Name: "default"},
		Rules: []*ateapi.EgressRule{
			{Https: &ateapi.HttpsRule{Hostnames: []string{"dashboard.invalid"}, Ports: ports(443), Effects: inject("varroa", "Authorization", "Bearer ")}},
			{Https: &ateapi.HttpsRule{Hostnames: []string{"forge.invalid"}, Ports: ports(443), Effects: inject("workspace", "Authorization", "Basic ")}},
			{Http: &ateapi.HttpRule{Hostnames: []string{"gateway.invalid"}, Ports: ports(80), Effects: inject("reach/0", "X-Api-Key", "")}},
			{Https: &ateapi.HttpsRule{Hostnames: []string{"*.plain.invalid"}, Ports: ports(443)}},
			{TlsPassthrough: &ateapi.TlsPassthroughRule{Hostnames: []string{"pinned.invalid"}, Ports: ports(8443)}},
		},
	}
	if got := policyFor(testSpec(), testConfig()); !proto.Equal(got, want) {
		t.Errorf("policy = %s\nwant %s", protojson.Format(got), protojson.Format(want))
	}
}

// TestStartCreatesThePolicyBeforeTheResume checks the order of the calls.
func TestStartCreatesThePolicyBeforeTheResume(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	if err := New(c, testConfig()).Start(context.Background(), testSpec()); err != nil {
		t.Fatal(err)
	}
	want := []string{"CreateActorTemplate", "CreateActor", "CreateActorEgressPolicy", "ResumeActor"}
	if !slices.Equal(fake.calls, want) {
		t.Fatalf("calls = %v, want %v", fake.calls, want)
	}
}

// TestStartCompletesAPartialStart checks that a second Start continues after
// each step that can fail, and that the actor starts one time.
func TestStartCompletesAPartialStart(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"CreateActorTemplate", "CreateActor", "CreateActorEgressPolicy", "ResumeActor"} {
		fake, c := startFake(t)
		rt := New(c, testConfig())
		fake.fail[method] = status.Error(codes.Unavailable, "down")
		if err := rt.Start(context.Background(), testSpec()); status.Code(err) != codes.Unavailable {
			t.Fatalf("%s: Start = %v, want Unavailable", method, err)
		}
		if fake.resumes != 0 {
			t.Fatalf("%s: the actor runs after a failed Start", method)
		}
		delete(fake.fail, method)
		for range 2 {
			if err := rt.Start(context.Background(), testSpec()); err != nil {
				t.Fatalf("%s: Start again: %v", method, err)
			}
		}
		if fake.resumes != 1 || len(fake.actors) != 1 || len(fake.templates) != 1 || len(fake.policies) != 1 {
			t.Fatalf("%s: %d resumes, %d actors, %d templates, %d policies, want 1 of each",
				method, fake.resumes, len(fake.actors), len(fake.templates), len(fake.policies))
		}
	}
}

// TestObjectsHoldNoCredential checks that no object of a run holds the token of
// the client, a credential URI, or a value with the shape of a credential, and
// that a credential in the env starts nothing.
func TestObjectsHoldNoCredential(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	secrets := []string{fake.token, "sk" + "-" + "aaaaaaaaaaaaaaaaaaaaaaaa", "gh" + "p_" + "aaaaaaaaaaaaaaaaaaaaaaaa"}
	for _, secret := range secrets[1:] {
		spec := testSpec()
		spec.Env["MODEL_KEY"] = secret
		if err := rt.Start(context.Background(), spec); !errors.Is(err, v2.ErrCredentialEnv) {
			t.Fatalf("Start with a credential in the env = %v, want ErrCredentialEnv", err)
		}
	}
	if len(fake.calls) != 0 {
		t.Fatalf("a refused spec made the calls %v", fake.calls)
	}

	if err := rt.Start(context.Background(), testSpec()); err != nil {
		t.Fatal(err)
	}
	for name, obj := range map[string]proto.Message{
		"template": fake.templates[testRunID],
		"actor":    fake.actors[testRunID],
		"policy":   fake.policies[testRunID],
	} {
		text := protojson.Format(obj)
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("the %s holds a secret", name)
			}
		}
		if strings.Contains(text, "credentialUri") {
			t.Errorf("the %s names a stored credential", name)
		}
	}
}

// TestStopRemovesTheObjects checks that the actor, the template, and the policy
// of the run are gone after Stop, and that another run stays.
func TestStopRemovesTheObjects(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	other := testSpec()
	other.RunID = "other-run"
	for _, spec := range []v2.Spec{testSpec(), other} {
		if err := rt.Start(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
	}
	if err := rt.Stop(context.Background(), testRunID); err != nil {
		t.Fatal(err)
	}
	if fake.actors[testRunID] != nil || fake.templates[testRunID] != nil || fake.policies[testRunID] != nil {
		t.Fatal("an object of the stopped run exists")
	}
	if fake.actors["other-run"] == nil || fake.templates["other-run"] == nil || fake.policies["other-run"] == nil {
		t.Fatal("Stop removed an object of another run")
	}
}

// TestStopKeepsTheTemplateOfALeftoverActor checks that a failed delete of the
// actor keeps the template, and that a second Stop removes both.
func TestStopKeepsTheTemplateOfALeftoverActor(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	if err := rt.Start(context.Background(), testSpec()); err != nil {
		t.Fatal(err)
	}
	fake.fail["DeleteActor"] = status.Error(codes.Unavailable, "down")
	if err := rt.Stop(context.Background(), testRunID); status.Code(err) != codes.Unavailable {
		t.Fatalf("Stop = %v, want Unavailable", err)
	}
	if fake.templates[testRunID] == nil {
		t.Fatal("the template is gone and the actor exists")
	}
	delete(fake.fail, "DeleteActor")
	if err := rt.Stop(context.Background(), testRunID); err != nil {
		t.Fatal(err)
	}
	if len(fake.actors)+len(fake.templates)+len(fake.policies) != 0 {
		t.Fatal("an object of the stopped run exists")
	}
}

// TestStartOfACrashedActorIsFinal checks that the state of the actor decides
// whether a failed resume is final, and not the error of the resume.
func TestStartOfACrashedActorIsFinal(t *testing.T) {
	t.Parallel()

	crashed := &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_CRASHED, Crash: &ateapi.ActorCrash{Message: "pull refused"}}
	for name, tc := range map[string]struct {
		status *ateapi.ActorStatus
		resume error
		get    error
		final  bool
	}{
		"crash in this resume":     {status: crashed, resume: status.Error(codes.Internal, "workflow failed"), final: true},
		"crash in an earlier one":  {status: crashed, final: true},
		"crash with no free space": {status: crashed, resume: status.Error(codes.ResourceExhausted, "too many requests"), final: true},
		"suspended actor":          {status: &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED}, resume: status.Error(codes.Internal, "actor crashed")},
		"failed read":              {status: crashed, get: status.Error(codes.Unavailable, "down")},
	} {
		t.Run(name, func(t *testing.T) {
			fake, c := startFake(t)
			rt := New(c, testConfig())
			fake.fail["ResumeActor"] = status.Error(codes.Unavailable, "down")
			if err := rt.Start(context.Background(), testSpec()); err == nil {
				t.Fatal("the first start passed")
			}
			fake.actors[testRunID].Status = tc.status
			fake.fail["ResumeActor"], fake.fail["GetActor"] = tc.resume, tc.get
			err := rt.Start(context.Background(), testSpec())
			var crash *v2.CrashError
			if err == nil || errors.As(err, &crash) != tc.final || errors.Is(err, v2.ErrNoWorker) {
				t.Fatalf("Start = %v, want a crash = %t", err, tc.final)
			}
			if tc.final && crash.Message != "pull refused" {
				t.Errorf("message = %q", crash.Message)
			}
		})
	}
}

// TestGetMapsTheActorState checks the phase of each actor state.
func TestGetMapsTheActorState(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	if err := rt.Start(context.Background(), testSpec()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status *ateapi.ActorStatus
		want   v2.State
	}{
		{&ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_RESUMING}, v2.State{Phase: v2.PhaseRunning}},
		{&ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_DELETING}, v2.State{Phase: v2.PhaseRunning}},
		{
			&ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_CRASHED, Crash: &ateapi.ActorCrash{Message: "out of memory"}},
			v2.State{Phase: v2.PhaseCrashed, Message: "out of memory"},
		},
	} {
		fake.actors[testRunID].Status = tc.status
		if got, err := rt.Get(context.Background(), testRunID); err != nil || got != tc.want {
			t.Errorf("Get in state %v = (%+v, %v), want %+v", tc.status.GetState(), got, err, tc.want)
		}
	}
	fake.fail["GetActor"] = status.Error(codes.Unavailable, "down")
	if _, err := rt.Get(context.Background(), testRunID); status.Code(err) != codes.Unavailable {
		t.Errorf("Get with the API down = %v, want an error", err)
	}
}

// TestStatusReasons checks the reason of each failed check, in the order of the
// checks. Each case breaks its own check and the last check.
func TestStatusReasons(t *testing.T) {
	t.Parallel()

	active, draining := ateapi.WorkerState_WORKER_STATE_ACTIVE, ateapi.WorkerState_WORKER_STATE_DRAINING
	pool := map[string]string{"pool": "varroa"}
	denied := status.Error(codes.PermissionDenied, "permission denied")
	down := status.Error(codes.Unavailable, "down")
	cases := []struct {
		name   string
		change func(*fakeAPI, *Client)
		want   string
	}{
		{"no trust bundle", func(_ *fakeAPI, c *Client) { c.rootsPath += ".absent" }, ReasonNotInstalled},
		{"no DNS name", func(f *fakeAPI, c *Client) {
			f.fail["GetAtespace"] = down
			c.lookup = func(context.Context, string) ([]string, error) { return nil, &net.DNSError{IsNotFound: true} }
		}, ReasonNotInstalled},
		{"API down", func(f *fakeAPI, _ *Client) { f.fail["GetAtespace"] = down }, ReasonUnreachable},
		{"DNS server down", func(f *fakeAPI, c *Client) {
			f.fail["GetAtespace"] = down
			c.lookup = func(context.Context, string) ([]string, error) { return nil, &net.DNSError{IsTimeout: true} }
		}, ReasonUnreachable},
		{"token refused", func(f *fakeAPI, _ *Client) { f.token = "other" }, ReasonUnreachable},
		{"no atespace", func(f *fakeAPI, _ *Client) { delete(f.atespaces, testAtespace) }, ReasonAtespaceMissing},
		{"no role in the atespace", func(f *fakeAPI, _ *Client) { f.fail["GetAtespace"] = denied }, ReasonAtespaceMissing},
		{"no worker", func(f *fakeAPI, _ *Client) { f.pages = nil }, ReasonNoWorker},
		{"no active worker", func(f *fakeAPI, _ *Client) { f.pages = [][]*ateapi.Worker{{worker(draining, pool)}} }, ReasonNoWorker},
		{"no worker of the selector", func(f *fakeAPI, _ *Client) {
			f.pages = [][]*ateapi.Worker{{worker(active, map[string]string{"pool": "other"}), worker(active, nil)}}
		}, ReasonNoWorker},
		{"no right to list workers and no https", func(f *fakeAPI, _ *Client) { f.fail["ListWorkers"] = denied }, ReasonDashboardNotHTTPS},
		{"API down at the worker list", func(f *fakeAPI, _ *Client) { f.fail["ListWorkers"] = down }, ReasonUnreachable},
		{"dashboard with no https", func(*fakeAPI, *Client) {}, ReasonDashboardNotHTTPS},
	}
	for _, tc := range cases {
		fake, c := startFake(t)
		tc.change(fake, c)
		cfg := testConfig()
		cfg.DashboardHTTPS = false
		st, err := New(c, cfg).Status(context.Background())
		if err != nil || st.Ready || st.Reason != tc.want || st.Message == "" {
			t.Errorf("%s: Status = (%+v, %v), want not ready with %s", tc.name, st, err, tc.want)
		}
	}
}

// TestStatusReady checks that a worker on a later page makes the runtime ready.
func TestStatusReady(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	fake.pages = append([][]*ateapi.Worker{{}}, fake.pages...)
	st, err := New(c, testConfig()).Status(context.Background())
	if err != nil || st != (v2.Status{Ready: true}) {
		t.Fatalf("Status = (%+v, %v), want ready", st, err)
	}
}

// TestStatusReadyWithNoRightToListWorkers checks that an operator with no
// global role is ready.
func TestStatusReadyWithNoRightToListWorkers(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	fake.fail["ListWorkers"] = status.Error(codes.PermissionDenied, "permission denied")
	st, err := New(c, testConfig()).Status(context.Background())
	if err != nil || st != (v2.Status{Ready: true}) {
		t.Fatalf("Status = (%+v, %v), want ready", st, err)
	}
}

// TestStartWithNoFreeWorker checks that Start names a missing worker and that
// Stop removes the objects that Start left.
func TestStartWithNoFreeWorker(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	fake.fail["ResumeActor"] = status.Error(codes.ResourceExhausted, "no free worker")
	err := rt.Start(context.Background(), testSpec())
	if !errors.Is(err, v2.ErrNoWorker) || !strings.Contains(err.Error(), "no free worker") {
		t.Fatalf("Start = %v, want ErrNoWorker with the cause", err)
	}
	if len(fake.actors) != 1 || len(fake.templates) != 1 || len(fake.policies) != 1 {
		t.Fatal("Start removed an object, so a second Start cannot continue")
	}
	if err := rt.Stop(context.Background(), testRunID); err != nil {
		t.Fatal(err)
	}
	if len(fake.actors)+len(fake.templates)+len(fake.policies) != 0 {
		t.Fatal("an object of the stopped run exists")
	}
}

// TestStartLargerThanEachWorker checks that Start names workers that are too
// small, and that Stop removes the suspended actor and its template. The text is
// errActorDoesNotFit of cmd/ateapi/internal/controlapi/workflow_resume.go in
// Agent Substrate v1.1.0. Read that file again for each new release, and then
// change the release and the text here.
func TestStartLargerThanEachWorker(t *testing.T) {
	t.Parallel()

	const release, text = "v1.1.0", "the actor is larger than every eligible worker"
	doc, err := os.ReadFile("ateapi/doc.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "release "+release+".") {
		t.Fatalf("the copied client is not of the release %s, so check the text of the refusal", release)
	}

	fake, c := startFake(t)
	rt := New(c, testConfig())
	fake.fail["ResumeActor"] = status.Error(codes.FailedPrecondition, text)
	err = rt.Start(context.Background(), testSpec())
	if !errors.Is(err, v2.ErrWorkerTooSmall) || !errors.Is(err, v2.ErrNoWorker) || !strings.Contains(err.Error(), text) {
		t.Fatalf("Start = %v, want ErrWorkerTooSmall with the cause", err)
	}
	if got := fake.actors[testRunID].GetStatus().GetState(); got != ateapi.ActorState_ACTOR_STATE_SUSPENDED || fake.templates[testRunID] == nil {
		t.Fatalf("state = %v, want a suspended actor with its template", got)
	}
	if err := rt.Stop(context.Background(), testRunID); err != nil {
		t.Fatal(err)
	}
	if len(fake.actors)+len(fake.templates)+len(fake.policies) != 0 {
		t.Fatal("an object of the stopped run exists")
	}
}

// TestStartRepeatsAfterAShortState checks that each other refusal of a resume
// stays without a final cause, so the supervisor sends the start again.
func TestStartRepeatsAfterAShortState(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	for _, cause := range []error{
		status.Error(codes.FailedPrecondition, "AssignWorker prerequisite not met for Actor: a/b (got: ACTOR_STATE_SUSPENDING, want ACTOR_STATE_SUSPENDED)"),
		status.Error(codes.FailedPrecondition, "worker w-1 has no node name"),
		status.Error(codes.Aborted, "another operation is in progress for this actor"),
		status.Error(codes.Unavailable, "worker w-1 assigned to actor a/b is unavailable"),
		status.Error(codes.Internal, "while finding atelet on node"),
	} {
		fake.fail["ResumeActor"] = cause
		err := rt.Start(context.Background(), testSpec())
		var crash *v2.CrashError
		if status.Code(err) != status.Code(cause) || errors.Is(err, v2.ErrNoWorker) || errors.Is(err, v2.ErrInvalidSpec) || errors.As(err, &crash) {
			t.Errorf("Start = %v, want only the cause %v", err, cause)
		}
	}
	delete(fake.fail, "ResumeActor")
	if err := rt.Start(context.Background(), testSpec()); err != nil || fake.resumes != 1 {
		t.Errorf("Start = %v with %d resumes, want 1 resume", err, fake.resumes)
	}
}

// TestStartOfARefusedSpecIsFinal checks that a refusal of the API validation is
// final at each call that sends an object.
func TestStartOfARefusedSpecIsFinal(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	long := testSpec()
	long.Command = []string{"sh", "-c", strings.Repeat("a", maxArg+1)}
	if err := rt.Start(context.Background(), long); !errors.Is(err, v2.ErrInvalidSpec) || !strings.Contains(err.Error(), "Too long") {
		t.Errorf("Start with a long command = %v, want ErrInvalidSpec with the cause", err)
	}
	for _, method := range []string{"CreateActorTemplate", "CreateActor", "CreateActorEgressPolicy", "ResumeActor"} {
		fake.fail[method] = invalid("bad field")
		if err := rt.Start(context.Background(), testSpec()); !errors.Is(err, v2.ErrInvalidSpec) || !strings.Contains(err.Error(), "bad field") {
			t.Errorf("%s: Start = %v, want ErrInvalidSpec with the cause", method, err)
		}
		delete(fake.fail, method)
	}
}

// TestStartRefusesAnotherSpec checks that a Start with another spec of the same
// run id sends no resume and changes no object, and that the first spec still
// completes the start.
func TestStartRefusesAnotherSpec(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*v2.Spec){
		"fewer rules": func(s *v2.Spec) { s.Rules = s.Rules[:1] },
		"no rules":    func(s *v2.Spec) { s.Rules = nil },
		"other audience": func(s *v2.Spec) {
			s.Rules[0].Inject = &v2.Injection{Audience: "other", Header: "Authorization", Prefix: "Bearer "}
		},
		"other image":  func(s *v2.Spec) { s.Image = "registry.invalid/other" + testDigest },
		"other commit": func(s *v2.Spec) { s.Workspace.BaseCommit = "fedcba9876543210fedcba9876543210fedcba98" },
	} {
		fake, c := startFake(t)
		rt := New(c, testConfig())
		fake.fail["ResumeActor"] = status.Error(codes.ResourceExhausted, "no free worker")
		if err := rt.Start(context.Background(), testSpec()); !errors.Is(err, v2.ErrNoWorker) {
			t.Fatalf("%s: first Start = %v, want ErrNoWorker", name, err)
		}
		delete(fake.fail, "ResumeActor")
		fake.calls = nil
		template, policy := proto.CloneOf(fake.templates[testRunID]), proto.CloneOf(fake.policies[testRunID])

		other := testSpec()
		change(&other)
		if err := rt.Start(context.Background(), other); !errors.Is(err, v2.ErrSpecMismatch) {
			t.Errorf("%s: Start = %v, want ErrSpecMismatch", name, err)
		}
		if slices.Contains(fake.calls, "ResumeActor") || fake.resumes != 0 {
			t.Errorf("%s: a refused Start sent a resume", name)
		}
		if !proto.Equal(template, fake.templates[testRunID]) || !proto.Equal(policy, fake.policies[testRunID]) {
			t.Errorf("%s: a refused Start changed an object", name)
		}
		if err := rt.Start(context.Background(), testSpec()); err != nil || fake.resumes != 1 {
			t.Errorf("%s: Start with the first spec = %v with %d resumes, want 1 resume", name, err, fake.resumes)
		}
	}
}

// TestStartAcceptsTheSameRulesInAnotherOrder checks that a retry after a partial
// start accepts a stored policy with the same rules in another order.
func TestStartAcceptsTheSameRulesInAnotherOrder(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	rt := New(c, testConfig())
	fake.fail["ResumeActor"] = status.Error(codes.Unavailable, "down")
	if err := rt.Start(context.Background(), testSpec()); status.Code(err) != codes.Unavailable {
		t.Fatalf("first Start = %v, want Unavailable", err)
	}
	delete(fake.fail, "ResumeActor")
	stored := fake.policies[testRunID].GetRules()
	slices.Reverse(stored)

	if err := rt.Start(context.Background(), testSpec()); err != nil {
		t.Fatalf("Start with the rules in another order = %v, want success", err)
	}
	if fake.resumes != 1 {
		t.Fatalf("%d resumes, want 1", fake.resumes)
	}
}

// TestStartWithNoRulesDeniesAllTraffic checks that a spec with no rules still
// gets a policy, and that the policy has no rule. The API denies the traffic
// that no rule matches.
func TestStartWithNoRulesDeniesAllTraffic(t *testing.T) {
	t.Parallel()

	fake, c := startFake(t)
	spec := testSpec()
	spec.Rules = nil
	if err := New(c, testConfig()).Start(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	policy := fake.policies[testRunID]
	if policy == nil || len(policy.GetRules()) != 0 {
		t.Fatalf("policy = %v, want a policy with no rule", policy)
	}
}

// TestCallsAreBounded checks that a call to an API that never answers ends at
// the bound of the call, or at an earlier deadline of the caller.
func TestCallsAreBounded(t *testing.T) {
	t.Parallel()

	const short = 50 * time.Millisecond
	statusCall := func(ctx context.Context, rt *Runtime) error {
		st, err := rt.Status(ctx)
		if err == nil && st.Reason != ReasonUnreachable {
			return fmt.Errorf("status = %+v, want %s", st, ReasonUnreachable)
		}
		return err
	}
	startCall := func(ctx context.Context, rt *Runtime) error {
		if err := rt.Start(ctx, testSpec()); status.Code(err) != codes.DeadlineExceeded {
			return fmt.Errorf("start = %w, want DeadlineExceeded", err)
		}
		return nil
	}
	for _, tc := range []struct {
		name         string
		hang         string
		call, resume time.Duration
		caller       time.Duration
		run          func(context.Context, *Runtime) error
	}{
		{"status", "GetAtespace", short, time.Hour, time.Hour, statusCall},
		{"worker list", "ListWorkers", 2 * time.Second, time.Hour, time.Hour, statusCall},
		{"resume", "ResumeActor", time.Hour, short, time.Hour, startCall},
		{"caller", "GetAtespace", time.Hour, time.Hour, short, statusCall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake, c := startFake(t)
			fake.hang = tc.hang
			c.callTimeout, c.resumeTimeout = tc.call, tc.resume
			ctx, cancel := context.WithTimeout(context.Background(), tc.caller)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tc.run(ctx, New(c, testConfig())) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the call did not end at its bound")
			}
		})
	}
}

// TestDialSetsTheBounds pins the bounds of a client.
func TestDialSetsTheBounds(t *testing.T) {
	t.Parallel()

	_, c := startFake(t)
	if c.callTimeout != 30*time.Second || c.resumeTimeout != 4*time.Minute {
		t.Fatalf("bounds = %v and %v, want 30s and 4m", c.callTimeout, c.resumeTimeout)
	}
}
