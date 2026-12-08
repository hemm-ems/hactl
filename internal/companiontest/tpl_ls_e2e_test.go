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
// Assistant and companion: a template entity of each source, each asked of
// Home Assistant and of the volume rather than of hactl.
//
//   - file: the seeded entry of template.yaml, which `tpl cat` takes by the
//     id the row prints;
//   - ui: a template helper made through HA's own config flow, whose row
//     carries its config entry id;
//   - yaml: a template sensor defined in a package, which the companion's
//     template file does not hold and `tpl cat` refuses.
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

	// yaml: a package. HA reads it on the template reload below.
	cr201Seed(t, map[string]string{
		"tpl294_pkgs/p.yaml": "template:\n  - sensor:\n      - name: TPL294 Pkg\n        unique_id: tpl294_pkg\n        state: \"5\"\n",
	}, "tpl294_pkgs")
	wired := strings.TrimRight(original, "\n") + "\nhomeassistant:\n  packages: !include_dir_named tpl294_pkgs\n"
	if err = putConfigFile(ctx, "configuration.yaml", wired); err != nil {
		t.Fatalf("fixture: wiring the package: %v", err)
	}
	t.Cleanup(func() {
		if rerr := putConfigFile(context.Background(), "configuration.yaml", original); rerr != nil {
			t.Errorf("restoring configuration.yaml: %v", rerr)
		}
		huntHTTP(t, http.MethodPost, "/api/services/template/reload", map[string]any{})
		dropRegistryRowIfAny("sensor.tpl294_pkg")
	})
	if status, body := huntHTTP(t, http.MethodPost, "/api/services/template/reload", map[string]any{}); status != http.StatusOK {
		t.Fatalf("fixture: template.reload: %d %s", status, body)
	}
	waitForHAState(t, "sensor.tpl294_pkg")

	// ui: a template helper.
	entryID := createUITemplateHelper(t, "TPL294 UI")
	t.Cleanup(func() { w1HARest(t, http.MethodDelete, "/api/config/config_entries/entry/"+entryID, nil) })
	waitForHAState(t, "sensor.tpl294_ui")

	// file: the rig's seeded template.yaml entry.
	waitForHAState(t, "sensor.seeded_test_sensor")

	out, err := runHactlE2E(t, "tpl", "ls", "--json", "--top", "0")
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
	for _, w := range []struct{ entityID, source, id, entry string }{
		{"sensor.seeded_test_sensor", "file", "seeded_test_sensor", ""},
		{"sensor.tpl294_ui", "ui", entryID, entryID},
		{"sensor.tpl294_pkg", "yaml", "tpl294_pkg", ""},
	} {
		r := byEntity[w.entityID]
		if r == nil {
			t.Errorf("tpl ls has no row for %s:\n%s", w.entityID, out)
			continue
		}
		if r["source"] != w.source || r["id"] != w.id || r["config_entry_id"] != w.entry {
			t.Errorf("%s: source=%v id=%v config_entry_id=%v, want %s %s %q",
				w.entityID, r["source"], r["id"], r["config_entry_id"], w.source, w.id, w.entry)
		}
	}

	// Each row's id goes into the command its source names.
	if catOut, catErr := runHactlE2E(t, "tpl", "cat", "seeded_test_sensor"); catErr != nil || !strings.Contains(catOut, "Seeded Test Sensor") {
		t.Errorf("tpl cat <id of a file row>: %v\n%s", catErr, catOut)
	}
	if showOut, showErr := runHactlE2E(t, "config", "show", entryID); showErr != nil {
		t.Errorf("config show <id of a ui row>: %v\n%s", showErr, showOut)
	}
	if catOut, catErr := runHactlE2E(t, "tpl", "cat", "sensor.tpl294_pkg"); catErr == nil {
		t.Errorf("tpl cat on a yaml row succeeded — then tpl owns it and the row should say file:\n%s", catOut)
	}
	// The package's definition is in the volume, where the row says it is not
	// the template file the companion edits.
	if got := cr201Py(t, `import sys; print(open("/config/tpl294_pkgs/p.yaml").read())`, ""); !strings.Contains(got, "unique_id: tpl294_pkg") {
		t.Errorf("fixture: the package file holds %q", got)
	}

	// The text table, filtered by the id it prints.
	text, err := runHactlE2E(t, "tpl", "ls", "--pattern", "TPL294")
	if err != nil {
		t.Fatalf("tpl ls --pattern TPL294: %v\n%s", err, text)
	}
	for _, want := range []string{"sensor.tpl294_ui", "sensor.tpl294_pkg", "ui", "yaml"} {
		if !strings.Contains(text, want) {
			t.Errorf("tpl ls --pattern TPL294 lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "seeded_test_sensor") {
		t.Errorf("tpl ls --pattern TPL294 shows a row it does not match:\n%s", text)
	}
}
