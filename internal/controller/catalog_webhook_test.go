package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

const webhookTestSecretName = "git-src-catalog-webhook"

// webhookTestSource is a git source with no pending sync, so a tick runs no sync.
func webhookTestSource(enabled bool) *v1alpha1.CatalogSource {
	last := metav1.NewTime(time.Now())
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "git-src", Namespace: testOperatorNS, UID: types.UID("u1")},
		Spec:       v1alpha1.CatalogSourceSpec{RepoURL: "https://example.com/repo"},
		Status: v1alpha1.CatalogSourceStatus{
			Phase:            v1alpha1.CatalogSyncReady,
			ObservedRevision: "r",
			LastSyncTime:     &last,
		},
	}
	if enabled {
		src.Spec.Webhook = &v1alpha1.CatalogSourceWebhookSpec{Enabled: true}
	}
	return src
}

// webhookTestSetup seeds src and builds a reconciler with a fake Secret client.
func webhookTestSetup(t *testing.T, src *v1alpha1.CatalogSource) (*catalogTestClient, *fake.Clientset, *CatalogReconciler) {
	t.Helper()
	cs := fake.NewSimpleClientset()
	tc := newCatalogTestClient()
	crdstore.MustSeed(tc.store, src)
	r := newUCReconciler(t, tc, "")
	r.SetWebhookSecrets(&ClientsetClient{clientset: cs})
	return tc, cs, r
}

func getWebhookTestSecret(t *testing.T, cs *fake.Clientset) *corev1.Secret {
	t.Helper()
	s, err := cs.CoreV1().Secrets(testOperatorNS).Get(context.Background(), webhookTestSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get secret %s: %v", webhookTestSecretName, err)
	}
	return s
}

// secretWrites counts the write actions on the fake client. A read is not a write.
func secretWrites(cs *fake.Clientset) int {
	n := 0
	for _, a := range cs.Actions() {
		switch a.GetVerb() {
		case "create", "update", "patch", "delete":
			n++
		}
	}
	return n
}

func webhookCondition(t *testing.T, src *v1alpha1.CatalogSource) *v1alpha1.TemplateCatalogCondition {
	t.Helper()
	c := findTemplateCatalogCondition(src.Status.Conditions, webhookReadyCondition)
	if c == nil {
		t.Fatal("no WebhookReady condition")
	}
	return c
}

func TestWebhookSecret_CreatedWithKeysLabelAndOwner(t *testing.T) {
	ctx := context.Background()
	src := webhookTestSource(true)
	tc, cs, r := webhookTestSetup(t, src)

	r.Reconcile(ctx, src)

	s := getWebhookTestSecret(t, cs)
	if n := len(s.Data["token"]); n != 32 {
		t.Errorf("token length = %d, want 32", n)
	}
	if n := len(s.Data["secret"]); n != 64 {
		t.Errorf("secret length = %d, want 64", n)
	}
	if got := s.Labels[v1alpha1.CatalogWebhookUIDLabel]; got != "u1" {
		t.Errorf("owner label = %q, want u1", got)
	}
	if len(s.OwnerReferences) != 1 || s.OwnerReferences[0].UID != "u1" {
		t.Errorf("owner references = %+v, want one reference with UID u1", s.OwnerReferences)
	}
	if c := webhookCondition(t, src); c.Status != metav1.ConditionTrue {
		t.Errorf("WebhookReady status = %q, want True", c.Status)
	}

	stored, err := crdstore.Get[v1alpha1.CatalogSource](ctx, tc.store, "git-src", testOperatorNS)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), string(s.Data["token"])) || strings.Contains(string(raw), string(s.Data["secret"])) {
		t.Error("the stored source holds a webhook credential")
	}
}

func TestWebhookSecret_SecondTickWritesNothing(t *testing.T) {
	ctx := context.Background()
	src := webhookTestSource(true)
	tc, cs, r := webhookTestSetup(t, src)
	r.Reconcile(ctx, src)

	gvr, err := crdstore.GVRFor[v1alpha1.CatalogSource]()
	if err != nil {
		t.Fatal(err)
	}
	patches := len(tc.store.StatusPatches(gvr))
	writes := secretWrites(cs)

	r.Reconcile(ctx, src)

	if n := len(tc.store.StatusPatches(gvr)); n != patches {
		t.Errorf("status patches grew from %d to %d", patches, n)
	}
	if n := secretWrites(cs); n != writes {
		t.Errorf("secret writes grew from %d to %d", writes, n)
	}
}

func TestWebhookSecret_FillsOnlyTheEmptyKey(t *testing.T) {
	ctx := context.Background()
	src := webhookTestSource(true)
	_, cs, r := webhookTestSetup(t, src)
	r.Reconcile(ctx, src)

	cc := &ClientsetClient{clientset: cs}
	if err := cc.PatchSecretData(ctx, webhookTestSecretName, testOperatorNS, map[string][]byte{
		"secret": []byte("chosen"),
		"token":  {},
	}); err != nil {
		t.Fatal(err)
	}

	r.Reconcile(ctx, src)

	s := getWebhookTestSecret(t, cs)
	if string(s.Data["secret"]) != "chosen" {
		t.Error("the tick changed the signing secret that was already set")
	}
	if n := len(s.Data["token"]); n != 32 {
		t.Errorf("new token length = %d, want 32", n)
	}
}

