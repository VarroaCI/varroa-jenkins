package bundle

import (
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// TestItemFieldsRevision pins which fields of a catalog item change its
// revision: those that Compose reads, and no other one.
func TestItemFieldsRevision(t *testing.T) {
	invalid := func(it *v1alpha1.CatalogItem) { it.Status.Valid, it.Status.Message = false, "wrong" }
	template := func(it *v1alpha1.CatalogItem) { it.Spec.Type = v1alpha1.CatalogItemPipelineTemplate }
	for name, tt := range map[string]struct {
		base   func(*v1alpha1.CatalogItem)
		change func(*v1alpha1.CatalogItem)
		want   bool
	}{
		"default":         {change: func(it *v1alpha1.CatalogItem) { it.Spec.Variables[0].Default = "blue" }, want: true},
		"no default":      {change: func(it *v1alpha1.CatalogItem) { it.Spec.Variables[0].Default = "" }, want: true},
		"variable name":   {change: func(it *v1alpha1.CatalogItem) { it.Spec.Variables[0].Name = "colour" }, want: true},
		"type":            {change: func(it *v1alpha1.CatalogItem) { it.Spec.Type = v1alpha1.CatalogItemRBAC }, want: true},
		"valid":           {change: invalid, want: true},
		"invalid message": {base: invalid, change: func(it *v1alpha1.CatalogItem) { it.Status.Message = "other" }, want: true},

		"first default of a name wins": {change: func(it *v1alpha1.CatalogItem) {
			it.Spec.Variables = append(it.Spec.Variables, v1alpha1.CatalogVariable{Name: "color", Default: "blue"})
		}},
		"variable with no default": {change: func(it *v1alpha1.CatalogItem) {
			it.Spec.Variables = append(it.Spec.Variables, v1alpha1.CatalogVariable{Name: "org", Required: true})
		}},
		"variable order": {change: func(it *v1alpha1.CatalogItem) {
			v := it.Spec.Variables
			v[0], v[1] = v[1], v[0]
		}},
		"variable attributes": {change: func(it *v1alpha1.CatalogItem) {
			v := &it.Spec.Variables[0]
			v.Description, v.Required, v.Type, v.AllowedValues = "d", true, "string", []string{"red"}
		}},
		"item metadata": {change: func(it *v1alpha1.CatalogItem) {
			it.Spec.DisplayName, it.Spec.Description, it.Spec.Version = "n", "d", "2"
			it.Spec.Tags, it.Spec.Requires, it.Spec.SourceRef, it.Spec.Path = []string{"t"}, []string{"r"}, "s", "p"
		}},
		"content and source revision": {change: func(it *v1alpha1.CatalogItem) {
			it.Status.Content, it.Status.ContentHash, it.Status.ObservedRevision = "a: 2\n", "h2", "rev2"
		}},
		"warning of a valid item":       {change: func(it *v1alpha1.CatalogItem) { it.Status.Message = "a warning" }},
		"default of a template":         {base: template, change: func(it *v1alpha1.CatalogItem) { it.Spec.Variables[0].Default = "blue" }},
		"default of an invalid item":    {base: invalid, change: func(it *v1alpha1.CatalogItem) { it.Spec.Variables[0].Default = "blue" }},
		"no change of the same content": {change: func(*v1alpha1.CatalogItem) {}},
	} {
		t.Run(name, func(t *testing.T) {
			item := &v1alpha1.CatalogItem{
				Spec: v1alpha1.CatalogItemSpec{Type: v1alpha1.CatalogItemJCasC, Variables: []v1alpha1.CatalogVariable{
					{Name: "color", Default: "red"}, {Name: "zone", Default: "UTC"},
				}},
				Status: v1alpha1.CatalogItemStatus{Content: "a: 1\n", ContentHash: "h1", Valid: true},
			}
			if tt.base != nil {
				tt.base(item)
			}
			before := ItemFieldsRevision(item)
			tt.change(item)
			if got := ItemFieldsRevision(item) != before; got != tt.want {
				t.Errorf("revision changed = %v, want %v", got, tt.want)
			}
		})
	}
}
