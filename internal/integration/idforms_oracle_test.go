//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/hatest"
)

// Fixture `idforms`: two automations, two scripts, a template sensor and a
// template block with a unique_id of its own (testdata/fixtures/idforms).

// idformsRig is one instance on the idforms fixture.
type idformsRig struct {
	t    *testing.T
	inst *hatest.Instance
	ws   *haapi.WSClient
	rest *deviceOracle // its rest() is the plain REST helper
}

func startIDForms(t *testing.T) *idformsRig {
	t.Helper()
	inst := hatest.Start(t, hatest.WithFixture("idforms"))
	waitForRunning(t, inst)
	return &idformsRig{t: t, inst: inst, ws: oracleWS(t, inst), rest: &deviceOracle{t: t, inst: inst}}
}

// row returns the registry row of entityID, failing when there is none.
func (r *idformsRig) row(entityID string) haapi.EntityRegistryEntry {
	r.t.Helper()
	entries, err := r.ws.EntityRegistryList(context.Background())
	if err != nil {
		r.t.Fatalf("registry: %v", err)
	}
	for _, e := range entries {
		if e.EntityID == entityID {
			return e
		}
	}
	r.t.Fatalf("no registry row for %s", entityID)
	return haapi.EntityRegistryEntry{}
}

func (r *idformsRig) hasRow(entityID string) bool {
	r.t.Helper()
	entries, err := r.ws.EntityRegistryList(context.Background())
	if err != nil {
		r.t.Fatalf("registry: %v", err)
	}
	for _, e := range entries {
		if e.EntityID == entityID {
			return true
		}
	}
	return false
}

func (r *idformsRig) stateCode(entityID string) int {
	r.t.Helper()
	code, _ := r.rest.rest(http.MethodGet, "/api/states/"+entityID, nil)
	return code
}

func (r *idformsRig) friendlyName(entityID string) string {
	r.t.Helper()
	code, b := r.rest.rest(http.MethodGet, "/api/states/"+entityID, nil)
	if code != http.StatusOK {
		r.t.Fatalf("state %s: %d %s", entityID, code, b)
	}
	var st struct {
		Attributes struct {
			FriendlyName string `json:"friendly_name"`
		} `json:"attributes"`
	}
	_ = json.Unmarshal(b, &st)
	return st.Attributes.FriendlyName
}

// renameScriptEntity renames script.idf_script_key's entity_id in the UI's
// way (entity registry new_entity_id) and waits for the new state.
func (r *idformsRig) renameScriptEntity() {
	r.t.Helper()
	if err := r.ws.EntityRegistryUpdate(context.Background(), "script.idf_script_key",
		map[string]any{"new_entity_id": "script.idf_script_renamed"}); err != nil {
		r.t.Fatalf("rename script entity: %v", err)
	}
	waitFor(r.t, func() bool { return r.stateCode("script.idf_script_renamed") == http.StatusOK })
}

// renameAutomations renames one automation in the registry (the entity
// settings dialog) and the other in the automation editor (its alias).
func (r *idformsRig) renameAutomations() {
	r.t.Helper()
	if err := r.ws.EntityRegistryUpdate(context.Background(), "automation.idf_auto_alias",
		map[string]any{"name": "IDF Registry Name"}); err != nil {
		r.t.Fatalf("registry name: %v", err)
	}
	waitFor(r.t, func() bool { return r.friendlyName("automation.idf_auto_alias") == "IDF Registry Name" })
	code, b := r.rest.rest(http.MethodPost, "/api/config/automation/config/idf_auto_cfg2", map[string]any{
		"id": "idf_auto_cfg2", "alias": "IDF Auto Edited", "mode": "single",
		"triggers": []any{map[string]any{"trigger": "time", "at": "04:00:00"}},
		"actions":  []any{map[string]any{"delay": "00:00:01"}},
	})
	if code != http.StatusOK {
		r.t.Fatalf("editor rename: %d %s", code, b)
	}
	waitFor(r.t, func() bool { return r.friendlyName("automation.idf_auto_other") == "IDF Auto Edited" })
}

