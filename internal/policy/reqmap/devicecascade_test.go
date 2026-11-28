package reqmap_test

import (
	"slices"
	"testing"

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
