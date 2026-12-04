package rbac

import (
	"fmt"
	"sync"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// ControllerTarget is the controller of one capability check. Labels
// returns the labels of that controller on its own cluster. The resolver
// calls Labels only for a binding with a controllerSelector. A nil Labels,
// or an error from it, makes each selector binding miss.
type ControllerTarget struct {
	Namespace string
	Name      string
	Labels    func() (map[string]string, error)
}

// ObjectTarget returns the target of a controller object that the caller
// holds. The selector reads the labels of that object. cr must not be nil.
func ObjectTarget(cr *v1alpha1.Controller) ControllerTarget {
	labels := cr.Labels
	return ControllerTarget{
		Namespace: cr.Namespace,
		Name:      cr.Name,
		Labels:    func() (map[string]string, error) { return labels, nil },
	}
}

// NamespaceTarget returns the target of a namespace-level check. It names
// no controller, so a selector binding never matches it.
func NamespaceTarget(namespace string) ControllerTarget {
	return ControllerTarget{Namespace: namespace}
}

// LocalControllerTarget returns the target of a controller of the
// resolver's own cluster. Its labels come from the controller informer.
// A controller of another cluster must not use it.
func (r *Resolver) LocalControllerTarget(namespace, name string) ControllerTarget {
	return ControllerTarget{
		Namespace: namespace,
		Name:      name,
		Labels: func() (map[string]string, error) {
			obj, err := r.controllerLister.ByNamespace(namespace).Get(name)
			if err != nil {
				return nil, fmt.Errorf("get controller %s/%s: %w", namespace, name, err)
			}
			ctrl, ok := obj.(*v1alpha1.Controller)
			if !ok {
				return nil, fmt.Errorf("controller %s/%s: unexpected type %T", namespace, name, obj)
			}
			return ctrl.Labels, nil
		},
	}
}

// onceLabels calls labelsOf at most once. A nil labelsOf stays nil.
func onceLabels(labelsOf func() (map[string]string, error)) func() (map[string]string, error) {
	if labelsOf == nil {
		return nil
	}
	return sync.OnceValues(labelsOf)
}