// TestOracleIdentifierForms (D-295, D-296, D-297) — what Home Assistant holds
// for every name a script, a template entity and an automation is addressed by.
func TestOracleIdentifierForms(t *testing.T) {
	r := startIDForms(t)
	ctx := context.Background()

	{ // script — sequential, not a subtest: the rig fails through the parent t
		row := r.row("script.idf_script_key")
		if row.Platform != "script" || row.UniqueID != "idf_script_key" || row.OrigName != "IDF Script Alias" {
			t.Fatalf("a YAML script's row: platform=%q unique_id=%q original_name=%q, want script / the config key / the alias",
				row.Platform, row.UniqueID, row.OrigName)
		}
		r.renameScriptEntity()
		if renamed := r.row("script.idf_script_renamed"); renamed.UniqueID != "idf_script_key" {
			t.Errorf("after new_entity_id the row's unique_id is %q, want the config key kept", renamed.UniqueID)
		}
		if code := r.stateCode("script.idf_script_key"); code != http.StatusNotFound {
			t.Errorf("the old entity_id answers %d, want 404", code)
		}
		if _, err := haapi.New(r.inst.URL(), r.inst.Token()).CallService(ctx, "script", "turn_on",
			map[string]any{"entity_id": "script.idf_script_renamed"}); err != nil {
			t.Fatalf("run the renamed script: %v", err)
		}
		waitForScriptTrace(t, r.inst, "idf_script_key")
		traces, err := r.ws.TraceList(ctx, "script")
		if err != nil {
			t.Fatal(err)
		}
		if len(traces["script.idf_script_renamed"]) != 0 {
			t.Errorf("HA filed traces under the renamed entity_id too: %v", traces)
		}
	}

	{ // template — sequential, not a subtest: the rig fails through the parent t
		plain := r.row("sensor.idf_tpl_plain")
		if plain.Platform != "template" || plain.UniqueID != "idf_tpl_plain" || plain.ConfigEntryID != "" {
			t.Errorf("a plain YAML template row: platform=%q unique_id=%q config_entry_id=%q", plain.Platform, plain.UniqueID, plain.ConfigEntryID)
		}
		inner := r.row("sensor.idf_tpl_inner")
		if inner.UniqueID != "idf_block-idf_tpl_inner" {
			t.Errorf("an entity of a block with a unique_id: registry unique_id %q, want idf_block-idf_tpl_inner (D-107)", inner.UniqueID)
		}
		entryID := r.createUITemplateHelper()
		helper := r.row("sensor.idf_ui_helper")
		if helper.Platform != "template" || helper.ConfigEntryID != entryID || helper.UniqueID != entryID {
			t.Errorf("a UI template helper's row: platform=%q config_entry_id=%q unique_id=%q, want template / %s / %s",
				helper.Platform, helper.ConfigEntryID, helper.UniqueID, entryID, entryID)
		}
	}

	{ // automation — sequential, not a subtest: the rig fails through the parent t
		if row := r.row("automation.idf_auto_alias"); row.UniqueID != "idf_auto_cfg" || row.OrigName != "IDF Auto Alias" {
			t.Fatalf("an automation's row: unique_id=%q original_name=%q", row.UniqueID, row.OrigName)
		}
		r.renameAutomations()
		// The registry rename: the state shows the new name, the stored
		// config and the registry's original_name keep the alias.
		code, b := r.rest.rest(http.MethodGet, "/api/config/automation/config/idf_auto_cfg", nil)
		if code != http.StatusOK || !strings.Contains(string(b), `"alias":"IDF Auto Alias"`) {
			t.Errorf("config after a registry rename: %d %s, want the alias kept", code, b)
		}
		if row := r.row("automation.idf_auto_alias"); row.OrigName != "IDF Auto Alias" || row.Name != "IDF Registry Name" {
			t.Errorf("after a registry rename: original_name=%q name=%q", row.OrigName, row.Name)
		}
		// The editor rename: the alias changes, original_name follows it, and
		// the entity_id stays.
		if row := r.row("automation.idf_auto_other"); row.OrigName != "IDF Auto Edited" {
			t.Errorf("after an editor rename original_name = %q, want IDF Auto Edited", row.OrigName)
		}
		if r.hasRow("automation.idf_auto_edited") {
			t.Error("an editor rename changed the entity_id")
		}
	}
}

// createUITemplateHelper creates "IDF UI Helper" through the template
// helper's config flow and returns its config entry id.
func (r *idformsRig) createUITemplateHelper() string {
	r.t.Helper()
	_, b := r.rest.rest(http.MethodPost, "/api/config/config_entries/flow", map[string]any{"handler": "template"})
	var flow struct {
		FlowID string `json:"flow_id"`
		Type   string `json:"type"`
		Result struct {
			EntryID string `json:"entry_id"`
		} `json:"result"`
	}
	_ = json.Unmarshal(b, &flow)
	r.rest.rest(http.MethodPost, "/api/config/config_entries/flow/"+flow.FlowID, map[string]any{"next_step_id": "sensor"})
	_, b = r.rest.rest(http.MethodPost, "/api/config/config_entries/flow/"+flow.FlowID,
		map[string]any{"name": "IDF UI Helper", "state": "{{ 3 }}"})
	if err := json.Unmarshal(b, &flow); err != nil || flow.Type != "create_entry" || flow.Result.EntryID == "" {
		r.t.Fatalf("template helper flow: %s", b)
	}
	waitFor(r.t, func() bool { return r.hasRow("sensor.idf_ui_helper") })
	return flow.Result.EntryID
}

