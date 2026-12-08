//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestE2ETplLsSaysWhereEachLives (#294, D-399) — `tpl ls` against a real Home
// Assistant and companion: a template entity of each source, each held to what
// the owning command does with the id the row prints.
//
//   - file: the seeded entry of template.yaml, and a template sensor defined in
//     a package — the companion reads template YAML wherever Home Assistant
//     does (C-15, companion v2026.12.1), so `tpl cat` takes both;
//   - ui: a template helper made through HA's own config flow, whose row
//     carries its config entry id and which `config show` takes;
//   - yaml: the package entity once its package is unwired — Home Assistant
//     keeps the registry row (a ghost), no file holds it, and `tpl cat`
//     refuses it.
func TestE2ETplLsSaysWhereEachLives(t *testing.T) {
	ctx := t.Context()
	raw, err := testClient.ReadConfigFileRaw(ctx, "configuration.yaml")
	if err != nil {
		t.Fatal(err)
	}
	original := raw.Content
	if strings.Contains("\n"+original, "\nhomeassistant:") {
		t.Skip("the rig config already has a homeassistant: block; this fixture adds one")
	}

	// A package holding a template sensor. HA reads it on the template reload.
	cr201Seed(t, map[string]string{
		"tpl294_pkgs/p.yaml": "template:\n  - sensor:\n      - name: TPL294 Pkg\n        unique_id: tpl294_pkg\n        state: \"5\"\n",
	}, "tpl294_pkgs")
	wired := strings.TrimRight(original, "\n") + "\nhomeassistant:\n  packages: !include_dir_named tpl294_pkgs\n"
	if err = putConfigFile(ctx, "configuration.yaml", wired); err != nil {
		t.Fatalf("fixture: wiring the package: %v", err)
	}
	unwired := false
	unwire := func() {
		if unwired {
			return
		}
		unwired = true
		if rerr := putConfigFile(context.Background(), "configuration.yaml", original); rerr != nil {
			t.Errorf("restoring configuration.yaml: %v", rerr)
		}
		huntHTTP(t, http.MethodPost, "/api/services/template/reload", map[string]any{})
	}
	t.Cleanup(func() {
		unwire()
		dropRegistryRowIfAny("sensor.tpl294_pkg")
	})
	if status, body := huntHTTP(t, http.MethodPost, "/api/services/template/reload", map[string]any{}); status != http.StatusOK {
		t.Fatalf("fixture: template.reload: %d %s", status, body)
	}
	waitForHAState(t, "sensor.tpl294_pkg")

	entryID := createUITemplateHelper(t, "TPL294 UI")
	t.Cleanup(func() { w1HARest(t, http.MethodDelete, "/api/config/config_entries/entry/"+entryID, nil) })
	waitForHAState(t, "sensor.tpl294_ui")
	waitForHAState(t, "sensor.seeded_test_sensor")

	rows := tplLsRows(t)
	for _, w := range []struct{ entityID, source, id, entry string }{
		{"sensor.seeded_test_sensor", "file", "seeded_test_sensor", ""},
		{"sensor.tpl294_pkg", "file", "tpl294_pkg", ""},
		{"sensor.tpl294_ui", "ui", entryID, entryID},
	} {
		assertTplLsRow(t, rows, w.entityID, w.source, w.id, w.entry)
	}

	// Each row's id goes into the command its source names.
	for id, want := range map[string]string{"seeded_test_sensor": "Seeded Test Sensor", "tpl294_pkg": "TPL294 Pkg"} {
		if out, cerr := runHactlE2E(t, "tpl", "cat", id); cerr != nil || !strings.Contains(out, want) {
			t.Errorf("tpl cat %s (a file row's id): %v\n%s", id, cerr, out)
		}
	}
	if out, serr := runHactlE2E(t, "config", "show", entryID); serr != nil {
		t.Errorf("config show %s (a ui row's id): %v\n%s", entryID, serr, out)
	}

	// The text table, filtered by the identifiers it prints.
	text, err := runHactlE2E(t, "tpl", "ls", "--pattern", "TPL294")
	if err != nil {
		t.Fatalf("tpl ls --pattern TPL294: %v\n%s", err, text)
	}
	for _, want := range []string{"sensor.tpl294_ui", "sensor.tpl294_pkg"} {
		if !strings.Contains(text, want) {
			t.Errorf("tpl ls --pattern TPL294 lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "seeded_test_sensor") {
		t.Errorf("tpl ls --pattern TPL294 shows a row it does not match:\n%s", text)
	}

	// Unwire the package: no file holds the entity any more.
	unwire()
	if !registryHas(t, "sensor.tpl294_pkg") {
		// ORACLE: had HA dropped the row, nothing would name a template here
		// and the listing would rightly omit it.
		t.Logf("ORACLE: HA dropped sensor.tpl294_pkg's registry row when its package was unwired")
		if r := tplLsRows(t)["sensor.tpl294_pkg"]; r != nil {
			t.Errorf("tpl ls lists sensor.tpl294_pkg, which HA no longer registers: %v", r)
		}
		return
	}
	t.Logf("ORACLE: HA keeps sensor.tpl294_pkg's registry row after its package is unwired")
	assertTplLsRow(t, tplLsRows(t), "sensor.tpl294_pkg", "yaml", "tpl294_pkg", "")
	if out, cerr := runHactlE2E(t, "tpl", "cat", "tpl294_pkg"); cerr == nil {
		t.Errorf("tpl cat on a yaml row's id succeeded — then a file holds it and the row should say file:\n%s", out)
	}
}

// tplLsRows is `tpl ls --json` keyed by entity_id (rows without one dropped).
func tplLsRows(t *testing.T) map[string]map[string]any {
	t.Helper()
	out, err := runHactlE2E(t, "tpl", "ls", "--json")
	if err != nil {
		t.Fatalf("tpl ls --json: %v\n%s", err, out)
	}
	var rows []map[string]any
	if jerr := json.Unmarshal([]byte(out), &rows); jerr != nil {
		t.Fatalf("tpl ls --json is not a JSON array: %v\n%s", jerr, out)
	}
	byEntity := map[string]map[string]any{}
	for _, r := range rows {
		if e, _ := r["entity_id"].(string); e != "" {
			byEntity[e] = r
		}
	}
	return byEntity
}

func assertTplLsRow(t *testing.T, rows map[string]map[string]any, entityID, source, id, entry string) {
	t.Helper()
	r := rows[entityID]
	if r == nil {
		t.Errorf("tpl ls has no row for %s: %v", entityID, rows)
		return
	}
	if r["source"] != source || r["id"] != id || r["config_entry_id"] != entry {
		t.Errorf("%s: source=%v id=%v config_entry_id=%v, want %s %s %q",
			entityID, r["source"], r["id"], r["config_entry_id"], source, id, entry)
	}
}
