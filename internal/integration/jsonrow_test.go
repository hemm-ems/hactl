//go:build integration

package integration

import (
	"encoding/json"
	"strconv"
)

// jsonRow is one row of a listing's --json array, read the way these tests
// were written to read it: every value as a string. A listing's rows carried
// only strings (and the odd bool) until D-386 added canonical keys typed as
// what they are — `runs` and `error_count` numbers, `label_ids` an array,
// `window` an object — beside the string columns. A number reads back as its
// decimal form, a bool as true/false, null as "", anything else as its JSON.
type jsonRow map[string]string

func (r *jsonRow) UnmarshalJSON(b []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(jsonRow, len(raw))
	for k, v := range raw {
		switch x := v.(type) {
		case string:
			out[k] = x
		case nil:
			out[k] = ""
		case bool:
			out[k] = strconv.FormatBool(x)
		case float64:
			out[k] = strconv.FormatFloat(x, 'f', -1, 64)
		default:
			enc, err := json.Marshal(x)
			if err != nil {
				return err
			}
			out[k] = string(enc)
		}
	}
	*r = out
	return nil
}
