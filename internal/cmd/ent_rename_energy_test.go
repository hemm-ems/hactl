package cmd

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// energyRenameRig is Home Assistant + companion for `ent rename sensor.old
// sensor.new` (#234, D-340): one config reference the companion rewrites, no
// dashboard reference, and an energy configuration answered by energy.
func energyRenameRig(t *testing.T, energy any) *energyRig {
	t.Helper()
	rig := &energyRig{}
	scanBody := []byte(`{"target":"sensor.old","hits":[
		{"location":"automations.yaml","path":"[0].trigger[0].entity_id","matched_value":"sensor.old","source":"config"}],
		"searched":` + refSourcesSearched("all") + `}`)
	replaceBody := func(status string) []byte {
		return []byte(`{"status":"` + status + `",
			"changes":[{"location":"automations.yaml","path":"[0].trigger[0].entity_id","before":"sensor.old","after":"sensor.new"}],
			"searched":` + refSourcesSearched("all") + `,"unwritable":[]}`)
	}
	dryBody, appliedBody := replaceBody("dry_run"), replaceBody("applied")
	ts := startCmdServer(t, map[string]any{
		"config/entity_registry/list": []any{
			map[string]any{"entity_id": "sensor.old", "unique_id": "u-old", "platform": "template"},
		},
		"config/entity_registry/update": map[string]any{"entity_entry": map[string]any{"entity_id": "sensor.new"}},
		"lovelace/dashboards/list":      []any{},
		"lovelace/config":               wsErrorResponse{Code: "config_not_found", Message: "No config found."},
		"energy/get_prefs":              energy,
	}, map[string]http.HandlerFunc{
		"/v1/ref/scan": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(scanBody)
		},
		"/v1/ref/replace": func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if body["dry_run"] == true {
				_, _ = w.Write(dryBody)
				return
			}
			rig.writes.Add(1)
			_, _ = w.Write(appliedBody)
		},
	})
	pointAtCompanion(t, ts)
	rig.cmdTestServer = ts
	return rig
}

// energyRig is energyRenameRig's server and the number of rewrites the
// companion was asked to apply (not dry runs).
type energyRig struct {
	*cmdTestServer

	writes atomic.Int32
}

// companionWrites is how many applied rewrites the companion was asked for.
func (r *energyRig) companionWrites() int { return int(r.writes.Load()) }

// energyPrefsNaming is an energy configuration that uses id as a device's
// consumption statistic.
func energyPrefsNaming(id string) map[string]any {
	return map[string]any{
		"energy_sources":     []any{},
		"device_consumption": []any{map[string]any{"stat_consumption": id}},
	}
}