func TestWebhookSecret_RotatesAfterDelete(t *testing.T) {
	ctx := context.Background()
	src := webhookTestSource(true)
	_, cs, r := webhookTestSetup(t, src)
	r.Reconcile(ctx, src)
	first := getWebhookTestSecret(t, cs)

	if err := (&ClientsetClient{clientset: cs}).DeleteSecret(ctx, webhookTestSecretName, testOperatorNS); err != nil {
		t.Fatal(err)
	}
	r.Reconcile(ctx, src)

	second := getWebhookTestSecret(t, cs)
	if string(first.Data["token"]) == string(second.Data["token"]) {
		t.Error("the token did not rotate after the delete")
	}
	if string(first.Data["secret"]) == string(second.Data["secret"]) {
		t.Error("the signing secret did not rotate after the delete")
	}
}

func TestWebhookSecret_ConflictIsNotChanged(t *testing.T) {
	ctx := context.Background()
	src := webhookTestSource(true)
	_, cs, r := webhookTestSetup(t, src)
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: webhookTestSecretName, Namespace: testOperatorNS},
		Data:       map[string][]byte{"token": []byte("foreign-token"), "secret": []byte("foreign-secret")},
	}
	if _, err := cs.CoreV1().Secrets(testOperatorNS).Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	r.Reconcile(ctx, src)
	if c := webhookCondition(t, src); c.Status != metav1.ConditionFalse || c.Reason != webhookReasonConflict {
		t.Errorf("condition = %s/%s, want False/%s", c.Status, c.Reason, webhookReasonConflict)
	}
	if got := getWebhookTestSecret(t, cs); string(got.Data["token"]) != "foreign-token" {
		t.Error("the turn-on changed a foreign Secret")
	}

	src.Spec.Webhook.Enabled = false
	r.Reconcile(ctx, src)
	got := getWebhookTestSecret(t, cs)
	if string(got.Data["token"]) != "foreign-token" || string(got.Data["secret"]) != "foreign-secret" {
		t.Error("the turn-off changed a foreign Secret")
	}
}

func TestWebhookSecret_TurnOffDeletes(t *testing.T) {
	ctx := context.Background()
	src := webhookTestSource(true)
	_, cs, r := webhookTestSetup(t, src)
	r.Reconcile(ctx, src)

	src.Spec.Webhook.Enabled = false
	r.Reconcile(ctx, src)

	if _, err := cs.CoreV1().Secrets(testOperatorNS).Get(ctx, webhookTestSecretName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("secret after turn-off: err = %v, want NotFound", err)
	}
	if c := webhookCondition(t, src); c.Status != metav1.ConditionFalse || c.Reason != webhookReasonDisabled {
		t.Errorf("condition = %s/%s, want False/%s", c.Status, c.Reason, webhookReasonDisabled)
	}

	actions := len(cs.Actions())
	r.Reconcile(ctx, src)
	if n := len(cs.Actions()); n != actions {
		t.Errorf("a tick after turn-off made %d client actions, want 0", n-actions)
	}
}

func TestWebhookSecret_OffByDefault(t *testing.T) {
	ctx := context.Background()
	src := webhookTestSource(false)
	_, cs, r := webhookTestSetup(t, src)

	r.Reconcile(ctx, src)

	if n := len(cs.Actions()); n != 0 {
		t.Errorf("client actions = %d, want 0", n)
	}
	if c := findTemplateCatalogCondition(src.Status.Conditions, webhookReadyCondition); c != nil {
		t.Errorf("condition = %+v, want none", c)
	}
}

func TestWebhookSecret_ForbiddenKeepsThePoll(t *testing.T) {
	ctx := context.Background()
	last := metav1.NewTime(time.Now().Add(-time.Hour))
	src := &v1alpha1.CatalogSource{
		ObjectMeta: metav1.ObjectMeta{Name: "git-src", Namespace: testOperatorNS, UID: types.UID("u1")},
		Spec: v1alpha1.CatalogSourceSpec{
			OCIRef:  "localhost:9999/none:v1",
			Webhook: &v1alpha1.CatalogSourceWebhookSpec{Enabled: true},
		},
		Status: v1alpha1.CatalogSourceStatus{
			Phase:            v1alpha1.CatalogSyncReady,
			ObservedRevision: "r",
			LastSyncTime:     &last,
		},
	}
	_, cs, r := webhookTestSetup(t, src)
	cs.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, webhookTestSecretName, errors.New("denied"))
	})

	r.Reconcile(ctx, src)

	if c := webhookCondition(t, src); c.Status != metav1.ConditionFalse || c.Reason != webhookReasonWriteFailed {
		t.Errorf("condition = %s/%s, want False/%s", c.Status, c.Reason, webhookReasonWriteFailed)
	}
	if src.Status.LastSyncTrigger != v1alpha1.CatalogSyncTriggerPoll {
		t.Errorf("lastSyncTrigger = %q, want poll: a webhook failure must not stop the sync", src.Status.LastSyncTrigger)
	}
}
