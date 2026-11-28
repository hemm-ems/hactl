package haapi

import (
	"encoding/json"
	"testing"
)

// TestDeviceRegistryEntryCarriesItsConfigEntry — D-250: a device row as
// TestOracleDeviceRemove read it from 2026.10.4, 2026.11.2 and the dev
// image (kitchen_sink's outlet, trimmed to the keys that matter) decodes into
// the fields `device delete` plans from. HA sends null for "none"; that
// decodes to "".
func TestDeviceRegistryEntryCarriesItsConfigEntry(t *testing.T) {
	row := `{"id":"d_outlet","name":"Outlet 1","area_id":null,"labels":[],
		"config_entries":["01KS"],"config_entries_subentries":{"01KS":[null]},
		"config_entry_id":"01KS","config_subentry_id":null,
		"parent_device_id":"d_strip","disabled_by":"config_entry"}`
	var d DeviceRegistryEntry
	if err := json.Unmarshal([]byte(row), &d); err != nil {
		t.Fatal(err)
	}
	if d.ConfigEntryID != "01KS" || d.ConfigSubentryID != "" || d.ParentDeviceID != "d_strip" ||
		d.ViaDeviceID != "" || d.DisabledBy != "config_entry" {
		t.Errorf("decoded %+v", d)
	}
	var e EntityRegistryEntry
	if err := json.Unmarshal([]byte(`{"entity_id":"switch.x","device_id":"d_outlet","config_entry_id":"01KS","config_subentry_id":"SUB"}`), &e); err != nil {
		t.Fatal(err)
	}
	if e.ConfigSubentryID != "SUB" || e.ConfigEntryID != "01KS" {
		t.Errorf("entity decoded %+v", e)
	}
}
