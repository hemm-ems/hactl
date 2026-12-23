//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// repairIssues is Home Assistant's own list, keyed by issue_id.
func repairIssues(t *testing.T, ws *rawWS) map[string]map[string]any {
	t.Helper()
	var res struct {
		Issues []map[string]any `json:"issues"`
	}
	if err := json.Unmarshal(ws.mustSucceed(t, map[string]any{"type": "repairs/list_issues"}).Result, &res); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, i := range res.Issues {
		id, _ := i["issue_id"].(string)
		out[id] = i
	}
	return out
}

// TestOracleRepairFlow asks Home Assistant what `issues fix` builds on
// (D-406). It fixes nothing: every flow it starts is aborted or aborts.
func TestOracleRepairFlow(t *testing.T) {
	inst := getRepairsHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	start := func(domain, id string) (int, map[string]any) {
		code, b := ddRequest(t, inst, http.MethodPost, "/api/repairs/issues/fix", map[string]any{"handler": domain, "issue_id": id})
		return code, flowStepAnswer(t, b)
	}

	// The texts, references between them resolved.
	var tr struct {
		Resources map[string]string `json:"resources"`
	}
	raw := ws.mustSucceed(t, map[string]any{"type": "frontend/get_translations", "language": "en", "category": "issues", "integration": []string{"homeassistant"}}).Result
	if err := json.Unmarshal(raw, &tr); err != nil {
		t.Fatal(err)
	}
	const menu = "component.homeassistant.issues.integration_not_found.fix_flow.step.init."
	if tr.Resources[menu+"menu_options.confirm"] == "" || strings.Contains(tr.Resources[menu+"title"], "[%key") {
		t.Errorf("the texts of integration_not_found: %q / %q", tr.Resources[menu+"menu_options.confirm"], tr.Resources[menu+"title"])
	}

	// Refused at the start.
	for id, want := range map[string]string{"unfixable_problem": "is not fixable", "pg_no_such_issue": "is not found"} {
		code, m := start("kitchen_sink", id)
		if msg, _ := m["message"].(string); code != http.StatusBadRequest || !strings.Contains(msg, want) {
			t.Errorf("starting %s: HTTP %d %v, want 400 %q", id, code, m, want)
		}
	}

	// A plain fix is a form without fields; aborting it leaves the issue.
	code, m := start("kitchen_sink", "bad_psu")
	schema, isList := m["data_schema"].([]any)
	if code != http.StatusOK || m["type"] != "form" || !isList || len(schema) != 0 {
		t.Fatalf("starting bad_psu: HTTP %d %v, want a form without fields", code, m)
	}
	id, _ := m["flow_id"].(string)
	if code, b := ddRequest(t, inst, http.MethodDelete, "/api/repairs/issues/fix/"+id, nil); code != http.StatusOK {
		t.Errorf("aborting the flow: HTTP %d %s", code, b)
	}

	// A fix may end at its first step without a repair.
	if _, m := start("kitchen_sink", "cold_tea"); m["type"] != "abort" || m["reason"] != "not_tea_time" {
		t.Errorf("starting cold_tea: %v, want abort not_tea_time", m)
	}
	issues := repairIssues(t, ws)
	for _, id := range []string{"bad_psu", "cold_tea"} {
		if issues[id] == nil {
			t.Errorf("%s is gone though nothing fixed it", id)
		}
	}

	if env := ws.send(t, map[string]any{"type": "repairs/ignore_issue", "domain": "x", "issue_id": "y", "ignore": true}); env.Success || env.errCode(t) != "unknown_issue" {
		t.Errorf("ignoring an unknown issue: %s", env.Error)
	}
}
