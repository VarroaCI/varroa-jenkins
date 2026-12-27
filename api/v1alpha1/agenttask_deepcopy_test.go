package v1alpha1

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fullAgentTask returns an AgentTask that sets every field.
func fullAgentTask() *AgentTask {
	enabled := true
	prefix := "Token "
	next := metav1.NewTime(time.Unix(1700003600, 0))
	return &AgentTask{
		TypeMeta:   metav1.TypeMeta{APIVersion: "varroa.dev/v1alpha1", Kind: "AgentTask"},
		ObjectMeta: metav1.ObjectMeta{Name: "review", Namespace: "ns-a", Labels: map[string]string{"k": "v"}},
		Spec: AgentTaskSpec{
			TenantRef:   AgentTaskTenantRef{Name: "tenant-a"},
			Enabled:     &enabled,
			Image:       "registry.example.com/agent@sha256:abc",
			Command:     []string{"/agent", "run"},
			Env:         []AgentTaskEnv{{Name: "LOG_LEVEL", Value: "debug"}},
			Goal:        "Fix the build.",
			Model:       "m",
			DataSharing: "logs",
			Triggers: []AgentTaskTrigger{
				{Type: AgentTaskTriggerPlatform, Events: []string{"run.failed"}, Debounce: &metav1.Duration{Duration: 5 * time.Minute}},
				{Type: AgentTaskTriggerCron, Schedule: "0 3 * * *", TimeZone: "UTC"},
				{Type: AgentTaskTriggerForge, Events: []string{"push"}, Repository: "https://git.example.org/o/r"},
				{Type: AgentTaskTriggerPipeline, Jobs: []string{"app/main"}},
			},
			Workspace: &AgentTaskWorkspace{Repository: "https://git.example.org/o/r", Ref: "main"},
			Reach: []AgentTaskReach{{
				Host: "api.example.org", Port: 443, Scheme: "https", Passthrough: true, Env: "API_KEY", AllowForks: true,
				Credential: &AgentTaskReachCredential{
					// The CRD refuses the two sources together. The copy test needs both.
					SecretRef: &AgentTaskSecretRef{Name: "s", Key: "k"}, EngineCredential: "e", Header: "Authorization", Prefix: &prefix,
				},
			}},
			Outputs: AgentTaskOutputs{
				Notes: true, Webhook: true, Review: true,
				Issues: &AgentTaskIssues{Repo: "https://git.example.org/o/r", Forge: "gitea", Labels: []string{"bug"}},
				PullRequest: &AgentTaskPullRequest{
					Base:      "main",
					FollowUps: &AgentTaskFollowUps{Causes: []string{"build_failed"}},
				},
			},
			Limits: &AgentTaskLimits{
				Timeout: &metav1.Duration{Duration: time.Hour}, CPU: resource.MustParse("500m"), Memory: resource.MustParse("1Gi"),
				Concurrency: 2, RunsPerDay: 10, ConcurrencyPolicy: AgentTaskConcurrencyReplace,
			},
			Unattended: []string{AgentTaskUnattendedPullRequest},
		},
		Status: AgentTaskStatus{
			Conditions:         []metav1.Condition{{Type: AgentTaskCondAccepted, Status: metav1.ConditionTrue, Reason: "Accepted", LastTransitionTime: next}},
			LastRun:            &AgentTaskLastRun{ID: "r1", Trigger: "cron", State: "completed", At: metav1.NewTime(time.Unix(1700000000, 0))},
			NextFire:           &next,
			BoundTenant:        &AgentTaskBoundTenant{Name: "tenant-a", UID: "tenant-uid"},
			ObservedGeneration: 2,
		},
	}
}

// requireFilled fails for a zero field of a v1alpha1 struct, so a new field
// cannot miss the copy test.
func requireFilled(t *testing.T, v reflect.Value, path string) {
	t.Helper()
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			t.Errorf("%s is nil in the fixture", path)
			return
		}
		requireFilled(t, v.Elem(), path)
	case reflect.Slice:
		if v.Len() == 0 {
			t.Errorf("%s is empty in the fixture", path)
			return
		}
		// Each trigger type uses its own fields, so no one entry is full.
		if v.Type().Elem() == reflect.TypeFor[AgentTaskTrigger]() {
			return
		}
		for i := range v.Len() {
			requireFilled(t, v.Index(i), path+"[]")
		}
	case reflect.Struct:
		if v.Type().PkgPath() != reflect.TypeFor[AgentTask]().PkgPath() {
			return
		}
		for i := range v.NumField() {
			requireFilled(t, v.Field(i), path+"."+v.Type().Field(i).Name)
		}
	default:
		if v.IsZero() {
			t.Errorf("%s is zero in the fixture", path)
		}
	}
}

// assertNoSharedMemory fails when a copy shares a pointer, a slice, or a map
// with its source.
func assertNoSharedMemory(t *testing.T, a, b reflect.Value, path string) {
	t.Helper()
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() {
			return
		}
		if a.Pointer() == b.Pointer() {
			t.Errorf("%s shares its pointer with the source", path)
			return
		}
		assertNoSharedMemory(t, a.Elem(), b.Elem(), path)
	case reflect.Slice:
		if a.Len() == 0 {
			return
		}
		if a.Pointer() == b.Pointer() {
			t.Errorf("%s shares its array with the source", path)
			return
		}
		for i := range a.Len() {
			assertNoSharedMemory(t, a.Index(i), b.Index(i), path+"[]")
		}
	case reflect.Map:
		if a.Len() > 0 && a.Pointer() == b.Pointer() {
			t.Errorf("%s shares its map with the source", path)
		}
	case reflect.Struct:
		switch a.Interface().(type) {
		case metav1.Time, resource.Quantity:
			return
		}
		for i := range a.NumField() {
			assertNoSharedMemory(t, a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name)
		}
	}
}

