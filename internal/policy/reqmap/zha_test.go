package reqmap_test

import (
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// zhaFacts: a ZHA bulb (one entity, a child plug with its own) linked via the
// coordinator, and a light that is no ZHA device.
func zhaFacts() *reqmap.Facts {
	return &reqmap.Facts{
		Live: &reqmap.LiveStates{EntityIDs: []string{"light.zbulb", "switch.zplug", "light.kitchen"}},
		Registries: &reqmap.Registries{
			Devices: []haapi.DeviceRegistryEntry{
				{ID: "zcoord", Identifiers: [][]string{{"zha", "00:12:4b:00:1c:a1:b2:c3"}}},
				{ID: "zbulb", Identifiers: [][]string{{"zha", "00:0d:6f:00:0a:90:69:e8"}}},
				{ID: "zplug", ParentDeviceID: "zbulb"},
				{ID: "hue1", Identifiers: [][]string{{"hue", "00:0d:6f:00:0a:90:69:e8"}}},
			},
			Entities: []haapi.EntityRegistryEntry{
				{EntityID: "light.zbulb", DeviceID: "zbulb"},
				{EntityID: "switch.zplug", DeviceID: "zplug"},
				{EntityID: "light.kitchen", DeviceID: "hue1"},
			},
		},
	}
}

// TestZHARemoveIsTheDeviceDeleteItIs — D-291: zha.remove is checked as the
// device delete it is — the device its ieee names, written any way ZHA's
// schema reads it, with the registry cascade — and, when nothing pins the
// device, as the kind-wide superset.
func TestZHARemoveIsTheDeviceDeleteItIs(t *testing.T) {
	cascade := []string{"control service:zha.remove", "delete device:zbulb", "delete device:zplug",
		"delete entity:light.zbulb", "delete entity:switch.zplug"}
	wide := []string{"control service:zha.remove", "delete device:*", "delete entity:*"}
	for _, v := range []vector{
		{name: "the registered form", req: rest("POST", "/api/services/zha/remove", `{"ieee":"00:0d:6f:00:0a:90:69:e8"}`),
			facts: zhaFacts(), disp: reqmap.Write, row: svcRow, checks: cascade},
		{name: "upper case, no colons", req: rest("POST", "/api/services/zha/remove", `{"ieee":"000D6F000A9069E8"}`),
			facts: zhaFacts(), disp: reqmap.Write, row: svcRow, checks: cascade},
		{name: "the deprecated ieee_address", req: rest("POST", "/api/services/zha/remove", `{"ieee_address":"00:0d:6f:00:0a:90:69:e8"}`),
			facts: zhaFacts(), disp: reqmap.Write, row: svcRow, checks: cascade},
		{name: "an address no ZHA device carries", req: rest("POST", "/api/services/zha/remove", `{"ieee":"aa:bb:cc:dd:ee:ff:00:11"}`),
			facts: zhaFacts(), disp: reqmap.Write, row: svcRow, checks: wide},
		{name: "no address at all", req: rest("POST", "/api/services/zha/remove", `{}`),
			facts: zhaFacts(), disp: reqmap.Write, row: svcRow, checks: wide},
		{name: "registries unread", req: rest("POST", "/api/services/zha/remove", `{"ieee":"00:0d:6f:00:0a:90:69:e8"}`),
			facts: &reqmap.Facts{Live: zhaFacts().Live}, disp: reqmap.Write, row: svcRow, checks: wide},
	} {
		checkVector(t, v)
	}
	if !reqmap.ServiceNeedsCompleteRegistries("zha.remove") || reqmap.ServiceClassOf("zha.remove") != reqmap.ServiceMapped {
		t.Error("zha.remove is not a mapped service read from complete registries")
	}
}

// TestNormalizeIEEE — zigpy's EUI64.convert: colons and whitespace dropped,
// any case, exactly eight bytes; written as ZHA registers it.
func TestNormalizeIEEE(t *testing.T) {
	for in, want := range map[string]string{
		"00:0d:6f:00:0a:90:69:e8":    "00:0d:6f:00:0a:90:69:e8",
		"000D6F000A9069E8":           "00:0d:6f:00:0a:90:69:e8",
		"00:0D:6F:00 0A:90:69:E8":    "00:0d:6f:00:0a:90:69:e8",
		"00:0d:6f:00:0a:90:69":       "",
		"00:0d:6f:00:0a:90:69:e8:01": "",
		"zha1_group_0x0002":          "",
		"":                           "",
	} {
		got, ok := reqmap.NormalizeIEEE(in)
		if got != want || ok != (want != "") {
			t.Errorf("NormalizeIEEE(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, ok := reqmap.ZHAIEEE([][]string{{"zha", "00:0d:6f:00:0a:90:69:e8"}, {"zha", "00:0d:6f:00:0a:90:69:e9"}}); ok {
		t.Error("two different IEEE addresses read as one")
	}
	if got, ok := reqmap.ZHAIEEE([][]string{{"hue", "00:0d:6f:00:0a:90:69:e8"}, {"zha", "000d6f000a9069e8"}}); !ok || got != "00:0d:6f:00:0a:90:69:e8" {
		t.Errorf("ZHAIEEE = %q, %v", got, ok)
	}
}
