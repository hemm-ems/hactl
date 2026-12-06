//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"testing"
)

// TestOracleFlowGetRerunsTheCurrentStep asks Home Assistant what the request
// behind `config flow-inspect` does (D-365): GET
// /api/config/config_entries/flow/<id>.
//
// Read in the source of 2026.12.0, the view's GET is
// `self._flow_mgr.async_configure(flow_id)` — the POST of a step with no
// input — and async_configure loops past a finished progress step into the
// next one. That is the claim the MCP gate and the policy build on; this test
// observes it instead of trusting the reading.
//
// The flow is the threshold helper's: its user step refuses a submission
// without `lower` or `upper` with the form error `need_lower_upper`, and HA
// keeps that answer as the flow's current step. A GET that only reported the
// stored step would repeat the error; a GET that runs the step again, with no
// input, answers the bare form. Nothing is created: the flow is aborted.
func TestOracleFlowGetRerunsTheCurrentStep(t *testing.T) {
	inst := getWriteHA(t)

	code, body := ddRequest(t, inst, http.MethodPost, "/api/config/config_entries/flow",
		map[string]any{"handler": "threshold", "show_advanced_options": false})
	if code != http.StatusOK {
		t.Fatalf("starting the threshold helper flow: HTTP %d: %s", code, body)
	}
	start := flowStepAnswer(t, body)
	flowID, _ := start["flow_id"].(string)
	if flowID == "" || start["type"] != "form" {
		t.Fatalf("the threshold flow did not start with a form: %s", body)
	}
	t.Cleanup(func() {
		// Aborting a flow that is already gone answers 404, which is fine.
		ddRequest(t, inst, http.MethodDelete, "/api/config/config_entries/flow/"+flowID, nil)
	})

	code, body = ddRequest(t, inst, http.MethodPost, "/api/config/config_entries/flow/"+flowID,
		map[string]any{"name": "oracle threshold", "entity_id": "sensor.oracle_threshold_source", "hysteresis": 0})
	if code != http.StatusOK {
		t.Fatalf("submitting the step without lower/upper: HTTP %d: %s", code, body)
	}
	submitted := flowStepAnswer(t, body)
	if errs, _ := submitted["errors"].(map[string]any); errs["base"] != "need_lower_upper" {
		t.Fatalf("precondition: the step should refuse a submission without lower/upper with need_lower_upper, got: %s", body)
	}

	code, body = ddRequest(t, inst, http.MethodGet, "/api/config/config_entries/flow/"+flowID, nil)
	if code != http.StatusOK {
		t.Fatalf("GET of the flow: HTTP %d: %s", code, body)
	}
	got := flowStepAnswer(t, body)
	if got["type"] != "form" || got["step_id"] != "user" {
		t.Fatalf("GET of the flow should answer the user step's form, got: %s", body)
	}
	if errs, _ := got["errors"].(map[string]any); len(errs) != 0 {
		t.Fatalf("GET of the flow repeated the stored answer (errors %v): Home Assistant reports the "+
			"current step without running it — D-365's observation no longer holds, so `config flow-inspect` "+
			"may be a read after all; re-decide D-365 before changing anything else. Body: %s", errs, body)
	}
}

// flowStepAnswer decodes a flow resource's JSON answer.
func flowStepAnswer(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("decoding the flow answer: %v\n%s", err, body)
	}
	return m
}