// TestAgentTaskDeepCopy checks that each hand-written copy equals its source
// and shares no memory with it.
func TestAgentTaskDeepCopy(t *testing.T) {
	src := fullAgentTask()
	requireFilled(t, reflect.ValueOf(src.Spec), "spec")
	requireFilled(t, reflect.ValueOf(src.Status), "status")

	cp := src.DeepCopy()
	if !reflect.DeepEqual(src, cp) {
		t.Fatal("copy differs from source")
	}
	assertNoSharedMemory(t, reflect.ValueOf(*src), reflect.ValueOf(*cp), "AgentTask")

	*cp.Spec.Enabled = false
	cp.Spec.Command[0] = "changed"
	cp.Spec.Env[0].Value = "changed"
	cp.Spec.Triggers[0].Events[0] = "changed"
	cp.Spec.Triggers[0].Debounce.Duration = 0
	cp.Spec.Triggers[3].Jobs[0] = "changed"
	cp.Spec.Workspace.Ref = "changed"
	*cp.Spec.Reach[0].Credential.Prefix = "changed"
	cp.Spec.Reach[0].Credential.SecretRef.Name = "changed"
	cp.Spec.Outputs.Issues.Labels[0] = "changed"
	cp.Spec.Outputs.PullRequest.Base = "changed"
	cp.Spec.Limits.Timeout.Duration = 0
	cp.Spec.Limits.CPU.Add(resource.MustParse("1"))
	cp.Spec.Limits.Memory.Add(resource.MustParse("1"))
	cp.Spec.Unattended[0] = "changed"
	cp.Status.Conditions[0].Reason = "changed"
	cp.Status.LastRun.State = "changed"
	cp.Status.NextFire.Time = time.Time{}
	cp.Status.BoundTenant.UID = "changed"
	cp.Labels["k"] = "changed"
	if !reflect.DeepEqual(src, fullAgentTask()) {
		t.Fatal("a change of the copy changed the source")
	}
	if _, ok := src.DeepCopyObject().(*AgentTask); !ok {
		t.Fatal("DeepCopyObject returns the wrong type")
	}
	if (*AgentTask)(nil).DeepCopy() != nil {
		t.Fatal("a nil task must copy to nil")
	}

	list := &AgentTaskList{Items: []AgentTask{*fullAgentTask()}}
	listCopy := list.DeepCopy()
	if !reflect.DeepEqual(list, listCopy) {
		t.Fatal("list copy differs from source")
	}
	assertNoSharedMemory(t, reflect.ValueOf(*list), reflect.ValueOf(*listCopy), "AgentTaskList")
	if _, ok := list.DeepCopyObject().(*AgentTaskList); !ok {
		t.Fatal("the DeepCopyObject of the list returns the wrong type")
	}
}

// TestAgentTaskCopyOfEachPart copies each sub-type through its own DeepCopy.
func TestAgentTaskCopyOfEachPart(t *testing.T) {
	src := fullAgentTask()
	s := &src.Spec
	pairs := map[string][2]any{
		"spec":       {s, s.DeepCopy()},
		"tenantRef":  {&s.TenantRef, s.TenantRef.DeepCopy()},
		"env":        {&s.Env[0], s.Env[0].DeepCopy()},
		"trigger":    {&s.Triggers[0], s.Triggers[0].DeepCopy()},
		"pipeline":   {&s.Triggers[3], s.Triggers[3].DeepCopy()},
		"workspace":  {s.Workspace, s.Workspace.DeepCopy()},
		"reach":      {&s.Reach[0], s.Reach[0].DeepCopy()},
		"credential": {s.Reach[0].Credential, s.Reach[0].Credential.DeepCopy()},
		"secretRef":  {s.Reach[0].Credential.SecretRef, s.Reach[0].Credential.SecretRef.DeepCopy()},
		"outputs":    {&s.Outputs, s.Outputs.DeepCopy()},
		"issues":     {s.Outputs.Issues, s.Outputs.Issues.DeepCopy()},
		"pr":         {s.Outputs.PullRequest, s.Outputs.PullRequest.DeepCopy()},
		"followUps":  {s.Outputs.PullRequest.FollowUps, s.Outputs.PullRequest.FollowUps.DeepCopy()},
		"limits":     {s.Limits, s.Limits.DeepCopy()},
		"status":     {&src.Status, src.Status.DeepCopy()},
		"lastRun":    {src.Status.LastRun, src.Status.LastRun.DeepCopy()},
		"bound":      {src.Status.BoundTenant, src.Status.BoundTenant.DeepCopy()},
	}
	for name, p := range pairs {
		if !reflect.DeepEqual(p[0], p[1]) {
			t.Errorf("%s: copy differs from source", name)
		}
		assertNoSharedMemory(t, reflect.ValueOf(p[0]), reflect.ValueOf(p[1]), name)
	}
}

// TestAgentTaskEmptyValuesOnTheWire checks the values that an admission default
// or a merge would change: an empty prefix is sent, and an unset quantity is not.
func TestAgentTaskEmptyValuesOnTheWire(t *testing.T) {
	empty := ""
	b, err := json.Marshal(AgentTaskReachCredential{Prefix: &empty})
	if err != nil {
		t.Fatal(err)
	}
	var cred map[string]any
	if err := json.Unmarshal(b, &cred); err != nil {
		t.Fatal(err)
	}
	if v, ok := cred["prefix"]; !ok || v != "" {
		t.Errorf("prefix = %v (sent %v), want the empty string", v, ok)
	}
	b, err = json.Marshal(AgentTaskLimits{Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"concurrency":1}` {
		t.Errorf("limits = %s, want no cpu and no memory", b)
	}
}