// TestIdentifierFormsAfterUIRenames (D-295, D-297) — hactl's half: after the
// renames the oracle records, every documented form still names the object.
func TestIdentifierFormsAfterUIRenames(t *testing.T) {
	r := startIDForms(t)
	dir := r.inst.Dir()

	{ // script — sequential, not a subtest: the rig fails through the parent t
		r.renameScriptEntity()
		if _, err := runHactlDirErr(t, dir, "script", "run", "idf_script_renamed", "--confirm"); err != nil {
			t.Fatalf("script run by the renamed object id: %v", err)
		}
		waitForScriptTrace(t, r.inst, "idf_script_key")
		r.assertScriptLsCountsTheRenamedRun(dir)
		for _, ref := range []string{"idf_script_key", "script.idf_script_key", "script.idf_script_renamed", "idf_script_renamed", "IDF Script Alias"} {
			out, err := runHactlDirErr(t, dir, "script", "show", ref)
			if err != nil {
				t.Errorf("script show %q: %v\n%s", ref, err, out)
				continue
			}
			if !strings.Contains(out, "script.idf_script_renamed") || strings.Contains(out, "traces: none") || !strings.Contains(out, "trc:") {
				t.Errorf("script show %q: want the renamed entity and its trace (filed under the config key):\n%s", ref, out)
			}
			if !strings.Contains(out, "config key: idf_script_key\n") { // #237 (D-341)
				t.Errorf("script show %q: want the config key named, it differs from the object id:\n%s", ref, out)
			}
		}
		r.assertScriptShowJSONNamesTheConfigKey(dir)
		out, err := runHactlDirErr(t, dir, "script", "run", "script.idf_script_key")
		if err != nil || !strings.Contains(out, "script:    idf_script_key") || !strings.Contains(out, "entity_id: script.idf_script_renamed") {
			t.Errorf("script run preview by script.<key>: %v\n%s", err, out)
		}
		_, err = runHactlDirErr(t, dir, "script", "show", "idf_script_kye")
		if err == nil || !strings.Contains(err.Error(), `no script matches "idf_script_kye"`) || !strings.Contains(err.Error(), "did you mean") {
			t.Errorf("a typo: %v", err)
		}
	}

	{ // automation — sequential, not a subtest: the rig fails through the parent t
		r.renameAutomations()
		for ref, want := range map[string]string{
			"IDF Auto Alias":    "automation.idf_auto_alias", // the config alias after a registry rename (#208)
			"IDF Registry Name": "automation.idf_auto_alias",
			"idf_auto_cfg":      "automation.idf_auto_alias",
			"IDF Auto Edited":   "automation.idf_auto_other", // the editor's new alias
		} {
			out, err := runHactlDirErr(t, dir, "auto", "show", ref)
			if err != nil || !strings.HasPrefix(out, want+" ") {
				t.Errorf("auto show %q: %v\n%s, want %s", ref, err, out, want)
			}
		}
		// The alias the editor replaced exists nowhere any more: a clean
		// not-found, never the 404 of a guessed `automation.IDF Auto Other`.
		_, err := runHactlDirErr(t, dir, "auto", "show", "IDF Auto Other")
		if err == nil || !strings.Contains(err.Error(), `no automation matches "IDF Auto Other"`) || strings.Contains(err.Error(), "/api/states/automation.") {
			t.Errorf("auto show by the replaced alias: %v", err)
		}
	}
}

// assertScriptLsCountsTheRenamedRun (#236) — `script ls` reads a renamed
// script's traces under script.<config key>, where HA files them, so the run
// the caller just made is counted on the renamed row.
func (r *idformsRig) assertScriptLsCountsTheRenamedRun(dir string) {
	r.t.Helper()
	out, err := runHactlDirErr(r.t, dir, "script", "ls", "--json")
	if err != nil {
		r.t.Fatalf("script ls --json: %v\n%s", err, out)
	}
	var rows []map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &rows); jsonErr != nil {
		r.t.Fatalf("script ls --json is not an array: %v\n%s", jsonErr, out)
	}
	for _, row := range rows {
		if row["id"] != "idf_script_renamed" {
			continue
		}
		r.t.Logf("script ls row of the renamed script: %v", row)
		// The table's JSON carries the count as the cell's text.
		if n, convErr := strconv.Atoi(fmt.Sprint(row["runs_24h"])); convErr != nil || n < 1 {
			r.t.Errorf("script ls: runs_24h of the renamed script = %v, want >= 1 (its trace is filed under script.idf_script_key)", row["runs_24h"])
		}
		return
	}
	r.t.Errorf("script ls lists no row idf_script_renamed:\n%s", out)
}

// assertScriptShowJSONNamesTheConfigKey (#237, D-341) — `script show --json`
// of the renamed script carries config_key beside the unchanged object id.
func (r *idformsRig) assertScriptShowJSONNamesTheConfigKey(dir string) {
	t := r.t
	t.Helper()
	out, err := runHactlDirErr(t, dir, "script", "show", "idf_script_renamed", "--json")
	if err != nil {
		t.Errorf("script show --json: %v\n%s", err, out)
		return
	}
	var shown map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &shown); jsonErr != nil {
		t.Errorf("script show --json is not an object: %v\n%s", jsonErr, out)
		return
	}
	if shown["id"] != "idf_script_renamed" || shown["config_key"] != "idf_script_key" || shown["entity_id"] != "script.idf_script_renamed" {
		t.Errorf("script show --json: id %v, config_key %v, entity_id %v; want idf_script_renamed, idf_script_key, script.idf_script_renamed",
			shown["id"], shown["config_key"], shown["entity_id"])
	}
}
