//go:build companion

package companiontest

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// `device delete` and the references to what it removes (#197, D-255).
//
// This tier's HA does not load kitchen_sink (the devdelete fixture keeps it to
// a rig of its own: it raises repairs, starts a reauth flow and inserts
// statistics), and none of the integrations its onboarding sets up (sun, met,
// radio_browser, …) can remove a single device. So the device here is a scrape
// sensor's: scrape sets up from a config flow without hardware (it scrapes
// HA's own front page), its config entry says supports_remove_device, and its
// removal hook refuses a device whose sensor still exists. That is enough for
// what this tier is for — the config-file half of the search through the real
// companion: the reference blocks the preview and the confirmed run, and
// --force-refs gets past it to Home Assistant, whose veto then reaches the
// caller verbatim. That the remove itself goes through after --force-refs is
// proven against kitchen_sink in the integration tier
// (TestDeviceDeleteBlockedByADashboardReference).
// ============================================================================

// scrapeDevice creates a scrape config entry with one sensor and returns its
// device id and the sensor's entity id; the entry is deleted on cleanup.
func scrapeDevice(t *testing.T) (deviceID, entityID string) {
	t.Helper()
	start := w1FlowStep(t, "/api/config/config_entries/flow", map[string]any{"handler": "scrape", "show_advanced_options": false})
	flowID, _ := start["flow_id"].(string)
	if flowID == "" {
		t.Fatalf("fixture: scrape flow did not start: %v", start)
	}
	done := w1FlowStep(t, "/api/config/config_entries/flow/"+flowID, map[string]any{
		"resource": "http://localhost:8123/", "method": "GET", "auth": map[string]any{}, "additional": map[string]any{},
	})
	result, _ := done["result"].(map[string]any)
	entryID, _ := result["entry_id"].(string)
	if done["type"] != "create_entry" || entryID == "" {
		t.Fatalf("fixture: scrape flow did not create an entry: %v", done)
	}
	t.Cleanup(func() { w1HARest(t, http.MethodDelete, "/api/config/config_entries/entry/"+entryID, nil) })
	next, _ := done["next_flow"].([]any)
	if len(next) != 2 {
		t.Fatalf("fixture: the scrape entry started no sensor subentry flow: %v", done)
	}
	subFlow, _ := next[1].(string)
	sub := w1FlowStep(t, "/api/config/config_entries/subentries/flow/"+subFlow, map[string]any{
		"name": "PG Devrefs Page", "select": "title", "index": 0, "additional": map[string]any{},
	})
	if sub["type"] != "create_entry" {
		t.Fatalf("fixture: the scrape sensor subentry was not created: %v", sub)
	}

	deadline := time.Now().Add(60 * time.Second)
	for {
		var rows []struct {
			EntityID      string `json:"entity_id"`
			DeviceID      string `json:"device_id"`
			ConfigEntryID string `json:"config_entry_id"`
		}
		if err := json.Unmarshal(haWSCommand(t, "config/entity_registry/list", nil), &rows); err != nil {
			t.Fatalf("fixture: entity registry: %v", err)
		}
		for _, r := range rows {
			if r.ConfigEntryID == entryID && r.DeviceID != "" {
				return r.DeviceID, r.EntityID
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("fixture: the scrape entry %s never registered a sensor on a device", entryID)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// deviceOfDomain returns a device whose config entry belongs to domain.
func deviceOfDomain(t *testing.T, domain string) string {
	t.Helper()
	var entries []struct {
		EntryID string `json:"entry_id"`
		Domain  string `json:"domain"`
	}
	_, raw := w1HARest(t, http.MethodGet, "/api/config/config_entries/entry", nil)
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("fixture: config entries: %v", err)
	}
	ids := map[string]bool{}
	for _, e := range entries {
		if e.Domain == domain {
			ids[e.EntryID] = true
		}
	}
	var devices []struct {
		ID            string `json:"id"`
		ConfigEntryID string `json:"config_entry_id"`
	}
	if err := json.Unmarshal(haWSCommand(t, "config/device_registry/list", nil), &devices); err != nil {
		t.Fatalf("fixture: device registry: %v", err)
	}
	for _, d := range devices {
		if ids[d.ConfigEntryID] {
			return d.ID
		}
	}
	t.Fatalf("fixture: the tier's HA has no %s device", domain)
	return ""
}

// TestE2EDeviceDeleteBlockedByAReference — D-255 through the real companion:
// an automation that names the sensor of a removable device blocks `device
// delete` in the preview and the confirmed run, naming automations.yaml;
// --force-refs passes the check (the preview counts the reference, the
// confirmed run reaches HA and reports scrape's veto verbatim). A device its
// integration cannot remove at all (sun) is refused for that, and its
// referenced entity is never mentioned: the integration comes first.
func TestE2EDeviceDeleteBlockedByAReference(t *testing.T) {
	deviceID, entityID := scrapeDevice(t)
	const autoID = "e2e_devdel_referrer"
	content := "id: " + autoID + "\nalias: E2E Devdel Referrer\nmode: single\n" +
		"triggers:\n  - trigger: state\n    entity_id: " + entityID + "\nactions:\n  - delay: \"00:00:01\"\n"
	if out, err := runHactlE2E(t, "auto", "create", "--confirm", "-f", writeTempYAML(t, autoID+".yaml", content)); err != nil {
		t.Fatalf("auto create: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = runHactlE2E(t, "auto", "delete", "--confirm", autoID) })

	for _, extra := range [][]string{nil, {"--confirm"}} {
		args := append([]string{"device", "delete", deviceID, "--ignore-idle"}, extra...)
		out, err := runHactlE2E(t, args...)
		t.Logf("%v (referenced), err=%v:\n%s", args, err, out)
		if err == nil || !strings.Contains(out, "still referenced") || !strings.Contains(out, entityID+" in 1 place(s) (automations.yaml") ||
			!strings.Contains(out, "--force-refs") {
			t.Errorf("%v: a referenced device was not blocked: %v\n%s", args, err, out)
		}
	}
	if !registryHas(t, entityID) {
		t.Fatalf("%s left the registry although the delete was blocked", entityID)
	}

	out, err := runHactlE2E(t, "device", "delete", deviceID, "--ignore-idle", "--force-refs", "--json")
	if err != nil || !strings.Contains(out, `"references": "1 found in the config files, esphome/, the helpers' options, the energy configuration`) {
		t.Errorf("--force-refs preview: %v\n%s", err, out)
	}
	out, err = runHactlE2E(t, "device", "delete", deviceID, "--ignore-idle", "--force-refs", "--confirm")
	t.Logf("--force-refs --confirm, err=%v:\n%s", err, out)
	if err == nil || !strings.Contains(out, "Failed to remove device entry, rejected by integration") || !strings.Contains(out, "nothing was removed") {
		t.Errorf("--force-refs --confirm: want scrape's veto verbatim, got %v\n%s", err, out)
	}
	if !registryHas(t, entityID) {
		t.Errorf("%s left the registry although scrape vetoed the remove", entityID)
	}

	// The integration first: sun cannot remove its device, so a reference
	// to its entity is not what the caller is told about.
	const sunEntity = "sensor.sun_next_dawn"
	const sunAuto = "e2e_devdel_sun_referrer"
	sunContent := "id: " + sunAuto + "\nalias: E2E Devdel Sun Referrer\nmode: single\n" +
		"triggers:\n  - trigger: state\n    entity_id: " + sunEntity + "\nactions:\n  - delay: \"00:00:01\"\n"
	if sunOut, sunErr := runHactlE2E(t, "auto", "create", "--confirm", "-f", writeTempYAML(t, sunAuto+".yaml", sunContent)); sunErr != nil {
		t.Fatalf("auto create: %v\n%s", sunErr, sunOut)
	}
	t.Cleanup(func() { _, _ = runHactlE2E(t, "auto", "delete", "--confirm", sunAuto) })
	out, err = runHactlE2E(t, "device", "delete", deviceOfDomain(t, "sun"), "--ignore-idle")
	if err == nil || !strings.Contains(out, "Config entry does not support device removal") || strings.Contains(out, "referenced") {
		t.Errorf("sun device: want the integration's refusal and no reference, got %v\n%s", err, out)
	}
}
