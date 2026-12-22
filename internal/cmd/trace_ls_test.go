package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/resolve"
)

// `trace ls <automation|script>` (#294, D-400): the stored runs of one
// automation or script, newest first, each addressable by `trace show`.

// traceLsRig is an instance with one automation and one script that ran, an
// automation that never ran, and an automation and a script that share the
// object id "dup" — the bare reference that names one of each.
func traceLsRig(t *testing.T) *cmdTestServer {
	t.Helper()
	states := `[
	 {"entity_id":"automation.morning","state":"on","attributes":{"id":"cfg_morning","friendly_name":"Morning"}},
	 {"entity_id":"automation.quiet","state":"on","attributes":{"id":"cfg_quiet","friendly_name":"Quiet"}},
	 {"entity_id":"automation.dup","state":"on","attributes":{"id":"cfg_dup","friendly_name":"Dup Auto"}},
	 {"entity_id":"script.wakeup","state":"off","attributes":{"friendly_name":"Wake up"}},
	 {"entity_id":"script.dup","state":"off","attributes":{"friendly_name":"Dup Script"}}
	]`
	traces := wsAnswer(func(cmd map[string]any) any {
		run := func(domain, item, runID, start, exec, trigger, errMsg string) map[string]any {
			m := map[string]any{
				"domain": domain, "item_id": item, "run_id": runID, "state": "stopped",
				"script_execution": exec, "last_step": "action/0",
				"timestamp": map[string]any{"start": start, "finish": start},
			}
			if trigger != "" {
				m["trigger"] = trigger
			}
			if errMsg != "" {
				m["error"] = errMsg
			}
			return m
		}
		if cmd["domain"] == "script" {
			return []any{
				run("script", "wakeup", "s1", "2026-12-08T07:00:00.000000+00:00", "finished", "", ""),
			}
		}
		// Not in start order: the listing orders by time, never by position.
		return []any{
			run("automation", "cfg_morning", "r2", "2026-12-08T06:00:00.000000+00:00", "error", "time pattern", "Action light.turn_on not found"),
			run("automation", "cfg_morning", "r3", "2026-12-08T07:00:00.000000+00:00", "finished", "state of sun.sun", ""),
			run("automation", "cfg_morning", "r1", "2026-12-08T05:00:00.000000+00:00", "failed_conditions", "time pattern", ""),
			run("automation", "cfg_other", "x1", "2026-12-08T08:00:00.000000+00:00", "finished", "event", ""),
		}
	})
	registry := []map[string]any{
		{"entity_id": "script.wakeup", "platform": "script", "unique_id": "wakeup"},
		{"entity_id": "script.dup", "platform": "script", "unique_id": "dup"},
	}
	return startCmdServer(t,
		map[string]any{"trace/list": traces, "config/entity_registry/list": registry},
		statesHandler(states))
}

func runTraceLsJSON(t *testing.T, dir, ref string) ([]map[string]any, error) {
	t.Helper()
	var buf bytes.Buffer
	err := RunWithOutput([]string{"hactl", "trace", "ls", ref, "--dir", dir, "--json"}, &buf)
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if jerr := json.Unmarshal(buf.Bytes(), &rows); jerr != nil {
		t.Fatalf("trace ls %s --json is not a JSON array: %v\n%s", ref, jerr, buf.String())
	}
	return rows, nil
}

