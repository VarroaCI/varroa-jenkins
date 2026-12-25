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
// store holds bus.MaskedParamValue in place of a sensitive value, and
// Jenkins would bind that text as the value.
//
// The test reads the value alone. A person can type the same text as the
// value of a text parameter, and that run is refused too.
func RerunRefusal(params json.RawMessage) string {
	if len(params) == 0 {
		return ""
	}
	var values map[string]any
	if json.Unmarshal(params, &values) != nil {
		return ""
	}
	for _, v := range values {
		if s, ok := v.(string); ok && s == bus.MaskedParamValue {
			return RerunRefusalMaskedParameter
		}
	}
	return ""
}
