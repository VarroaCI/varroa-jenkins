package agenttasks

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// TestSameTenant checks each answer, and that a read error is no refusal.
func TestSameTenant(t *testing.T) {
	t.Parallel()

	store := crdstore.NewFake()
	crdstore.MustSeed(store,
		&v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "payments", UID: "uid-1"}},
		&v1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "no-uid"}},
	)
	for _, tc := range []struct {
		name string
		uid  types.UID
		want bool
	}{
		{"payments", "uid-1", true},
		{"payments", "uid-0", false},
		{"payments", "", false},
		{"no-uid", "", false},
		{"gone", "uid-1", false},
	} {
		if got, err := SameTenant(context.Background(), store, tc.name, tc.uid); err != nil || got != tc.want {
			t.Errorf("SameTenant(%s, %q) = %v, %v; want %v", tc.name, tc.uid, got, err, tc.want)
		}
	}

	gvr, err := crdstore.GVRFor[v1alpha1.Tenant]()
	if err != nil {
		t.Fatal(err)
	}
	down := errors.New("down")
	store.FailNext("get", gvr, down)
	if got, err := SameTenant(context.Background(), store, "payments", "uid-1"); got || !errors.Is(err, down) {
		t.Errorf("SameTenant with a failed read = %v, %v; want the error", got, err)
	}
}