func TestTraceLsListsRunsNewestFirst(t *testing.T) {
	ts := traceLsRig(t)
	for _, ref := range []string{"morning", "automation.morning", "cfg_morning", "Morning"} {
		rows, err := runTraceLsJSON(t, ts.dir, ref)
		if err != nil {
			t.Fatalf("trace ls %s: %v", ref, err)
		}
		if len(rows) != 3 {
			t.Fatalf("trace ls %s: %d rows, want the automation's 3 runs and no other's: %v", ref, len(rows), rows)
		}
		var got []string
		for _, r := range rows {
			runID, _ := r["run_id"].(string)
			got = append(got, runID)
			if id, _ := r["id"].(string); !strings.HasPrefix(id, "trc:") {
				t.Errorf("row %v: id %q is not a trc: short id trace show takes", r["run_id"], id)
			}
			if r["item_id"] != "cfg_morning" {
				t.Errorf("row %v: item_id %v, want the config id HA files the run under", r["run_id"], r["item_id"])
			}
		}
		if strings.Join(got, ",") != "r3,r2,r1" {
			t.Errorf("trace ls %s: run order %v, want newest first r3,r2,r1", ref, got)
		}
		if rows[1]["result"] != "error" || rows[1]["error"] != "Action light.turn_on not found" {
			t.Errorf("errored run: result %v error %v", rows[1]["result"], rows[1]["error"])
		}
		if rows[2]["result"] != "failed_conditions" {
			t.Errorf("condition-blocked run: result %v, want auto show's word failed_conditions", rows[2]["result"])
		}
		if rows[0]["trigger"] != "state of sun.sun" {
			t.Errorf("trigger = %v, want HA's own description", rows[0]["trigger"])
		}
		if s, _ := rows[0]["started"].(string); !strings.HasPrefix(s, "2026-12-08T") {
			t.Errorf("started = %v, want the ISO instant", rows[0]["started"])
		}
	}

	// The id each row prints is one trace show resolves: the same registry.
	rows, _ := runTraceLsJSON(t, ts.dir, "morning")
	var text bytes.Buffer
	if err := RunWithOutput([]string{"hactl", "trace", "ls", "morning", "--dir", ts.dir}, &text); err != nil {
		t.Fatal(err)
	}
	newestID, _ := rows[0]["id"].(string)
	for _, col := range []string{"id", "started", "result", "trigger", "last_step", "error", newestID} {
		if !strings.Contains(text.String(), col) {
			t.Errorf("text listing lacks %q:\n%s", col, text.String())
		}
	}
}

func TestTraceLsTakesAScript(t *testing.T) {
	ts := traceLsRig(t)
	for _, ref := range []string{"script.wakeup", "wakeup", "Wake up"} {
		rows, err := runTraceLsJSON(t, ts.dir, ref)
		if err != nil {
			t.Fatalf("trace ls %s: %v", ref, err)
		}
		if len(rows) != 1 || rows[0]["run_id"] != "s1" || rows[0]["item_id"] != "wakeup" {
			t.Fatalf("trace ls %s: %v, want the script's one run", ref, rows)
		}
		if rows[0]["trigger"] != "" || rows[0]["result"] != "finished" {
			t.Errorf("script run: trigger %v result %v, want \"\" and finished", rows[0]["trigger"], rows[0]["result"])
		}
	}
}

func TestTraceLsRefusesABareRefNamingBoth(t *testing.T) {
	ts := traceLsRig(t)
	_, err := runTraceLsJSON(t, ts.dir, "dup")
	if !errors.Is(err, resolve.ErrAmbiguous) {
		t.Fatalf("trace ls dup: %v, want an ambiguous refusal", err)
	}
	for _, want := range []string{"automation.dup", "script.dup"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not name %s: %v", want, err)
		}
	}
	// Either prefix picks the family.
	for _, ref := range []string{"automation.dup", "script.dup"} {
		if _, err := runTraceLsJSON(t, ts.dir, ref); err != nil {
			t.Errorf("trace ls %s: %v", ref, err)
		}
	}
}

func TestTraceLsMissIsNotFound(t *testing.T) {
	ts := traceLsRig(t)
	for _, ref := range []string{"nothing", "automation.nothing", "script.nothing"} {
		_, err := runTraceLsJSON(t, ts.dir, ref)
		if !errors.Is(err, resolve.ErrNotFound) {
			t.Fatalf("trace ls %s: %v, want not_found", ref, err)
		}
		if errorClass(err) != classNotFound {
			t.Errorf("trace ls %s: class %q, want %q", ref, errorClass(err), classNotFound)
		}
		if !strings.Contains(err.Error(), `matches "`+ref+`"`) {
			t.Errorf("trace ls %s: %v, want the shared `no <noun> matches` shape", ref, err)
		}
	}
	_, err := runTraceLsJSON(t, ts.dir, "nothing")
	if !strings.Contains(err.Error(), `no automation or script matches "nothing"`) {
		t.Errorf("bare miss: %v", err)
	}
}

func TestTraceLsNoStoredRunIsAnAnswer(t *testing.T) {
	ts := traceLsRig(t)
	rows, err := runTraceLsJSON(t, ts.dir, "quiet")
	if err != nil || len(rows) != 0 {
		t.Fatalf("trace ls quiet --json: %v %v, want []", rows, err)
	}
	var text bytes.Buffer
	if err := RunWithOutput([]string{"hactl", "trace", "ls", "quiet", "--dir", ts.dir}, &text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text.String(), "no stored runs of automation.quiet") {
		t.Errorf("empty listing: %q", text.String())
	}
}

var _ http.HandlerFunc // keep net/http for statesHandler's signature
