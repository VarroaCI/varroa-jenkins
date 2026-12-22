// Package cache keeps the AgentTask and Tenant objects of the core cluster in
// memory, from dynamic informers. The BFF and the agent runner read it for each
// decision, so a decision never waits on the API server.
package cache

import (
	"context"
	"fmt"
	"log/slog"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/agenttask/accept"
)

var (
	gvrAgentTasks = v1alpha1.SchemeGroupVersion.WithResource("agenttasks")
	gvrTenants    = v1alpha1.SchemeGroupVersion.WithResource("tenants")
)

// Cache holds the two informers. Its methods are safe for concurrent use.
type Cache struct {
	maxPerTenant int
	logger       *slog.Logger
	factory      dynamicinformer.DynamicSharedInformerFactory
	tasks        cache.SharedIndexInformer
	tenants      cache.SharedIndexInformer
	changed      chan struct{}
}

// New returns a cache over dyn. maxPerTenant is the limit of accepted tasks of
// one Tenant. The informers start with Run.
func New(dyn dynamic.Interface, maxPerTenant int, logger *slog.Logger) *Cache {
	if logger == nil {
		logger = slog.Default()
	}
	factory := dynamicinformer.NewDynamicSharedInformerFactory(dyn, 0)
	c := &Cache{
		maxPerTenant: maxPerTenant,
		logger:       logger,
		factory:      factory,
		tasks:        factory.ForResource(gvrAgentTasks).Informer(),
		tenants:      factory.ForResource(gvrTenants).Informer(),
		changed:      make(chan struct{}, 1),
	}
	for _, inf := range []cache.SharedIndexInformer{c.tasks, c.tenants} {
		_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    func(any) { c.notify() },
			UpdateFunc: func(any, any) { c.notify() },
			DeleteFunc: func(any) { c.notify() },
		})
	}
	return c
}

// Run starts the informers and blocks until ctx ends. Call it once.
func (c *Cache) Run(ctx context.Context) {
	c.factory.Start(ctx.Done())
	<-ctx.Done()
	c.factory.Shutdown()
}

// Synced reports whether each informer has listed its resource once. Before
// that, a Tenant that exists can be absent from Snapshot, and its tasks then
// read TenantDeleted.
func (c *Cache) Synced() bool { return c.tasks.HasSynced() && c.tenants.HasSynced() }

// Changed carries a signal after a cached object changes. The channel holds one
// signal, so several changes can give one signal. Only one reader may use it.
func (c *Cache) Changed() <-chan struct{} { return c.changed }

func (c *Cache) notify() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// Snapshot returns the input of the acceptance rule for the present objects. The
// objects are copies. An object that fails to decode is logged and left out.
func (c *Cache) Snapshot() accept.Input {
	return accept.Input{
		Tenants:      decodeAll[v1alpha1.Tenant](c.tenants, c.logger),
		Tasks:        decodeAll[v1alpha1.AgentTask](c.tasks, c.logger),
		MaxPerTenant: c.maxPerTenant,
	}
}

// decodeAll converts each object of an informer store into a typed object.
func decodeAll[T any](inf cache.SharedIndexInformer, logger *slog.Logger) []T {
	list := inf.GetStore().List()
	out := make([]T, 0, len(list))
	for _, raw := range list {
		var obj T
		if err := decode(raw, &obj); err != nil {
			logger.Warn("agent task cache: decode", "error", err.Error())
			continue
		}
		out = append(out, obj)
	}
	return out
}

func decode(raw, out any) error {
	u, ok := raw.(*unstructured.Unstructured)
	if !ok {
		return fmt.Errorf("cached object is %T, not unstructured", raw)
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), out)
}
