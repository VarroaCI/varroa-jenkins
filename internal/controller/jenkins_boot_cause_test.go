package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/overlay"
)

// bootLogRecord formats one Jenkins log record header with a fixed timestamp.
func bootLogRecord(id, level, source, msg string) string {
	return "2026-12-04 05:36:24.505+0000 [id=" + id + "]\t" + level + "\t" + source + ": " + msg
}

func TestJenkinsBootCause(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "jenkins-boot", "casc-unknown-attribute.log"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	onTask := "jenkins.InitReactorRunner$1#onTaskFailed"

	cases := []struct {
		name string
		log  string
		want string
	}{
		{
			name: "casc unknown attribute fixture",
			log:  string(fixture),
			want: "Failed ConfigurationAsCode.init: io.jenkins.plugins.casc.UnknownAttributesException: appearance: Invalid configuration elements for type: class jenkins.appearance.AppearanceCategory : simpleTheme.",
		},
		{
			name: "plugin load failure takes one dependency line",
			log: strings.Join([]string{
				bootLogRecord("40", "SEVERE", onTask, "Failed Loading plugin varroa-realm"),
				"java.io.IOException: Failed to load: varroa-realm (1.0)",
				"[LF]> - Update required: git-client 4.0 (needs 5.0)",
				"\tat hudson.PluginWrapper.resolvePluginDependencies(PluginWrapper.java:1)",
				"Caused: hudson.PluginWrapper$PluginException",
			}, "\n"),
			want: "Failed Loading plugin varroa-realm: java.io.IOException: Failed to load: varroa-realm (1.0) - Update required: git-client 4.0 (needs 5.0)",
		},
		{
			name: "onTaskFailed wins over an earlier SEVERE record",
			log: strings.Join([]string{
				bootLogRecord("12", "SEVERE", "hudson.model.Other#run", "unrelated failure"),
				"java.lang.IllegalStateException: unrelated",
				bootLogRecord("13", "SEVERE", onTask, "Failed ConfigurationAsCode.init"),
				"io.example.Boom: broke",
			}, "\n"),
			want: "Failed ConfigurationAsCode.init: io.example.Boom: broke",
		},
		{
			name: "BootFailure record is the fallback",
			log: strings.Join([]string{
				bootLogRecord("12", "SEVERE", "some.Other#x", "first"),
				bootLogRecord("60", "SEVERE", "hudson.util.BootFailure#publish", "Failed to initialize Jenkins"),
			}, "\n"),
			want: "Failed to initialize Jenkins",
		},
		{
			name: "a first SEVERE record of any logger gives its message only",
			log: strings.Join([]string{
				bootLogRecord("12", "SEVERE", "some.Other#x", "first failure"),
				"io.example.Boom: value=secret",
				"[LF]> - Update required: git-client 4.0 (needs 5.0)",
			}, "\n"),
			want: "first failure",
		},
		{
			name: "a URL user-info part is replaced before the bound",
			log: strings.Join([]string{
				bootLogRecord("9", "SEVERE", onTask, "Failed to load https://bob:hunter2@git.example.com/x"),
				"io.example.Boom: broke",
			}, "\n"),
			want: "Failed to load https://***@git.example.com/x: io.example.Boom: broke",
		},
		{
			name: "a token-only URL user-info part is replaced",
			log: strings.Join([]string{
				bootLogRecord("9", "SEVERE", onTask, "Clone from https://ghp_tokenvalue@git.example.com/repo failed"),
			}, "\n"),
			want: "Clone from https://***@git.example.com/repo failed",
		},
		{
			name: "no SEVERE record",
			log: strings.Join([]string{
				bootLogRecord("1", "INFO", "jenkins.InitReactorRunner$1#onAttained", "System config loaded"),
			}, "\n"),
			want: "",
		},
		{
			name: "SEVERE record with no exception line",
			log: strings.Join([]string{
				bootLogRecord("9", "SEVERE", onTask, "Failed ConfigurationAsCode.init"),
				bootLogRecord("10", "INFO", "hudson.lifecycle.Lifecycle#onStatusUpdate", "Stopping Jenkins"),
			}, "\n"),
			want: "Failed ConfigurationAsCode.init",
		},
		{
			name: "arguments line after the exception is never taken",
			log: strings.Join([]string{
				bootLogRecord("9", "SEVERE", onTask, "Failed ConfigurationAsCode.init"),
				"io.example.Boom: broke",
				"[LF]> Arguments: [secret-value]",
			}, "\n"),
			want: "Failed ConfigurationAsCode.init: io.example.Boom: broke",
		},
		{
			name: "stack frames and Caused lines are never taken",
			log: strings.Join([]string{
				bootLogRecord("9", "SEVERE", onTask, "Failed ConfigurationAsCode.init"),
				"io.example.Boom: broke",
				"\tat io.example.Boom.run(Boom.java:1)",
				"Caused: io.example.Inner: inner",
			}, "\r\n"),
			want: "Failed ConfigurationAsCode.init: io.example.Boom: broke",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := jenkinsBootCause(tc.log)
			if got != tc.want {
				t.Errorf("jenkinsBootCause() =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestJenkinsBootCauseBoundsTheLengthAtARuneBoundary(t *testing.T) {
	// Each é is two bytes, so the cut point falls inside a rune unless the
	// cut backs up to a rune start.
	log := strings.Join([]string{
		bootLogRecord("9", "SEVERE", "jenkins.InitReactorRunner$1#onTaskFailed", "Failed ConfigurationAsCode.init"),
		"io.example.Boom: " + strings.Repeat("é", 400),
	}, "\n")

	got := jenkinsBootCause(log)
	if len(got) > bootCauseMaxBytes {
		t.Fatalf("len = %d, want at most %d", len(got), bootCauseMaxBytes)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("cause %q does not end with the ellipsis", got)
	}
	if !utf8.ValidString(got) {
		t.Errorf("cause is not valid UTF-8")
	}
}

// crashPod returns a crash-looping Jenkins pod with the given UID and restart
// count. Its last termination is exit code 5.
func crashPod(uid string, restarts int32) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: "jenkins-0"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:                 overlay.JenkinsContainerName,
			RestartCount:         restarts,
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off 5m0s"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 5, Reason: "Error"}},
		}}},
	}
}

