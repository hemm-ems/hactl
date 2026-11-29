//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/hatest"
)

// TestOracleConfigEntryDelete asks Home Assistant what deleting a config entry
// removes (#221, D-286). `config delete`'s preview lists the devices and
// entities that go, and the ones that stay, from the registries it reads
// before the delete — so every rule that list is computed with is asserted
// here against a real delete, on an instance of its own (it deletes the
// kitchen_sink entry).
//
// What it records:
//
//  1. A template helper attached to a device in its config flow (device_id)
//     puts its entity on the device, but its config entry does NOT join the
//     device's config_entries (observed on 2026.11.2: the hub lists
//     kitchen_sink alone). Since 2026.x a device has one config_entry_id and
//     config_entries is its deprecated one-element echo, so a "device of
//     several entries" (#221) no longer exists: an entry's delete takes the
//     devices it owns, and a foreign entity on one of them is detached.
//  2. Deleting the helper's entry removes its entity and leaves the device
//     with the integration that owns it.
//  3. Deleting the integration's entry removes every device whose only entry
//     it was, every entity of the entry, and detaches (device_id null) an
//     entity of another entry that sat on one of those devices.
//  4. An unknown WebSocket command answers `unknown_command` — what
//     energy/get_prefs answers on an instance without the energy integration
//     (D-285: that is "no energy configuration", not an unread source).
func TestOracleConfigEntryDelete(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("devdelete"))
	waitForRunning(t, inst)
	o := &deviceOracle{t: t, inst: inst, ws: &matchedWS{rawWS: dialRawWS(t, inst.URL(), inst.Token())}}
	t.Logf("Home Assistant %s", o.version())

	oracleUnknownCommandCode(t, o)

	ks := o.entryID("kitchen_sink")
	hub := o.waitDevice("hub")
	o.attachTemplate(str(hub["id"]))
	helper, ok := o.entityByUID("template", "")
	if !ok || helper["device_id"] != hub["id"] {
		t.Fatalf("the template sensor is not on the hub: %v", helper)
	}
	helperEntry := str(helper["config_entry_id"])
	hubEntries := deviceEntryIDs(o.deviceByID(str(hub["id"])))
	t.Logf("ORACLE (1): the hub's config_entries after a template helper attached to it: %v "+
		"(kitchen_sink %s, template %s)", hubEntries, ks, helperEntry)
	if !slices.Contains(hubEntries, ks) {
		t.Fatalf("the hub does not list its own kitchen_sink entry: %v", hubEntries)
	}

	// 2. The helper's entry goes: its entity goes, the device stays.
	o.deleteEntry(helperEntry)
	if _, still := o.entityByUID("template", ""); still {
		t.Error("the template helper's entity outlived its config entry")
	}
	after := o.deviceByID(str(hub["id"]))
	if after == nil {
		t.Fatal("deleting the helper's entry removed the hub, which kitchen_sink still owns")
	}
	if left := deviceEntryIDs(after); slices.Contains(left, helperEntry) {
		t.Errorf("the hub still lists the deleted entry: %v", left)
	}

	// 3. The integration's entry goes: its devices and entities go, and an
	// entity of another entry on one of its devices stays, detached.
	o.attachTemplate(str(hub["id"]))
	helper, _ = o.entityByUID("template", "")
	var ksDevices, ksEntities []string
	for _, d := range o.devices() {
		if slices.Contains(deviceEntryIDs(d), ks) {
			ksDevices = append(ksDevices, str(d["id"]))
		}
	}
	for _, e := range o.entities() {
		if e["config_entry_id"] == ks {
			ksEntities = append(ksEntities, str(e["entity_id"]))
		}
	}
	if len(ksDevices) == 0 || len(ksEntities) == 0 {
		t.Fatalf("fixture: kitchen_sink has %d devices and %d entities", len(ksDevices), len(ksEntities))
	}
	answer := o.deleteEntry(ks)
	t.Logf("DELETE kitchen_sink entry answered %s", answer)
	for _, d := range o.devices() {
		if slices.Contains(ksDevices, str(d["id"])) {
			t.Errorf("device %s (%v) outlived the delete of its only config entry", d["id"], d["name"])
		}
	}
	for _, e := range o.entities() {
		if slices.Contains(ksEntities, str(e["entity_id"])) {
			t.Errorf("%s outlived the delete of its config entry", e["entity_id"])
		}
	}
	kept, ok := o.entityByUID("template", "")
	switch {
	case !ok:
		t.Errorf("the template helper on the hub went with kitchen_sink's entry; want it kept, detached")
	case kept["device_id"] != nil:
		t.Errorf("the template helper after its device went: device_id %v, want null", kept["device_id"])
	}
	if kept["entity_id"] != helper["entity_id"] {
		t.Logf("the template helper is now %v (was %v)", kept["entity_id"], helper["entity_id"])
	}
}

// oracleUnknownCommandCode records what Home Assistant answers a WebSocket
// command no integration registered.
func oracleUnknownCommandCode(t *testing.T, o *deviceOracle) {
	t.Helper()
	env := o.ws.send(t, map[string]any{"type": "energy/hactl_probe_unregistered"})
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(env.Error, &e)
	t.Logf("ORACLE (4): an unregistered command answers %s", env.Error)
	if env.Success || e.Code != "unknown_command" {
		t.Errorf("an unregistered command answered success=%v %s, want code unknown_command", env.Success, env.Error)
	}
}

// deviceEntryIDs is a device row's config_entries.
func deviceEntryIDs(d map[string]any) []string {
	raw, _ := d["config_entries"].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		out = append(out, str(v))
	}
	return out
}

func (o *deviceOracle) deviceByID(id string) map[string]any {
	o.t.Helper()
	for _, d := range o.devices() {
		if d["id"] == id {
			return d
		}
	}
	return nil
}

// deleteEntry deletes a config entry through the REST route `config delete`
// calls, and waits until the entry list no longer has it.
func (o *deviceOracle) deleteEntry(id string) string {
	o.t.Helper()
	code, b := o.rest(http.MethodDelete, "/api/config/config_entries/entry/"+id, nil)
	if code != http.StatusOK {
		o.t.Fatalf("DELETE entry %s: %d %s", id, code, b)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		gone := true
		for _, e := range o.configEntries() {
			if e["entry_id"] == id {
				gone = false
			}
		}
		if gone {
			return string(b)
		}
		if time.Now().After(deadline) {
			o.t.Fatalf("entry %s is still listed after its delete", id)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
