package recordstore

import (
	"strings"
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

// TestCellRollCauseShapeAdmitsTheOperatorReasons asserts that the shape
// admits each reason the operator writes on a cell.rolled or pod.replaced
// row, and refuses text that is not one reason word.
func TestCellRollCauseShapeAdmitsTheOperatorReasons(t *testing.T) {
	for _, reason := range []string{
		v1alpha1.ReasonMiteUnreachable, v1alpha1.ReasonNotProvisioned, v1alpha1.ReasonJenkinsBootFailed,
		v1alpha1.ReasonRestartRequested, v1alpha1.ReasonRestartApproved, v1alpha1.ReasonForceRestartApproved,
		v1alpha1.ReasonRestartRetried, v1alpha1.ReasonBroodRestart,
	} {
		if !cellRollCauseShape.MatchString(reason) {
			t.Errorf("the shape refuses the operator reason %q", reason)
		}
	}
	for _, text := range []string{
		"",
		"rolled the cell pod: MiteUnreachable for 5m0s",
		"mite-unreachable",
		"MiteUnreachable; node slab1",
		strings.Repeat("A", 65),
	} {
		if cellRollCauseShape.MatchString(text) {
			t.Errorf("the shape admits %q", text)
		}
	}
}