const crashStateMessage = "jenkins container exited with code 5 (5 restarts): CrashLoopBackOff: back-off 5m0s"

func fixtureLog(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "jenkins-boot", "casc-unknown-attribute.log"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return string(data)
}

func bootMessage(t *testing.T, cr *v1alpha1.Controller) string {
	t.Helper()
	cond := findCondition(cr.Status.Conditions, v1alpha1.ConditionJenkinsBootFailed)
	if cond == nil {
		t.Fatal("ConditionJenkinsBootFailed absent")
	}
	return cond.Message
}

func TestApplyJenkinsBootFailure_ReadsThePreviousLogOnce(t *testing.T) {
	client := newTestClientWithBundle()
	client.previousJenkinsLog = fixtureLog(t)
	rec := newTestReconciler(client)
	cr := testController("test", "ns1", v1alpha1.ControllerPhaseProvisioning)
	pod := crashPod("u1", 5)

	rec.applyJenkinsBootFailure(context.Background(), cr, pod)
	rec.applyJenkinsBootFailure(context.Background(), cr, pod)

	if client.podLogCalls != 1 {
		t.Fatalf("pod log reads = %d, want 1", client.podLogCalls)
	}
	opts := client.lastPodLogOpts
	if opts.Container != overlay.JenkinsContainerName || !opts.Previous {
		t.Errorf("options container/previous = %q/%v, want %q/true", opts.Container, opts.Previous, overlay.JenkinsContainerName)
	}
	if opts.TailLines == nil || *opts.TailLines != 400 {
		t.Errorf("TailLines = %v, want 400", opts.TailLines)
	}
	if opts.LimitBytes == nil || *opts.LimitBytes != 256<<10 {
		t.Errorf("LimitBytes = %v, want 262144", opts.LimitBytes)
	}
	want := "Failed ConfigurationAsCode.init: io.jenkins.plugins.casc.UnknownAttributesException: appearance: Invalid configuration elements for type: class jenkins.appearance.AppearanceCategory : simpleTheme.\n" + crashStateMessage
	if got := bootMessage(t, cr); got != want {
		t.Errorf("message =\n%q\nwant\n%q", got, want)
	}
}

