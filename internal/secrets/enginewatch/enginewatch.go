// Package enginewatch follows the SecretsEngine objects for a process that has no
// other cache of them. The BFF and varroa-agent use it.
package enginewatch

import (
	"context"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// Engines is a cache of the SecretsEngine objects.
type Engines struct {
	lister cache.GenericLister
	synced cache.InformerSynced
}

// Start follows the SecretsEngine objects until ctx ends. It does not wait for the
// first list.
func Start(ctx context.Context, dyn dynamic.Interface) *Engines {
	factory := dynamicinformer.NewDynamicSharedInformerFactory(dyn, 0)
	informer := factory.ForResource(v1alpha1.SchemeGroupVersion.WithResource("secretsengines"))
	e := &Engines{lister: informer.Lister(), synced: informer.Informer().HasSynced}
	factory.Start(ctx.Done())
	return e
}

// Current returns the objects, and false while the cache does not hold the first list.
func (e *Engines) Current() ([]*v1alpha1.SecretsEngine, bool) { return e.List(), e.synced() }

// List returns the objects of the cache. It makes no call, because the two identity
// routes of the BFF serve callers with no session.
func (e *Engines) List() []*v1alpha1.SecretsEngine {
	objects, err := e.lister.List(labels.Everything())
	if err != nil {
		return nil
	}
	engines := make([]*v1alpha1.SecretsEngine, 0, len(objects))
	for _, object := range objects {
		u, ok := object.(runtime.Unstructured)
		if !ok {
			continue
		}
		engine := &v1alpha1.SecretsEngine{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), engine); err == nil {
			engines = append(engines, engine)
		}
	}
	return engines
}