// TestEntRenameReportsEnergyReferencesAsUnwritable — #234 (D-340): an entity
// used in the energy configuration is found and not written, as an ESPHome hit
// is. The preview counts it apart and refuses naming the energy path and the
// Energy dashboard; the confirmed run refuses before the registry update;
// --allow-partial renames the rest and reports the energy row skipped.
func TestEntRenameReportsEnergyReferencesAsUnwritable(t *testing.T) {
	ts := energyRenameRig(t, energyPrefsNaming("sensor.old"))
	const where = "energy: device_consumption[0].stat_consumption (change it in the Energy dashboard)"

	out, err := runPolicyCLI(t, ts.dir, "ent", "rename", "sensor.old", "sensor.new", "--json")
	if err == nil || !strings.Contains(err.Error(), where) || !strings.Contains(err.Error(), "Energy dashboard's settings") ||
		!strings.Contains(err.Error(), "nothing was renamed") {
		t.Fatalf("the preview must refuse naming the energy path and where to fix it, got %v\n%s", err, out)
	}
	obj, _ := assertValidJSON(t, out).(map[string]any)
	details, _ := obj["details"].(map[string]any)
	if details["references"] != 1.0 || details["unwritable_references"] != 1.0 {
		t.Errorf("preview counts: references %v (want 1: the config hit), unwritable_references %v (want 1: energy)",
			details["references"], details["unwritable_references"])
	}
	if u, _ := details["unwritable"].(string); u != where {
		t.Errorf("preview unwritable = %q, want %q", u, where)
	}

	if _, err = runPolicyCLI(t, ts.dir, "ent", "rename", "sensor.old", "sensor.new", "--confirm"); err == nil ||
		!strings.Contains(err.Error(), where) {
		t.Fatalf("the confirmed rename must refuse naming the energy path, got %v", err)
	}
	if n := ts.commandCount("config/entity_registry/update"); n != 0 {
		t.Fatalf("the registry was renamed %d time(s) before the refusal", n)
	}

	out, err = runPolicyCLI(t, ts.dir, "ent", "rename", "sensor.old", "sensor.new", "--confirm", "--allow-partial")
	if err != nil {
		t.Fatalf("--allow-partial rename: %v\n%s", err, out)
	}
	if n := ts.commandCount("config/entity_registry/update"); n != 1 {
		t.Errorf("registry updates = %d, want 1", n)
	}
	for _, want := range []string{"not written: 1 (energy 1)", "skipped: change it in the Energy dashboard",
		"device_consumption[0].stat_consumption", "applied"} {
		if !strings.Contains(out, want) {
			t.Errorf("the --allow-partial report lacks %q:\n%s", want, out)
		}
	}
}

// TestEntRenameRefusesAnUnreadEnergyConfiguration — D-340: an energy
// configuration that cannot be read is an unread source, refused like an
// unread dashboard unless --allow-partial; none set up is nothing to search.
func TestEntRenameRefusesAnUnreadEnergyConfiguration(t *testing.T) {
	ts := energyRenameRig(t, wsErrorResponse{Code: "home_assistant_error", Message: "not ready"})
	out, err := runPolicyCLI(t, ts.dir, "ent", "rename", "sensor.old", "sensor.new")
	if err == nil || !strings.Contains(err.Error(), "the energy configuration could not be read") ||
		!strings.Contains(err.Error(), "not ready") || !strings.Contains(err.Error(), "--allow-partial") {
		t.Fatalf("an unread energy configuration must refuse the preview, got %v\n%s", err, out)
	}
	if out, err = runPolicyCLI(t, ts.dir, "ent", "rename", "sensor.old", "sensor.new", "--allow-partial"); err != nil ||
		!strings.Contains(strings.Join(strings.Fields(out), " "), "references: 1") {
		t.Errorf("--allow-partial preview over an unread energy configuration: %v\n%s", err, out)
	}

	none := energyRenameRig(t, wsErrorResponse{Code: "not_found", Message: "No prefs"})
	if out, err = runPolicyCLI(t, none.dir, "ent", "rename", "sensor.old", "sensor.new"); err != nil ||
		strings.Contains(out, "unwritable") {
		t.Errorf("no energy configuration is nothing to search: %v\n%s", err, out)
	}
}

