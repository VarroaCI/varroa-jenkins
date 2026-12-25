package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
	"github.com/varroaci/varroa-jenkins/internal/secrets/identity"
)

const testIdentityIssuer = "https://varroa.example.test/api/v1/identity"

// keyFixture is an engine fixture of the core cluster.
type keyFixture struct {
	*engineFixture
	client *fake.Clientset
	logs   bytes.Buffer
}

func newKeyFixture(t *testing.T) *keyFixture {
	t.Helper()
	f := &keyFixture{engineFixture: newEngineFixture(t, engineSpec(testEngineAddress), engineServiceObject(nil)), client: fake.NewSimpleClientset()}
	f.Keys = &IdentityKeyReconciler{Client: f.client, Namespace: testNamespace, Now: f.Now}
	f.Issuer = testIdentityIssuer
	f.Logger = slog.New(slog.NewTextHandler(&f.logs, nil))
	return f
}

func (f *keyFixture) secret(t *testing.T) *corev1.Secret {
	t.Helper()
	s, err := f.client.CoreV1().Secrets(testNamespace).Get(t.Context(), identityKeySecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *keyFixture) annotate(t *testing.T, name, value string) {
	t.Helper()
	if _, err := crdstore.Mutate(t.Context(), f.store, name, "", func(o *v1alpha1.SecretsEngine) (bool, error) {
		metav1.SetMetaDataAnnotation(&o.ObjectMeta, v1alpha1.AnnotationRotateIdentityKey, value)
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func wantIdentityReady(t *testing.T, obj *v1alpha1.SecretsEngine, status metav1.ConditionStatus, reason, text string) {
	t.Helper()
	c := meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.SecretsEngineCondIdentityReady)
	if c == nil {
		t.Fatal("no IdentityReady condition")
	}
	if c.Status != status || c.Reason != reason || !strings.Contains(c.Message, text) {
		t.Errorf("IdentityReady is %s/%s %q, want %s/%s with %q", c.Status, c.Reason, c.Message, status, reason, text)
	}
}

// kids returns the ids of the keys in the status, in the order current, next,
// previous.
func kids(t *testing.T, obj *v1alpha1.SecretsEngine) []string {
	t.Helper()
	if obj.Status.Identity == nil {
		t.Fatal("the status has no identity block")
	}
	out := make([]string, 0, len(obj.Status.Identity.Keys))
	for i, k := range obj.Status.Identity.Keys {
		if want := []string{"current", "next", "previous"}[i]; k.State != want {
			t.Errorf("key %d has the state %s, want %s", i, k.State, want)
		}
		out = append(out, k.KID)
	}
	return out
}

func TestStatusShowsPublicKeys(t *testing.T) {
	f := newKeyFixture(t)
	obj := f.tick(t)
	wantIdentityReady(t, obj, metav1.ConditionTrue, v1alpha1.SecretsEngineReasonKeysPublished, "public keys")
	wantReady(t, obj, metav1.ConditionTrue, v1alpha1.SecretsEngineReasonReachable, "")
	if got := kids(t, obj); len(got) != 2 || obj.Status.Identity.Issuer != testIdentityIssuer {
		t.Fatalf("identity %+v, want the issuer and two keys", obj.Status.Identity)
	}
	f.annotate(t, "main", "one")
	obj = f.tick(t)
	if got := kids(t, obj); len(got) != 3 || !obj.Status.Identity.Keys[0].Since.Equal(&metav1.Time{Time: f.now}) {
		t.Fatalf("identity %+v after a rotation, want three keys with their time", obj.Status.Identity)
	}

	// Neither the status nor the log holds a private key.
	body, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	output := string(body) + f.logs.String()
	secret := f.secret(t)
	for _, name := range []string{identity.FileCurrent, identity.FileNext} {
		line := strings.Split(string(secret.Data[name]), "\n")[5]
		if len(line) != 64 {
			t.Fatalf("line of %s has %d characters", name, len(line))
		}
		if strings.Contains(output, line) {
			t.Errorf("the output holds the private key %s", name)
		}
	}
	if strings.Contains(output, "PRIVATE") {
		t.Error("the output holds the text of a private key")
	}
}

func TestIdentityWritesOnlyChanges(t *testing.T) {
	f := newKeyFixture(t)
	f.tick(t)
	gvr, err := crdstore.GVRFor[v1alpha1.SecretsEngine]()
	if err != nil {
		t.Fatal(err)
	}
	f.client.ClearActions()
	patches, version := len(f.store.StatusPatches(gvr)), f.object(t).ResourceVersion
	f.engine.onCheck = func() {
		if got := f.object(t).ResourceVersion; got != version {
			t.Error("a pass with no change writes the identity block")
		}
	}
	f.tick(t)
	if n := len(f.store.StatusPatches(gvr)) - patches; n != 1 {
		t.Errorf("%d status patches, want only the time of the check", n)
	}
	for _, a := range f.client.Actions() {
		if a.GetVerb() != "get" {
			t.Errorf("a pass with no change does %s on %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}

func TestRotationRequests(t *testing.T) {
	f := newKeyFixture(t)
	first := kids(t, f.tick(t))

	// New keys need no wait. Each value starts one rotation.
	f.annotate(t, "main", "one")
	second := kids(t, f.tick(t))
	if len(second) != 3 || second[0] != first[1] || second[2] != first[0] || second[1] == first[0] {
		t.Fatalf("keys %v after %v", second, first)
	}
	rotated := f.now
	if again := kids(t, f.tick(t)); again[0] != second[0] {
		t.Error("one value started two rotations")
	}

	// A value in the ten minutes after a rotation waits.
	f.annotate(t, "main", "two")
	for f.now.Add(30 * time.Second).Before(rotated.Add(10 * time.Minute)) {
		if got := kids(t, f.tick(t)); got[0] != second[0] || got[1] != second[1] {
			t.Fatalf("a rotation starts %v after another one", f.now.Sub(rotated))
		}
	}
	third := kids(t, f.tick(t))
	rotated = f.now
	if third[0] != second[1] || third[2] != second[0] {
		t.Errorf("keys %v after %v, want the waiting rotation", third, second)
	}

	// The wait does not need the previous key.
	s := f.secret(t)
	delete(s.Data, identity.FilePrevious)
	if _, err := f.client.CoreV1().Secrets(testNamespace).Update(t.Context(), s, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.annotate(t, "main", "three")
	if got := kids(t, f.tick(t)); got[0] != third[0] {
		t.Errorf("a rotation starts %v after another one, with no previous key", f.now.Sub(rotated))
	}

	// The annotation goes away with no rotation.
	f.now = f.now.Add(time.Hour)
	f.annotate(t, "main", "")
	if got := kids(t, f.tick(t)); got[0] != third[0] {
		t.Error("an empty value starts a rotation")
	}
}

// TestRotationWithTwoObjects proves that the values of two objects do not take
// turns, because each turn would be a rotation.
func TestRotationWithTwoObjects(t *testing.T) {
	f := newKeyFixture(t)
	crdstore.MustSeed(f.store, &v1alpha1.SecretsEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "second", UID: "uid-2", Generation: 1, CreationTimestamp: metav1.NewTime(f.now.Add(time.Hour))},
		Spec:       engineSpec(testEngineAddress),
	})
	f.annotate(t, "main", "one")
	f.annotate(t, "second", "two")
	first := kids(t, f.tick(t))
	f.now = f.now.Add(time.Hour)
	if got := kids(t, f.tick(t)); got[0] != first[0] {
		t.Error("the value of the younger object starts a rotation")
	}
	second, err := crdstore.Get[v1alpha1.SecretsEngine](t.Context(), f.store, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := kids(t, second); got[0] != first[0] {
		t.Errorf("the second object shows %v, want %v", got, first)
	}
}

func TestBrokenKeySecret(t *testing.T) {
	f := newKeyFixture(t)
	first := kids(t, f.tick(t))
	good := f.secret(t)
	broken := good.DeepCopy()
	broken.Data = maps.Clone(good.Data)
	broken.Data[identity.FileCurrent] = []byte("hidden-text")
	write := func(s *corev1.Secret) {
		t.Helper()
		if _, err := f.client.CoreV1().Secrets(testNamespace).Update(t.Context(), s, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	write(broken)
	f.annotate(t, "main", "one")
	obj := f.tick(t)
	wantIdentityReady(t, obj, metav1.ConditionFalse, v1alpha1.SecretsEngineReasonKeySecretInvalid, "varroa-identity-keys is not usable: current.pem holds no RSA private key")
	if strings.Contains(fmt.Sprintf("%+v", obj)+f.logs.String(), "hidden-text") {
		t.Error("the status or the log holds the text of the Secret")
	}
	if got := kids(t, obj); got[0] != first[0] || len(got) != 2 {
		t.Errorf("the status shows %v, want the last good keys %v", got, first)
	}
	if string(f.secret(t).Data[identity.FileCurrent]) != "hidden-text" {
		t.Error("the operator replaced a Secret that it cannot use")
	}
	write(good)
	obj = f.tick(t)
	wantIdentityReady(t, obj, metav1.ConditionTrue, v1alpha1.SecretsEngineReasonKeysPublished, "")
	if got := kids(t, obj); got[0] != first[1] {
		t.Error("the waiting rotation does not start after the repair")
	}
}

func TestIssuerInvalid(t *testing.T) {
	f := newKeyFixture(t)
	first := kids(t, f.tick(t))
	for issuer, text := range map[string]string{
		testIdentityIssuer + "/":      "ends with a slash",
		"https://varroa.example.test": "does not end with /api/v1/identity",
	} {
		f.Issuer = issuer
		obj := f.tick(t)
		wantIdentityReady(t, obj, metav1.ConditionFalse, v1alpha1.SecretsEngineReasonIssuerInvalid, text)
		if got := kids(t, obj); obj.Status.Identity.Issuer != "" || got[0] != first[0] {
			t.Errorf("identity %+v, want the keys and no issuer", obj.Status.Identity)
		}
	}
}

// TestFailedCallKeepsStatus proves that a failed call of the API server is no
// statement about the keys, and that the check of the engine still runs.
func TestFailedCallKeepsStatus(t *testing.T) {
	for _, verb := range []string{"get", "update"} {
		f := newKeyFixture(t)
		first := kids(t, f.tick(t))
		f.annotate(t, "main", "one")
		f.client.PrependReactor(verb, "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("the API server is away")
		})
		checks := f.engine.checks
		if err := f.Tick(t.Context()); err == nil {
			t.Errorf("a failed %s gives no error", verb)
		}
		obj := f.object(t)
		wantIdentityReady(t, obj, metav1.ConditionTrue, v1alpha1.SecretsEngineReasonKeysPublished, "")
		if got := kids(t, obj); got[0] != first[0] || f.engine.checks != checks+1 {
			t.Errorf("a failed %s changes the keys or stops the check", verb)
		}
	}
}

func TestTurnOffKeepsKeys(t *testing.T) {
	f := newKeyFixture(t)
	f.annotate(t, "main", "one")
	first := kids(t, f.tick(t))

	// A turn-off removes the object and the policy.
	if err := crdstore.Delete[v1alpha1.SecretsEngine](t.Context(), f.store, "main", ""); err != nil {
		t.Fatal(err)
	}
	if err := DeleteEnginePolicy(t.Context(), f.network, testNamespace); err != nil {
		t.Fatal(err)
	}
	f.secret(t)

	// The new object of the next turn-on has the same keys.
	f.now = f.now.Add(24 * time.Hour)
	crdstore.MustSeed(f.store, &v1alpha1.SecretsEngine{
		ObjectMeta: metav1.ObjectMeta{Name: "main", UID: "uid-9", Generation: 1},
		Spec:       engineSpec(testEngineAddress),
	})
	if got := kids(t, f.tick(t)); got[0] != first[0] || got[1] != first[1] {
		t.Errorf("keys %v after the second turn-on, want %v", got, first)
	}
}

func TestMemberMakesNoKey(t *testing.T) {
	f := newKeyFixture(t)
	f.Keys = nil
	obj := f.tick(t)
	if obj.Status.Identity != nil || meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.SecretsEngineCondIdentityReady) != nil {
		t.Errorf("status %+v, want no identity on a member", obj.Status)
	}
	if n := len(f.client.Actions()); n != 0 {
		t.Errorf("%d calls for the key Secret on a member", n)
	}
}
