package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `tpl ls` (#294, D-399): every template entity, and which command owns it.

// tplLsRig is an instance with one template entity of each source, an entry of
// the file HA registered nothing for, and an entity of another integration.
// withCompanion false leaves COMPANION_URL out of the .env.
func tplLsRig(t *testing.T, withCompanion bool) string {
	t.Helper()
	if !withCompanion {
		return tplLsRigWith(t, nil)
	}
	return tplLsRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/config/templates" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"templates":[
		 {"unique_id":"file_t","name":"File T","domain":"sensor","state":"{{ 21.5 }}"},
		 {"unique_id":"ent_e","name":"Block E","domain":"sensor","state":"on","trigger":true},
		 {"unique_id":"never_loaded","name":"Never Loaded","domain":"select","state":""},
		 {"unique_id":"","name":"No UID","domain":"sensor","state":"1"}
		]}`)
	})
}

// tplLsRigWith is tplLsRig with the companion answering through handler; a
// nil handler leaves COMPANION_URL out of the .env.
func tplLsRigWith(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	states := `[
	 {"entity_id":"sensor.file_t","state":"21.5","attributes":{"friendly_name":"File T"}},
	 {"entity_id":"sensor.block_e","state":"on","attributes":{"friendly_name":"Block E"}},
	 {"entity_id":"sensor.ui_h","state":"7","attributes":{"friendly_name":"UI H"}},
	 {"entity_id":"sensor.pkg_t","state":"3","attributes":{"friendly_name":"Pkg T"}},
	 {"entity_id":"sensor.mqtt_x","state":"1","attributes":{"friendly_name":"MQTT X"}}
	]`
	registry := []map[string]any{
		{"entity_id": "sensor.file_t", "platform": "template", "unique_id": "file_t"},
		// A block with a unique_id of its own registers "<block>-<entity>" (D-107).
		{"entity_id": "sensor.block_e", "platform": "template", "unique_id": "blk-ent_e"},
		{"entity_id": "sensor.ui_h", "platform": "template", "unique_id": "ce1", "config_entry_id": "ce1"},
		{"entity_id": "sensor.pkg_t", "platform": "template", "unique_id": "pkg_t"},
		{"entity_id": "sensor.mqtt_x", "platform": "mqtt", "unique_id": "mx"},
	}
	ts := startCmdServer(t, map[string]any{"config/entity_registry/list": registry}, statesHandler(states))
	if handler == nil {
		return ts.dir
	}
	companionSrv := httptest.NewServer(handler)
	t.Cleanup(companionSrv.Close)
	envPath := filepath.Join(ts.dir, ".env")
	env, err := os.ReadFile(envPath) //nolint:gosec // path from t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	env = fmt.Appendf(env, "COMPANION_URL=%s\nCOMPANION_TOKEN=test-token\n", companionSrv.URL)
	if err := os.WriteFile(envPath, env, 0o600); err != nil { //nolint:gosec // fixture dir from t.TempDir()
		t.Fatal(err)
	}
	return ts.dir
}

func runTplLsJSON(t *testing.T, dir string, extra ...string) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	args := append([]string{"hactl", "tpl", "ls", "--dir", dir, "--json"}, extra...)
	if err := RunWithOutput(args, &buf); err != nil {
		t.Fatalf("tpl ls %v: %v\n%s", extra, err, buf.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rows); err != nil {
		t.Fatalf("tpl ls --json is not a JSON array: %v\n%s", err, buf.String())
	}
	return rows
}

func TestTplLsSaysWhereEachTemplateLives(t *testing.T) {
	dir := tplLsRig(t, true)
	rows := runTplLsJSON(t, dir)

	type want struct{ entityID, source, id, configEntry, state, name string }
	wants := []want{
		{"sensor.file_t", "file", "file_t", "", "21.5", "File T"},
		{"sensor.block_e", "file", "ent_e", "", "on", "Block E"},
		{"sensor.ui_h", "ui", "ce1", "ce1", "7", "UI H"},
		{"sensor.pkg_t", "yaml", "pkg_t", "", "3", "Pkg T"},
		{"", "file", "never_loaded", "", "", "Never Loaded"},
		{"", "file", "", "", "", "No UID"},
	}
	if len(rows) != len(wants) {
		t.Fatalf("tpl ls: %d rows, want %d (the four template entities and the two file entries HA registered nothing for, no mqtt entity): %v",
			len(rows), len(wants), rows)
	}
	find := func(w want) map[string]any {
		for _, r := range rows {
			if r["entity_id"] == w.entityID && r["name"] == w.name {
				return r
			}
		}
		return nil
	}
	for _, w := range wants {
		r := find(w)
		if r == nil {
			t.Errorf("no row for %s (%s): %v", w.entityID, w.name, rows)
			continue
		}
		if r["source"] != w.source || r["id"] != w.id || r["config_entry_id"] != w.configEntry || r["state"] != w.state {
			t.Errorf("%s (%s): source=%v id=%v config_entry_id=%v state=%v, want %s %s %q %q",
				w.entityID, w.name, r["source"], r["id"], r["config_entry_id"], r["state"], w.source, w.id, w.configEntry, w.state)
		}
	}

	var text bytes.Buffer
	if err := RunWithOutput([]string{"hactl", "tpl", "ls", "--dir", dir}, &text); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"entity_id", "state", "source", "id", "name", "sensor.pkg_t", "yaml"} {
		if !strings.Contains(text.String(), col) {
			t.Errorf("text listing lacks %q:\n%s", col, text.String())
		}
	}
	if strings.Contains(text.String(), "sensor.mqtt_x") {
		t.Errorf("text listing shows an mqtt entity:\n%s", text.String())
	}
}

// TestTplLsPatternMatchesEveryIdItPrints — D-1/D-2: --pattern matches the
// identifiers the row prints, entity_id and id, whatever the case.
func TestTplLsPatternMatchesEveryIdItPrints(t *testing.T) {
	dir := tplLsRig(t, true)
	for pattern, wantEntity := range map[string]string{
		"FILE_T":     "sensor.file_t",  // entity_id, upper case
		"ent_e":      "sensor.block_e", // the file's unique_id
		"sensor.ui*": "sensor.ui_h",    // glob
		"ce1":        "sensor.ui_h",    // the config entry id
	} {
		rows := runTplLsJSON(t, dir, "--pattern", pattern)
		if len(rows) != 1 || rows[0]["entity_id"] != wantEntity {
			t.Errorf("tpl ls --pattern %s: %v, want only %s", pattern, rows, wantEntity)
		}
	}
	var text bytes.Buffer
	if err := RunWithOutput([]string{"hactl", "tpl", "ls", "--dir", dir, "--pattern", "zzz"}, &text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text.String(), `--pattern "zzz"`) {
		t.Errorf("an emptied listing does not say what emptied it: %q", text.String())
	}
}

func TestTplLsNeedsTheCompanion(t *testing.T) {
	dir := tplLsRig(t, false)
	var buf bytes.Buffer
	err := RunWithOutput([]string{"hactl", "tpl", "ls", "--dir", dir}, &buf)
	if err == nil {
		t.Fatalf("tpl ls without a companion answered:\n%s", buf.String())
	}
	if errorClass(err) != classCompanionMissing {
		t.Errorf("class %q, want %q: %v", errorClass(err), classCompanionMissing, err)
	}
}

// TestTplLsWithNoTemplateFileListsTheHelpers — the companion answers 404 when
// no file Home Assistant reads template entries from exists (an instance whose
// template entities are all UI helpers). That is an empty file list, not an
// unknown one: the helpers are listed, and a YAML row is still yaml.
func TestTplLsWithNoTemplateFileListsTheHelpers(t *testing.T) {
	dir := tplLsRigWith(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "No template file found: template.yaml", http.StatusNotFound)
	})
	rows := runTplLsJSON(t, dir)
	got := map[string]string{}
	for _, r := range rows {
		e, _ := r["entity_id"].(string)
		src, _ := r["source"].(string)
		got[e] = src
	}
	want := map[string]string{
		"sensor.file_t": "yaml", "sensor.block_e": "yaml", "sensor.ui_h": "ui", "sensor.pkg_t": "yaml",
	}
	if len(got) != len(want) {
		t.Fatalf("tpl ls with no template file: %v, want %v", got, want)
	}
	for e, src := range want {
		if got[e] != src {
			t.Errorf("%s: source %q, want %q", e, got[e], src)
		}
	}
}

// TestTplLsFailsWhenTheCompanionCannotRead — any other refusal (409: an
// include the companion cannot resolve) leaves file and yaml apart only by a
// guess, so it is the answer (H-7).
func TestTplLsFailsWhenTheCompanionCannotRead(t *testing.T) {
	dir := tplLsRigWith(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "template: !include_dir_named cannot be resolved", http.StatusConflict)
	})
	var buf bytes.Buffer
	err := RunWithOutput([]string{"hactl", "tpl", "ls", "--dir", dir}, &buf)
	if err == nil || !strings.Contains(err.Error(), "cannot be resolved") {
		t.Fatalf("tpl ls on a 409: %v\n%s", err, buf.String())
	}
}
