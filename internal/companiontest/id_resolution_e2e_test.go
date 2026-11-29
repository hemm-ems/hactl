//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// The #227 / #220 half of D-295 and D-296, against a real companion: scripts
// and template entities are addressed by every name the manual's identifier
// claims list, not only by the companion's config key.

// TestE2EScriptByEntityIDCLI (D-295, #227) — `script cat script.<key>` was a
// 404 because the companion was asked for a script keyed "script.<key>"; and a
// script whose entity_id was renamed in the UI was unreachable by its new name.
func TestE2EScriptByEntityIDCLI(t *testing.T) {
	out, err := runHactlE2E(t, "script", "cat", "script.seeded_test_script")
	if err != nil || !strings.Contains(out, "Seeded Test Script") {
		t.Fatalf("script cat script.seeded_test_script: %v\n%s", err, out)
	}

	const key = "e2e_idres_script"
	f := writeTempYAML(t, key+".yaml", key+":\n  alias: E2E IDRes Script\n  sequence:\n    - delay: \"00:00:01\"\n")
	if cOut, cErr := runHactlE2E(t, "script", "create", "--confirm", "-f", f); cErr != nil {
		t.Fatalf("script create --confirm: %v\n%s", cErr, cOut)
	}
	t.Cleanup(func() {
		_, _ = testClient.DeleteScriptDef(context.Background(), key)
		dropRegistryRowIfAny("script.e2e_idres_renamed")
	})
	waitForHAState(t, "script."+key)
	renameEntityID(t, "script."+key, "script.e2e_idres_renamed")

	for _, ref := range []string{"script.e2e_idres_renamed", "e2e_idres_renamed", "script." + key, key} {
		got, catErr := runHactlE2E(t, "script", "cat", ref)
		if catErr != nil || !strings.Contains(got, "E2E IDRes Script") {
			t.Errorf("script cat %s: %v\n%s", ref, catErr, got)
		}
	}
	out, err = runHactlE2E(t, "script", "show", "script.e2e_idres_renamed")
	if err != nil || !strings.Contains(out, "script.e2e_idres_renamed") {
		t.Errorf("script show by the renamed entity_id: %v\n%s", err, out)
	}
	// The write preview names the config key it will delete and the entity
	// the reference resolved to.
	out, err = runHactlE2E(t, "script", "delete", "script.e2e_idres_renamed")
	if err != nil || !strings.Contains(out, key) || !strings.Contains(out, "entity_id: script.e2e_idres_renamed") {
		t.Errorf("script delete preview by the renamed entity_id: %v\n%s", err, out)
	}
	out, err = runHactlE2E(t, "script", "delete", "e2e_idres_renamed", "--confirm")
	if err != nil {
		t.Fatalf("script delete --confirm by the renamed object id: %v\n%s", err, out)
	}
	if _, err := testClient.GetScriptDef(context.Background(), key); err == nil {
		t.Errorf("script delete --confirm left %s in scripts.yaml", key)
	}
}

// TestE2ETplByEntityIDCLI (D-296, #220) — `tpl delete <entity_id>` used to be
// a 404 because the entity_id was sent as a unique_id.
func TestE2ETplByEntityIDCLI(t *testing.T) {
	waitForHAState(t, "sensor.seeded_test_sensor")
	out, err := runHactlE2E(t, "tpl", "delete", "sensor.seeded_test_sensor")
	if err != nil {
		t.Fatalf("tpl delete preview by entity_id: %v\n%s", err, out)
	}
	if !strings.Contains(out, "unique_id: seeded_test_sensor") || !strings.Contains(out, "sensor.seeded_test_sensor") {
		t.Errorf("the preview does not name the unique_id it resolved to and the entity:\n%s", out)
	}
	if strings.Contains(out, "deleted") {
		t.Fatalf("a preview deleted the seeded template:\n%s", out)
	}
	out, err = runHactlE2E(t, "tpl", "cat", "sensor.seeded_test_sensor")
	if err != nil || !strings.Contains(out, "Seeded Test Sensor") {
		t.Errorf("tpl cat by entity_id: %v\n%s", err, out)
	}
}

// TestE2ETplUIHelperPointerCLI (D-296, #220) — a template helper made in the
// UI is no template file entry; tpl points at the command that owns it.
func TestE2ETplUIHelperPointerCLI(t *testing.T) {
	entryID := createUITemplateHelper(t, "E2E IDRes Helper")
	t.Cleanup(func() { w1HARest(t, http.MethodDelete, "/api/config/config_entries/entry/"+entryID, nil) })
	waitForHAState(t, "sensor.e2e_idres_helper")

	for _, verb := range []string{"delete", "cat"} {
		out, err := runHactlE2E(t, "tpl", verb, "sensor.e2e_idres_helper")
		if err == nil {
			t.Errorf("tpl %s on a UI helper succeeded:\n%s", verb, out)
			continue
		}
		if !strings.Contains(out, "hactl config delete "+entryID) {
			t.Errorf("tpl %s on a UI helper does not point at 'hactl config delete %s':\n%s", verb, entryID, out)
		}
	}
	// The pointer is runnable: the helper is still there for it to act on.
	if out, err := runHactlE2E(t, "config", "show", entryID); err != nil {
		t.Errorf("hactl config show %s: %v\n%s", entryID, err, out)
	}
}

// createUITemplateHelper makes a template sensor helper through HA's config
// flow — the UI's path — and returns its config entry id.
func createUITemplateHelper(t *testing.T, name string) string {
	t.Helper()
	_, b := huntHTTP(t, http.MethodPost, "/api/config/config_entries/flow", map[string]any{"handler": "template"})
	var flow struct {
		FlowID string `json:"flow_id"`
		Type   string `json:"type"`
		Result struct {
			EntryID string `json:"entry_id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(b, &flow); err != nil || flow.FlowID == "" {
		t.Fatalf("template flow start: %s", b)
	}
	huntHTTP(t, http.MethodPost, "/api/config/config_entries/flow/"+flow.FlowID, map[string]any{"next_step_id": "sensor"})
	_, b = huntHTTP(t, http.MethodPost, "/api/config/config_entries/flow/"+flow.FlowID,
		map[string]any{"name": name, "state": "{{ 7 }}"})
	if err := json.Unmarshal(b, &flow); err != nil || flow.Type != "create_entry" || flow.Result.EntryID == "" {
		t.Fatalf("template helper flow: %s", b)
	}
	return flow.Result.EntryID
}

// renameEntityID renames an entity_id the way the entity settings dialog does
// and waits for HA to serve the new state.
func renameEntityID(t *testing.T, from, to string) {
	t.Helper()
	ws := haapi.NewWSClient(haURL, haToken)
	ctx := context.Background()
	if err := ws.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	if err := ws.EntityRegistryUpdate(ctx, from, map[string]any{"new_entity_id": to}); err != nil {
		t.Fatalf("renaming %s to %s: %v", from, to, err)
	}
	for range 40 {
		if _, _, ok := haStateOf(t, to); ok {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("%s never appeared after the rename", to)
}

// dropRegistryRowIfAny drops a row a failed run left behind. Unlike
// removeRegistryEntry an absent row is the expected case: a passing run's
// `script delete --confirm` already removed it.
func dropRegistryRowIfAny(entityID string) {
	ws := haapi.NewWSClient(haURL, haToken)
	ctx := context.Background()
	if err := ws.Connect(ctx); err != nil {
		return
	}
	defer func() { _ = ws.Close() }()
	_ = ws.EntityRegistryRemove(ctx, entityID)
}