// TestRefReplaceReportsEnergyReferencesAsUnwritable — #244 (D-359): `ref
// replace` alone reads the energy configuration as `ent rename` does (D-340).
// A hit is found and not written: the preview lists it and refuses, the
// confirmed run refuses before the companion writes, and --allow-partial
// rewrites the rest and reports the energy row skipped.
func TestRefReplaceReportsEnergyReferencesAsUnwritable(t *testing.T) {
	ts := energyRenameRig(t, energyPrefsNaming("sensor.old"))
	const where = "energy: device_consumption[0].stat_consumption (change it in the Energy dashboard)"

	out, err := runPolicyCLI(t, ts.dir, "ref", "replace", "sensor.old", "sensor.new")
	if err == nil || !strings.Contains(err.Error(), where) || !strings.Contains(err.Error(), "nothing was renamed") {
		t.Fatalf("the preview must refuse naming the energy path, got %v\n%s", err, out)
	}
	for _, want := range []string{"not written: 1 (energy 1)", "skipped: change it in the Energy dashboard", "· energy"} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}

	if _, err = runPolicyCLI(t, ts.dir, "ref", "replace", "sensor.old", "sensor.new", "--confirm"); err == nil ||
		!strings.Contains(err.Error(), where) {
		t.Fatalf("the confirmed run must refuse naming the energy path, got %v", err)
	}
	if n := ts.companionWrites(); n != 0 {
		t.Fatalf("the companion was asked to write %d time(s) before the refusal", n)
	}

	out, err = runPolicyCLI(t, ts.dir, "ref", "replace", "sensor.old", "sensor.new", "--confirm", "--allow-partial")
	if err != nil {
		t.Fatalf("--allow-partial: %v\n%s", err, out)
	}
	for _, want := range []string{"not written: 1 (energy 1)", "skipped: change it in the Energy dashboard", "applied"} {
		if !strings.Contains(out, want) {
			t.Errorf("the --allow-partial report lacks %q:\n%s", want, out)
		}
	}
}

// TestRefReplaceAndRenameNameAnUnreadEnergyConfiguration — #244 (D-359): an
// energy configuration that cannot be read refuses `ref replace` as an unread
// dashboard does, and under --allow-partial both `ref replace` and `ent
// rename` name it, in the preview and in the result, rather than going ahead
// as if it had been searched.
func TestRefReplaceAndRenameNameAnUnreadEnergyConfiguration(t *testing.T) {
	ts := energyRenameRig(t, wsErrorResponse{Code: "home_assistant_error", Message: "not ready"})
	out, err := runPolicyCLI(t, ts.dir, "ref", "replace", "sensor.old", "sensor.new")
	if err == nil || !strings.Contains(err.Error(), "the energy configuration") ||
		!strings.Contains(err.Error(), "not ready") || !strings.Contains(err.Error(), "--allow-partial") {
		t.Fatalf("an unread energy configuration must refuse ref replace, got %v\n%s", err, out)
	}
	if n := ts.companionWrites(); n != 0 {
		t.Fatalf("the companion was asked to write %d time(s) before the refusal", n)
	}

	const said = "partial sweep: the energy configuration could not be read"
	for _, args := range [][]string{
		{"ref", "replace", "sensor.old", "sensor.new", "--allow-partial"},
		{"ref", "replace", "sensor.old", "sensor.new", "--allow-partial", "--confirm"},
		{"ent", "rename", "sensor.old", "sensor.new", "--allow-partial", "--confirm"},
	} {
		out, err = runPolicyCLI(t, ts.dir, args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		if !strings.Contains(out, said) || !strings.Contains(out, "not ready") {
			t.Errorf("%v does not name the unread energy configuration:\n%s", args, out)
		}
	}

	out, err = runPolicyCLI(t, ts.dir, "ent", "rename", "sensor.old", "sensor.new", "--allow-partial", "--json")
	if err != nil {
		t.Fatalf("ent rename --allow-partial --json: %v\n%s", err, out)
	}
	obj, _ := assertValidJSON(t, out).(map[string]any)
	details, _ := obj["details"].(map[string]any)
	if u, _ := details["unread"].(string); !strings.Contains(u, "energy configuration: ") || !strings.Contains(u, "not ready") {
		t.Errorf("the rename preview's unread = %q, want the energy configuration and why", u)
	}
	out, err = runPolicyCLI(t, ts.dir, "ref", "replace", "sensor.old", "sensor.new", "--allow-partial", "--json")
	if err != nil {
		t.Fatalf("ref replace --allow-partial --json: %v\n%s", err, out)
	}
	obj, _ = assertValidJSON(t, out).(map[string]any)
	details, _ = obj["details"].(map[string]any)
	if u, _ := details["unread"].(string); !strings.Contains(u, "energy configuration: ") || !strings.Contains(u, "not ready") {
		t.Errorf("the ref replace preview's unread = %q, want the energy configuration and why", u)
	}
}
