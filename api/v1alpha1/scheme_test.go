package v1alpha1_test

import (
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// TestSchemeHoldsEachCRDKind compares addKnownTypes with the CRDs of the chart.
// A manager cannot watch a kind that the scheme does not hold.
func TestSchemeHoldsEachCRDKind(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(crdDir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no CRD manifests under %s", crdDir)
	}
	for _, file := range files {
		crd := loadCRD(t, file)
		gv := schema.GroupVersion{Group: crd.Spec.Group, Version: crd.Spec.Versions[0].Name}
		for _, kind := range []string{crd.Spec.Names.Kind, crd.Spec.Names.ListKind} {
			if !scheme.Recognizes(gv.WithKind(kind)) {
				t.Errorf("addKnownTypes does not register %s", kind)
			}
		}
	}
}
