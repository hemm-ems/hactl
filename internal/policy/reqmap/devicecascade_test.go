package reqmap_test

import (
	"slices"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// TestDeviceRemoveCascade — D-252, written from what TestOracleDeviceRemove
// saw HA do: the device and its child devices go; an entity on either goes
// when its config entry and subentry are its device's; every other entity on
// them is detached (HA keeps it with device_id null); nothing on an unrelated
// device is touched. Without registries only the device itself is known.
func TestDeviceRemoveCascade(t *testing.T) {
	for _, tc := range []struct {
		device                      string
		devices, entities, detached []string
	}{
		{"strip", []string{"strip", "outlet1"}, []string{"switch.strip", "switch.outlet1"}, []string{"sensor.attached", "sensor.other_sub"}},
		// A child alone leaves its parent (oracle step 5).
		{"outlet1", []string{"outlet1"}, []string{"switch.outlet1"}, nil},
		{"lamp", []string{"lamp"}, []string{"light.elsewhere"}, nil},
		// A device the registry does not hold: HA answers "Unknown device"; the
		// plan is the device alone.
		{"nosuch", []string{"nosuch"}, nil, nil},
	} {
		got := reqmap.DeviceRemoveCascade(deviceRemoveRegistries, tc.device)
		if !slices.Equal(got.Devices, tc.devices) || !slices.Equal(got.Entities, tc.entities) || !slices.Equal(got.Detached, tc.detached) {
			t.Errorf("%s: got %+v, want devices %v entities %v detached %v", tc.device, got, tc.devices, tc.entities, tc.detached)
		}
	}
	if got := reqmap.DeviceRemoveCascade(nil, "strip"); !slices.Equal(got.Devices, []string{"strip"}) || got.Entities != nil || got.Detached != nil {
		t.Errorf("no registries: got %+v, want the device alone", got)
	}
}

// TestConfigEntryRemoveCascade — D-286, from what TestOracleConfigEntryDelete
// saw HA do: the entry's devices and their children go, every entity of the
// entry goes (on a device or not), and another entry's entity on a removed
// device is detached. A pre-2026.10 row without config_entry_id goes only when
// the entry is its last; a device of another owner is untouched although a
// helper of this entry sits on it.
func TestConfigEntryRemoveCascade(t *testing.T) {
	reg := &reqmap.Registries{
		Devices: []haapi.DeviceRegistryEntry{
			{ID: "hub", ConfigEntryID: "ks", ConfigEntries: []string{"ks"}},
			{ID: "outlet", ConfigEntryID: "ks", ParentDeviceID: "hub"},
			{ID: "child_other", ConfigEntryID: "other", ParentDeviceID: "hub"},
			{ID: "lamp", ConfigEntryID: "demo", ConfigEntries: []string{"demo"}},
			{ID: "old_only", ConfigEntries: []string{"ks"}},
			{ID: "old_shared", ConfigEntries: []string{"ks", "demo"}},
		},
		Entities: []haapi.EntityRegistryEntry{
			{EntityID: "switch.hub", DeviceID: "hub", ConfigEntryID: "ks"},
			{EntityID: "sensor.tpl_on_hub", DeviceID: "hub", ConfigEntryID: "tpl"},
			{EntityID: "sensor.ks_loose", ConfigEntryID: "ks"},
			{EntityID: "sensor.ks_on_lamp", DeviceID: "lamp", ConfigEntryID: "ks"},
			{EntityID: "light.lamp", DeviceID: "lamp", ConfigEntryID: "demo"},
			{EntityID: "sensor.other_child", DeviceID: "child_other", ConfigEntryID: "other"},
		},
	}
	got := reqmap.ConfigEntryRemoveCascade(reg, "ks")
	if want := []string{"hub", "outlet", "old_only", "child_other"}; !slices.Equal(got.Devices, want) {
		t.Errorf("devices = %v, want %v", got.Devices, want)
	}
	if want := []string{"switch.hub", "sensor.ks_loose", "sensor.ks_on_lamp", "sensor.other_child"}; !slices.Equal(got.Entities, want) {
		t.Errorf("entities = %v, want %v", got.Entities, want)
	}
	if want := []string{"sensor.tpl_on_hub"}; !slices.Equal(got.Detached, want) {
		t.Errorf("detached = %v, want %v", got.Detached, want)
	}
	if got := reqmap.ConfigEntryRemoveCascade(nil, "ks"); got.Devices != nil || got.Entities != nil {
		t.Errorf("no registries: %+v", got)
	}
}
