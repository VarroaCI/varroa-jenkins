package recordstore

import (
	"encoding/json"

	"github.com/varroaci/varroa-jenkins/internal/bus"
)

// RerunRefusalMaskedParameter is the reason a run with a masked parameter
// starts no second build from its stored parameters. The rerun route, the
// replay route, the automatic retry, and the synthetic webhook delivery all
// use this text.
const RerunRefusalMaskedParameter = "masked-parameter"

// RerunRefusal returns the reason that the stored parameters of a run must
// not start another build. It returns an empty string when they can. The
// store holds bus.MaskedParamValue in place of a sensitive value, and the
// first CutParamLength characters in place of a value above the bound of the
// plugin. Jenkins would bind either text as the value.
//
// The test reads the value alone. A person can type the masked text as the
// value of a text parameter, or a full value of exactly CutParamLength
// characters. Both runs are refused too. The masked reason wins, because the
// record can never hold that value.
func RerunRefusal(params json.RawMessage) string {
	if len(params) == 0 {
		return ""
	}
	var values map[string]any
	if json.Unmarshal(params, &values) != nil {
		return ""
	}
	refusal := ""
	for _, v := range values {
		s, ok := v.(string)
		if !ok {
			continue
		}
		if s == bus.MaskedParamValue {
			return RerunRefusalMaskedParameter
		}
		if isCutParamValue(s) {
			refusal = RerunRefusalCutParameter
		}
	}
	return refusal
}
