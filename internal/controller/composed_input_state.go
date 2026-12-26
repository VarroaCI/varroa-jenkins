package controller

import (
	"strconv"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// The states of one ComposedBundle input.
const (
	InputResolved = "Resolved"
	InputMissing  = "Missing"
	InputDrifted  = "Drifted"
	InputUnknown  = "Unknown"
)

// ComposedInputState returns the state of input for revision, its entry in
// status.observedRevisions. An empty revision means that no pass has read this
// input. The caller must pass "" for an entry of another generation, because
// the input at that index can be another one.
//
// Only an itemRef can be Missing or Drifted: a git or OCI input has no pin, and
// one that does not resolve gets no revision.
func ComposedInputState(input v1alpha1.ComposedInput, revision string) string {
	switch {
	case revision == "":
		return InputUnknown
	case revision == ItemMissingRevision:
		return InputMissing
	case input.ItemRef != nil && input.ItemRef.PinnedContentHash != "" && input.ItemRef.PinnedContentHash != revision:
		return InputDrifted
	}
	return InputResolved
}

// inputFindings returns the names for status.missingItems and
// status.driftedItems, one for each input in that state, in input order. A
// name has the form "namespace/name" when the itemRef sets a namespace.
func inputFindings(inputs []v1alpha1.ComposedInput, observedRevisions map[string]string) (missing, drifted []string) {
	for i, input := range inputs {
		if input.ItemRef == nil {
			continue
		}
		name := input.ItemRef.Name
		if input.ItemRef.Namespace != "" {
			name = input.ItemRef.Namespace + "/" + name
		}
		switch ComposedInputState(input, observedRevisions[strconv.Itoa(i)]) {
		case InputMissing:
			missing = append(missing, name)
		case InputDrifted:
			drifted = append(drifted, name)
		}
	}
	return missing, drifted
}
