package api

import (
	"context"
	"fmt"
	"sync"

	"github.com/varroaci/varroa-jenkins/internal/rbac"
)

// ControllerTarget returns the check target of the controller
// cluster/namespace/name. cluster must be a name that ResolveCluster
// returned. A controller of the local cluster reads its labels from the BFF
// informer. A controller of a member cluster reads them through Brood.Get.
// That read runs only when a controllerSelector binding needs the labels,
// and at most once for the target. A failed read makes each selector
// binding miss, so the check fails closed.
func (d *Dependencies) ControllerTarget(ctx context.Context, cluster, namespace, name string) rbac.ControllerTarget {
	if d.Brood != nil && cluster == d.Brood.LocalCluster() {
		if d.Authorizer == nil {
			return rbac.ControllerTarget{Namespace: namespace, Name: name}
		}
		return d.Authorizer.LocalTarget(namespace, name)
	}
	return rbac.ControllerTarget{
		Namespace: namespace,
		Name:      name,
		Labels: sync.OnceValues(func() (map[string]string, error) {
			if d.Brood == nil {
				return nil, ErrBroodNotConfigured
			}
			cr, err := d.Brood.Get(ctx, cluster, namespace, name)
			if err != nil {
				return nil, err
			}
			// A reply that names another controller, or no controller,
			// carries labels that do not belong to this target. Refuse it,
			// so an empty label set never matches a selector such as notIn.
			if cr == nil || cr.Namespace != namespace || cr.Name != name {
				return nil, fmt.Errorf("get controller %s/%s/%s: reply names another controller or none", cluster, namespace, name)
			}
			return cr.Labels, nil
		}),
	}
}

// ActivityLocalCluster names the cluster whose activity events the BFF
// informer can check. It is empty without a brood. Use it only as the
// localCluster argument of Authorizer.CanReadActivityEvent.
func (d *Dependencies) ActivityLocalCluster() string {
	if d.Brood == nil {
		return ""
	}
	return d.Brood.LocalCluster()
}
