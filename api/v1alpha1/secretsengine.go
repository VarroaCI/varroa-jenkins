package v1alpha1

import (
	"cmp"
	"slices"
)

// OldestSecretsEngine answers the object that counts when a cluster has more than
// one: the oldest, and the first by name for one time. It answers nil for an empty
// list. Each reader of one engine calls it, so all parts of Varroa take the same
// object.
func OldestSecretsEngine(engines []*SecretsEngine) *SecretsEngine {
	if len(engines) == 0 {
		return nil
	}
	return slices.MinFunc(engines, func(a, b *SecretsEngine) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})
}
