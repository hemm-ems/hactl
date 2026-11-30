package companion

import (
	"encoding/json"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// RefusalCap is how much of a companion refusal's message an error carries
// (D-330). The cap applies to the message, after the envelope is taken off.
//
// The companion does not bound its own messages. A validation that undoes a
// write lists every error or warning line the write added, joined by "; "
// (its _validate_change over ConfigReport.added_since), and Home Assistant's
// lines run about 100 to 250 bytes each ("Invalid config for 'input_number'
// at packages/x.yaml, line 4: required key 'max' not provided" is 95). 8 KiB
// holds some 35 to 80 of them and the companion's closing note, far more than
// one removed file or one rewritten block breaks. It still stops a runaway
// list from printing hundreds of lines.
const RefusalCap = 8 << 10

// refusalError is the error for a companion answer outside 2xx: its message
// taken out of the companion's error envelope and capped at RefusalCap. Every
// companion request reaches it through doWithRetry, the client's only
// transport loop (TestEveryCompanionRefusalIsItsMessage).
func refusalError(method, route string, status int, body []byte) error {
	text := string(body)
	if msg, ok := refusalMessage(body); ok {
		text = msg
	}
	return haapi.NewHTTPStatusErrorText(method, route, status, text, RefusalCap)
}

// refusalMessage is the message of the companion's error envelope, the shape
// its error middleware gives every refusal:
//
//	{"error": {"code": 409, "message": "configuration.yaml is one of Home Assistant's own files"}}
//
// It answers false for a body that is not exactly that envelope — not JSON, a
// proxy's page, an object with another key, an "error" with a field the
// envelope does not have, a message that is not a string, a code that is not
// an integer — and the caller prints such a body as it came, so a field the
// client does not know is never dropped.
func refusalMessage(body []byte) (string, bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || len(top) != 1 {
		return "", false
	}
	var inner map[string]json.RawMessage
	if json.Unmarshal(top["error"], &inner) != nil || inner == nil {
		return "", false
	}
	for key := range inner {
		if key != "code" && key != "message" {
			return "", false
		}
	}
	if raw, ok := inner["code"]; ok {
		var code int
		if json.Unmarshal(raw, &code) != nil {
			return "", false
		}
	}
	var msg string
	if raw, ok := inner["message"]; !ok || json.Unmarshal(raw, &msg) != nil {
		return "", false
	}
	return msg, true
}
