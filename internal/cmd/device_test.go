package cmd

import (
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
)

func TestFilterDevices_NameMatchesNameByUser(t *testing.T) {
	devices := []haapi.DeviceRegistryEntry{
		{ID: "dev1", Name: "shellydimmer2-EC64C9C67219", NameByUser: "Gemütliches Licht"},
		{ID: "dev2", Name: "Schlafzimmerlicht"},
	}
	rc := regFixture{devices: devices}.rc()

	flagDeviceName = "Gemüt"
	defer func() { flagDeviceName = "" }()

	result := filterDevices(devices, rc)
	if len(result) != 1 {
		t.Fatalf("filterDevices matched %d devices, want 1", len(result))
	}
	if result[0].ID != "dev1" {
		t.Errorf("matched device = %q, want dev1", result[0].ID)
	}
}

func TestFilterDevices_NameFallsBackToRegistryName(t *testing.T) {
	devices := []haapi.DeviceRegistryEntry{
		{ID: "dev1", Name: "shellydimmer2-EC64C9C67219", NameByUser: "Gemütliches Licht"},
		{ID: "dev2", Name: "Schlafzimmerlicht"},
	}
	rc := regFixture{devices: devices}.rc()

	flagDeviceName = "Schlaf"
	defer func() { flagDeviceName = "" }()

	result := filterDevices(devices, rc)
	if len(result) != 1 {
		t.Fatalf("filterDevices matched %d devices, want 1", len(result))
	}
	if result[0].ID != "dev2" {
		t.Errorf("matched device = %q, want dev2", result[0].ID)
	}
}

func TestFilterDevices_NameNoMatch(t *testing.T) {
	devices := []haapi.DeviceRegistryEntry{
		{ID: "dev1", Name: "shellydimmer2-EC64C9C67219", NameByUser: "Gemütliches Licht"},
	}
	rc := regFixture{devices: devices}.rc()

	flagDeviceName = "nonexistent"
	defer func() { flagDeviceName = "" }()

	result := filterDevices(devices, rc)
	if len(result) != 0 {
		t.Fatalf("filterDevices matched %d devices, want 0", len(result))
	}
}

