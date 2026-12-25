package main

import (
	"context"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// watchSecretsEngines follows the SecretsEngine objects until ctx ends, and
// returns a read of the cache. The read makes no call, because the two identity
// routes serve callers with no session. It does not wait for the first list: the
// routes answer 503 until then.
func watchSecretsEngines(ctx context.Context, dyn dynamic.Interface) func() []*v1alpha1.SecretsEngine {
	factory := dynamicinformer.NewDynamicSharedInformerFactory(dyn, 0)
	lister := factory.ForResource(v1alpha1.SchemeGroupVersion.WithResource("secretsengines")).Lister()
	factory.Start(ctx.Done())
	return func() []*v1alpha1.SecretsEngine {
		objects, err := lister.List(labels.Everything())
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
}
