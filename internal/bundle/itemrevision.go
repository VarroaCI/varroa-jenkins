package bundle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// ItemFieldsRevision returns a hash of each CatalogItem field that Compose
// reads and that status.contentHash does not cover. A new field that Compose
// reads must go in here, or its change composes no bundle.
//
// The message counts only for an invalid item, because Compose reads it only
// then. A description, a display name, a tag, a version, a requirement, and
// each other attribute of a variable do not reach the composed content.
func ItemFieldsRevision(item *v1alpha1.CatalogItem) string {
	fields := struct {
		Type     v1alpha1.CatalogItemType
		Valid    bool
		Message  string
		Defaults map[string]string
	}{Type: item.Spec.Type, Valid: item.Status.Valid}
	switch {
	case !item.Status.Valid:
		fields.Message = item.Status.Message
	case item.Spec.Type != v1alpha1.CatalogItemPipelineTemplate && item.Spec.Type != v1alpha1.CatalogItemGroovy:
		fields.Defaults = itemDefaults(item)
	}
	// A struct of strings, a bool, and a string map always encodes, and a map
	// encodes with sorted keys.
	data, _ := json.Marshal(fields)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// itemDefaults returns the variable defaults that an item gives to a bundle.
// The first default of a name wins, and an empty default gives no value.
func itemDefaults(item *v1alpha1.CatalogItem) map[string]string {
	defaults := make(map[string]string)
	for _, v := range item.Spec.Variables {
		if _, exists := defaults[v.Name]; v.Default != "" && !exists {
			defaults[v.Name] = v.Default
		}
	}
	return defaults
}