func TestDeviceUserFacingName(t *testing.T) {
	tests := []struct {
		name string
		d    haapi.DeviceRegistryEntry
		want string
	}{
		{"prefers name_by_user", haapi.DeviceRegistryEntry{Name: "tech-id", NameByUser: "Friendly Name"}, "Friendly Name"},
		{"falls back to name", haapi.DeviceRegistryEntry{Name: "tech-id"}, "tech-id"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := deviceUserFacingName(tt.d); got != tt.want {
				t.Errorf("deviceUserFacingName() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestDeviceMatchesPattern_IgnoresCase — INVERTED, and named for what it now
// asserts.
//
// This test used to require `deviceMatchesPattern(d, "heat")` to be FALSE for a
// device named "Heat Pump", on the reasoning that `device ls --pattern` was
// "the sole case-INsensitive outlier" and should match `ent ls --pattern`. That
// harmonised toward the sibling with no stake in the answer: entity ids are
// always lowercase, so case cannot bite there, while device names are carried
// exactly as a human typed them. The three filters beside --pattern in
// filterDevices ignore case, so the command disagreed with itself, and
// `--pattern wozi` answered "no devices" to a question with eight answers.
//
// The old expectation being wrong is the finding.
func TestDeviceMatchesPattern_IgnoresCase(t *testing.T) {
	d := haapi.DeviceRegistryEntry{ID: "dev1", Name: "Heat Pump"}

	for _, pattern := range []string{"Heat", "heat", "HEAT", "hEaT"} {
		if !deviceMatchesPattern(d, pattern) {
			t.Errorf("deviceMatchesPattern(%+v, %q) = false, want true — case must not decide whether a device is findable", d, pattern)
		}
	}
	if deviceMatchesPattern(d, "cool") {
		t.Errorf("deviceMatchesPattern(%+v, \"cool\") = true, want false", d)
	}
}

// TestDeviceMatchesPattern_MatchesEitherNameADeviceCarries — a renamed device
// has two names and HA keeps both, so a search matches either.
//
// This test used to say the opposite: that matching the raw Name "would be the
// same defect one flag over". Reproducing finding #30 against a real instance
// showed the reasoning had it backwards. `--name Pendelleuchte` (the override)
// found the lamp and `--name Yeelight10` — the name the integration gave it,
// the one in every log line and on the device itself — found nothing. Honouring
// name_by_user was never supposed to mean forgetting the other name; it meant
// not IGNORING the override, which the listing was doing at the same time.
func TestDeviceMatchesPattern_MatchesEitherNameADeviceCarries(t *testing.T) {
	d := haapi.DeviceRegistryEntry{ID: "dev1", Name: "0x00158d0004d2b1", NameByUser: "Wozi Tv"}

	if !deviceMatchesPattern(d, "wozi") {
		t.Errorf("deviceMatchesPattern(%+v, \"wozi\") = false — the name on screen must match", d)
	}
	if !deviceMatchesPattern(d, "00158d") {
		t.Errorf("deviceMatchesPattern(%+v, \"00158d\") = false — a renamed device is still reachable "+
			"by the name the integration gave it", d)
	}
	if deviceMatchesPattern(d, "kitchen") {
		t.Errorf("deviceMatchesPattern(%+v, \"kitchen\") = true — matched a name it does not carry", d)
	}
}

// TestDeviceHasLabel_SubstringMatchesEnt mirrors ent.go's
// TestFilterEntitiesByLabel_MatchesPerLabelNotJoinedString /
// TestLabelExistsInRegistry_AgreesWithFilter: device ls --label and ent ls
// --label must apply the identical matchingLabelIDs rule.
func TestDeviceHasLabel_SubstringMatchesEnt(t *testing.T) {
	d := haapi.DeviceRegistryEntry{ID: "dev_heat", Labels: []string{"heat_pump"}}
	rc := regFixture{
		labelByID: map[string]haapi.LabelEntry{
			"heat_pump": {LabelID: "heat_pump", Name: "Heat Pump"},
		},
	}.rc()

	if !deviceHasLabel(d, rc, "heat") {
		t.Errorf(`deviceHasLabel(%+v, "heat") = false, want true (substring of the label name)`, d)
	}
	if deviceHasLabel(d, rc, "cool") {
		t.Errorf(`deviceHasLabel(%+v, "cool") = true, want false`, d)
	}
}

// TestRegistryEntityAreaName_DeviceFallback is the site-4 unit regression:
// the `device show` entity table had its own hand-rolled area lookup, a
// second copy of the same missing-fallback bug fixed in label.go. The table
// now reads the shared context's areaName (registry.Index, D-392).
func TestRegistryEntityAreaName_DeviceFallback(t *testing.T) {
	inherited := haapi.EntityRegistryEntry{EntityID: "sensor.inherited", DeviceID: "dev1"}
	override := haapi.EntityRegistryEntry{EntityID: "sensor.override", DeviceID: "dev1", AreaID: "bedroom"}
	orphan := haapi.EntityRegistryEntry{EntityID: "sensor.orphan"}
	rc := regFixture{
		entityByID: map[string]haapi.EntityRegistryEntry{
			inherited.EntityID: inherited, override.EntityID: override, orphan.EntityID: orphan,
		},
		areaByID: map[string]haapi.AreaEntry{
			"kitchen": {AreaID: "kitchen", Name: "Kitchen"},
			"bedroom": {AreaID: "bedroom", Name: "Bedroom"},
		},
		deviceByID: map[string]haapi.DeviceRegistryEntry{
			"dev1": {ID: "dev1", AreaID: "kitchen"},
		},
	}.rc()

	rows := deviceEntityRows([]haapi.EntityRegistryEntry{inherited, override, orphan}, rc)
	if got := rows[0][2]; got != "Kitchen" {
		t.Errorf("area of inherited = %q, want Kitchen (inherited from dev1)", got)
	}
	if got := rows[1][2]; got != "Bedroom" {
		t.Errorf("area of override = %q, want Bedroom (entity's own area beats its device's)", got)
	}
	if got := rows[2][2]; got != "" {
		t.Errorf("area of orphan = %q, want empty (no area, no device)", got)
	}
}
