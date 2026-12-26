package main

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// managerScheme returns the scheme of the manager. It must hold each kind that
// a controller watches.
func managerScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	return scheme
}

// managerReadTimeout bounds one read of the manager client. The first cached
// read of a kind starts an informer and waits for its sync. Without a bound, a
// kind that the operator may not list and watch holds the reconciler forever.
const managerReadTimeout = 30 * time.Second

// withManagerClient sets the client that mgr.GetClient returns. Its reads use
// the informer cache, except for the kinds in DisableFor.
func withManagerClient(o manager.Options) manager.Options {
	o.Client = crclient.Options{Cache: &crclient.CacheOptions{
		// A cached ConfigMap read needs a watch on every namespace. In
		// managedNamespaces mode the operator holds no such right.
		DisableFor: []crclient.Object{&corev1.ConfigMap{}},
	}}
	o.NewClient = func(cfg *rest.Config, opts crclient.Options) (crclient.Client, error) {
		c, err := crclient.New(cfg, opts)
		if err != nil {
			return nil, err
		}
		return boundedReads{Client: c, timeout: managerReadTimeout}, nil
	}
	return o
}

// boundedReads ends each Get and List after timeout.
type boundedReads struct {
	crclient.Client
	timeout time.Duration
}

func (b boundedReads) Get(ctx context.Context, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.Client.Get(ctx, key, obj, opts...)
}

func (b boundedReads) List(ctx context.Context, list crclient.ObjectList, opts ...crclient.ListOption) error {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.Client.List(ctx, list, opts...)
}
