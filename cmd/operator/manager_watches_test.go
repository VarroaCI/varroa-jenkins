package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/metric/noop"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	crcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/controller"
	"github.com/varroaci/varroa-jenkins/internal/crdstore"
)

// syncedCache answers a synced informer for each kind of its scheme. The
// watches of a controller start at the same time, so it needs a lock.
type syncedCache struct {
	informertest.FakeInformers
	mu sync.Mutex
}

func (c *syncedCache) GetInformer(ctx context.Context, obj crclient.Object, opts ...crcache.InformerGetOption) (crcache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformer(ctx, obj, opts...)
}

// controllerList keeps the controllers that a setup adds to the manager.
type controllerList struct {
	manager.Manager
	added []manager.Runnable
}

func (l *controllerList) Add(r manager.Runnable) error {
	l.added = append(l.added, r)
	return nil
}

// TestManagerWatchesStart starts each watch of the operator with its features
// on. A watch of a kind that the scheme of the manager does not hold never gets
// an informer, and the manager exits after the cache wait.
func TestManagerWatchesStart(t *testing.T) {
	scheme := managerScheme()
	informers := &syncedCache{FakeInformers: informertest.FakeInformers{Scheme: scheme}}
	mgr, err := manager.New(&rest.Config{Host: "http://127.0.0.1:1"}, withManagerClient(manager.Options{
		Scheme:   scheme,
		Metrics:  metricsserver.Options{BindAddress: "0"},
		NewCache: func(*rest.Config, crcache.Options) (crcache.Cache, error) { return informers, nil },
		MapperProvider: func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
			// An Owns watch maps the kind of its owner.
			mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{v1alpha1.SchemeGroupVersion})
			mapper.Add(v1alpha1.SchemeGroupVersion.WithKind("BroodSchedule"), meta.RESTScopeNamespace)
			return mapper, nil
		},
		// Warmup starts the watches of a controller and no worker. The time limit
		// passes only when a watch does not start.
		Controller: config.Controller{
			EnableWarmup: ptr.To(true), CacheSyncTimeout: 5 * time.Second, SkipNameValidation: ptr.To(true),
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	controllers := &controllerList{Manager: mgr}

	logger := slog.New(slog.DiscardHandler)
	store := crdstore.NewFake()
	reconciler := controller.NewReconciler(noop.NewMeterProvider(), nil, nil, store, nil, nil, nil, nil)
	secretsEngineCells(true, reconciler, store, &policyDeletes{}, nil, logger)
	for name, setup := range map[string]func(manager.Manager) error{
		"controller":     reconciler.SetupWithManager,
		"broodoperation": controller.NewBroodOperationReconciler(mgr.GetClient(), scheme, "varroa-system", nil, store, nil, nil, nil, logger).SetupWithManager,
		"broodschedule":  controller.NewBroodScheduleReconciler(mgr.GetClient(), mgr.GetAPIReader(), scheme, "varroa-system", nil, logger).SetupWithManager,
	} {
		if err := setup(controllers); err != nil {
			t.Fatalf("set up %s: %v", name, err)
		}
	}
	if len(controllers.added) != 3 {
		t.Fatalf("%d controllers, want 3", len(controllers.added))
	}
	for _, c := range controllers.added {
		w, ok := c.(interface{ Warmup(context.Context) error })
		if !ok {
			t.Fatalf("%T has no Warmup", c)
		}
		if err := w.Warmup(t.Context()); err != nil {
			t.Error(err)
		}
	}
	// The feature is on only when its kind has an informer.
	if gvk := v1alpha1.SchemeGroupVersion.WithKind("SecretsEngine"); informers.InformersByGVK[gvk] == nil {
		t.Error("no watch of SecretsEngine")
	}
}