func TestApplyJenkinsBootFailure_ReadsAgainAfterARestart(t *testing.T) {
	client := newTestClientWithBundle()
	client.previousJenkinsLog = fixtureLog(t)
	rec := newTestReconciler(client)
	cr := testController("test", "ns1", v1alpha1.ControllerPhaseProvisioning)

	rec.applyJenkinsBootFailure(context.Background(), cr, crashPod("u1", 5))
	rec.applyJenkinsBootFailure(context.Background(), cr, crashPod("u1", 6))

	if client.podLogCalls != 2 {
		t.Fatalf("pod log reads = %d, want 2", client.podLogCalls)
	}
}

func TestApplyJenkinsBootFailure_NewPodUIDReadsAgain(t *testing.T) {
	client := newTestClientWithBundle()
	client.previousJenkinsLog = fixtureLog(t)
	rec := newTestReconciler(client)
	cr := testController("test", "ns1", v1alpha1.ControllerPhaseProvisioning)

	rec.applyJenkinsBootFailure(context.Background(), cr, crashPod("u1", 5))
	rec.applyJenkinsBootFailure(context.Background(), cr, crashPod("u2", 5))

	if client.podLogCalls != 2 {
		t.Fatalf("pod log reads = %d, want 2", client.podLogCalls)
	}
}

func TestApplyJenkinsBootFailure_NoCauseKeepsTheStateMessage(t *testing.T) {
	client := newTestClientWithBundle()
	rec := newTestReconciler(client)
	cr := testController("test", "ns1", v1alpha1.ControllerPhaseProvisioning)

	rec.applyJenkinsBootFailure(context.Background(), cr, crashPod("u1", 5))

	if got := bootMessage(t, cr); got != crashStateMessage {
		t.Errorf("message = %q, want %q", got, crashStateMessage)
	}
}

func TestApplyJenkinsBootFailure_ReadErrorWaitsForTheNextRestart(t *testing.T) {
	client := newTestClientWithBundle()
	client.podLogErr = context.DeadlineExceeded
	rec := newTestReconciler(client)
	cr := testController("test", "ns1", v1alpha1.ControllerPhaseProvisioning)
	pod := crashPod("u1", 5)

	rec.applyJenkinsBootFailure(context.Background(), cr, pod)
	rec.applyJenkinsBootFailure(context.Background(), cr, pod)

	if client.podLogCalls != 1 {
		t.Fatalf("pod log reads = %d, want 1 (a failed read is not retried before the next restart)", client.podLogCalls)
	}
	if got := bootMessage(t, cr); got != crashStateMessage {
		t.Errorf("message = %q, want the state only", got)
	}
}

func TestApplyJenkinsBootFailure_ImagePullReadsNoLog(t *testing.T) {
	client := newTestClientWithBundle()
	rec := newTestReconciler(client)
	cr := testController("test", "ns1", v1alpha1.ControllerPhaseProvisioning)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("u1"), Name: "jenkins-0"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  overlay.JenkinsContainerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "pull denied"}},
		}}},
	}

	rec.applyJenkinsBootFailure(context.Background(), cr, pod)

	if client.podLogCalls != 0 {
		t.Fatalf("pod log reads = %d, want 0", client.podLogCalls)
	}
}

func TestApplyJenkinsBootFailure_RecoveryForgetsTheCause(t *testing.T) {
	client := newTestClientWithBundle()
	client.previousJenkinsLog = fixtureLog(t)
	rec := newTestReconciler(client)
	cr := testController("test", "ns1", v1alpha1.ControllerPhaseProvisioning)
	key := cr.Namespace + "/" + cr.Name

	rec.applyJenkinsBootFailure(context.Background(), cr, crashPod("u1", 5))
	if _, ok := rec.bootCauses[key]; !ok {
		t.Fatal("cause not cached after a crash")
	}

	recovered := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("u1"), Name: "jenkins-0"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:  overlay.JenkinsContainerName,
			Ready: true,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	}
	rec.applyJenkinsBootFailure(context.Background(), cr, recovered)
	if _, ok := rec.bootCauses[key]; ok {
		t.Fatal("cause still cached after recovery")
	}

	rec.applyJenkinsBootFailure(context.Background(), cr, crashPod("u1", 5))
	if client.podLogCalls != 2 {
		t.Fatalf("pod log reads = %d, want 2 (a crash after recovery reads again)", client.podLogCalls)
	}
}
