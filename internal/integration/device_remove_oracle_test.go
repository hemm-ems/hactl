//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/hatest"
)

// TestOracleDeviceRemove asks Home Assistant how it removes a device (#197,
// R3 ORACLE-4/5/6). Every answer `device delete` is built on (D-250..D-254)
// is asserted here, so a Home Assistant that answers differently fails this
// test before it fails a user. Observed identically on 2026.10.4 (CI's prev
// lane), 2026.11.2 (stable) and 2027.1.0.dev202611280216 (dev) on
// 2026-11-28.
//
// It runs on an instance of its own: it removes devices and disables the
// kitchen_sink config entry.
func TestOracleDeviceRemove(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("devdelete"))
	waitForRunning(t, inst)
	o := &deviceOracle{t: t, inst: inst, ws: &matchedWS{rawWS: dialRawWS(t, inst.URL(), inst.Token())}}
	t.Logf("Home Assistant %s", o.version())

	hub := o.waitDevice("hub")
	oracleDeviceRowShape(t, o, hub)
	oracleEntriesSaySupportsRemove(t, o)
	oracleRemoveDetachesOtherEntries(t, o, hub)
	oracleRemoveCascadesChildren(t, o)
	oracleRemoveChildAlone(t, o)
	oracleRemoveRefusals(t, o)
	oracleRemoveNotLoadedEntry(t, o)
}

// 1. A device row names its one config entry (config_entry_id) and carries
// disabled_by, parent_device_id and via_device_id; a child row carries its
// parent (D-250).
func oracleDeviceRowShape(t *testing.T, o *deviceOracle, hub map[string]any) {
	t.Helper()
	if id := str(hub["config_entry_id"]); id == "" || id != o.entryID("kitchen_sink") {
		t.Errorf("hub config_entry_id = %v, want the kitchen_sink entry", hub["config_entry_id"])
	}
	for _, k := range []string{"config_subentry_id", "disabled_by", "parent_device_id", "via_device_id"} {
		if _, ok := hub[k]; !ok {
			t.Errorf("a device row has no %q key: %s", k, mustJSON(t, hub))
		}
	}
	child := o.waitDevice("outlet_3")
	strip := o.waitDevice("2_ch_power_strip_via_hub")
	if child["parent_device_id"] != strip["id"] || child["config_entry_id"] != hub["config_entry_id"] {
		t.Errorf("child row %s, want parent %v and the kitchen_sink entry", mustJSON(t, child), strip["id"])
	}
}

// 2. The config entry list says which integrations let a single device go
// (D-251): the preview can refuse before any write.
func oracleEntriesSaySupportsRemove(t *testing.T, o *deviceOracle) {
	t.Helper()
	for _, e := range o.configEntries() {
		switch e["domain"] {
		case "kitchen_sink":
			if e["supports_remove_device"] != true || e["state"] != "loaded" {
				t.Errorf("kitchen_sink entry: state=%v supports_remove_device=%v", e["state"], e["supports_remove_device"])
			}
		case "demo":
			if e["supports_remove_device"] != false {
				t.Errorf("demo entry: supports_remove_device=%v, want false", e["supports_remove_device"])
			}
		}
	}
}

// 3. Removing a device keeps an entity of ANOTHER config entry attached to it
// and only detaches it (device_id null), and clears the via link of a device
// that pointed at it (D-252). The WebSocket answer is `result: null`, sent
// after the registries changed.
func oracleRemoveDetachesOtherEntries(t *testing.T, o *deviceOracle, hub map[string]any) {
	t.Helper()
	o.attachTemplate(str(hub["id"]))
	attached, ok := o.entityByUID("template", "")
	if !ok || attached["device_id"] != hub["id"] {
		t.Fatalf("the template sensor is not on the hub: %v", attached)
	}
	env := o.ws.mustSucceed(t, map[string]any{"type": "config/device_registry/remove", "device_id": hub["id"]})
	if string(env.Result) != "null" {
		t.Errorf("remove answered %s, want null", env.Result)
	}
	if still := o.hasDevice(str(hub["id"])); still {
		t.Error("the hub is still registered")
	}
	if after, ok := o.entityByUID("template", ""); !ok || after["device_id"] != nil {
		t.Errorf("the template sensor after the remove: %v (registered %v), want it kept with device_id null", after, ok)
	}
	if sw := o.waitDevice("hub_switch"); sw["via_device_id"] != nil {
		t.Errorf("Hub switch via_device_id = %v after its via device went, want null", sw["via_device_id"])
	}
	if e, ok := o.entityByUID("kitchen_sink", "hub_switch"); !ok || e["device_id"] == nil {
		t.Errorf("switch.hub_switch (on its own device) after the hub went: %v %v", e, ok)
	}
}

// 4. Removing a parent removes its child devices, and every entity of the
// device's own config entry on any of them, registry entry and state alike —
// before the answer arrives (D-252).
func oracleRemoveCascadesChildren(t *testing.T, o *deviceOracle) {
	t.Helper()
	strip := o.waitDevice("2_ch_power_strip_via_hub")
	via := strip["via_device_id"]
	children := []string{str(o.waitDevice("outlet_3")["id"]), str(o.waitDevice("outlet_4")["id"])}
	cascaded := make([]string, 0, 2)
	for _, uid := range []string{"outlet_3", "outlet_4"} {
		e, ok := o.entityByUID("kitchen_sink", uid)
		if !ok || !slices.Contains(children, str(e["device_id"])) {
			t.Fatalf("kitchen_sink %s is not on a child of the strip: %v", uid, e)
		}
		cascaded = append(cascaded, str(e["entity_id"]))
	}
	o.ws.mustSucceed(t, map[string]any{"type": "config/device_registry/remove", "device_id": strip["id"]})
	for _, id := range append(children, str(strip["id"])) {
		if still := o.hasDevice(id); still {
			t.Errorf("device %s outlived the remove of its parent", id)
		}
	}
	ents := o.entities()
	for _, id := range cascaded {
		if slices.ContainsFunc(ents, func(e map[string]any) bool { return e["entity_id"] == id }) {
			t.Errorf("%s is still registered", id)
		}
		if ok := o.hasState(id); ok {
			t.Errorf("%s still has a state", id)
		}
	}
	if ok := o.hasDevice(str(via)); !ok {
		t.Error("the strip's via device went with it")
	}
}

// 5. A child device can be removed on its own: its entities go, its parent
// stays.
func oracleRemoveChildAlone(t *testing.T, o *deviceOracle) {
	t.Helper()
	child := o.waitDevice("outlet_1")
	o.ws.mustSucceed(t, map[string]any{"type": "config/device_registry/remove", "device_id": child["id"]})
	for _, uid := range []string{"outlet_1", "outlet_1_power"} {
		if e, ok := o.entityByUID("kitchen_sink", uid); ok {
			t.Errorf("kitchen_sink %s outlived its child device: %v", uid, e)
		}
	}
	if ok := o.hasDevice(str(child["parent_device_id"])); !ok {
		t.Error("the parent went with its child")
	}
}

// 6. The refusals, verbatim (D-251, D-253): an integration without the hook,
// an integration's veto, an unknown id. All are `home_assistant_error`.
func oracleRemoveRefusals(t *testing.T, o *deviceOracle) {
	t.Helper()
	refused := func(what, id, want string) {
		t.Helper()
		env := o.ws.send(t, map[string]any{"type": "config/device_registry/remove", "device_id": id})
		if env.Success {
			t.Errorf("remove %s succeeded", what)
			return
		}
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(env.Error, &e)
		if e.Code != "home_assistant_error" || e.Message != want {
			t.Errorf("remove %s → %s, want home_assistant_error %q", what, env.Error, want)
		}
	}
	refused("statistics_issues", str(o.waitDevice("statistics_issues")["id"]),
		"Failed to remove device entry, rejected by integration")
	if _, ok := o.waitDeviceID("statistics_issues"); !ok {
		t.Error("the vetoed device went anyway")
	}
	demo := o.entryID("demo")
	for _, d := range o.devices() {
		if d["config_entry_id"] == demo {
			refused("a demo device", str(d["id"]), "Config entry does not support device removal")
			break
		}
	}
	refused("an unknown id", "no_such_device", "Unknown device")
}

// 7. ORACLE-5, the cheap half: an entry that is not loaded because it was
// disabled after it had been set up still says supports_remove_device, and
// Home Assistant still asks the integration — kitchen_sink lets the device
// go. Whether another integration's hook works without its runtime data is
// that integration's code, not knowable here (D-251).
func oracleRemoveNotLoadedEntry(t *testing.T, o *deviceOracle) {
	t.Helper()
	ks := o.entryID("kitchen_sink")
	o.ws.mustSucceed(t, map[string]any{"type": "config_entries/disable", "entry_id": ks, "disabled_by": "user"})
	for _, e := range o.configEntries() {
		if e["domain"] == "kitchen_sink" && (e["state"] != "not_loaded" || e["supports_remove_device"] != true) {
			t.Errorf("disabled kitchen_sink entry: state=%v supports_remove_device=%v", e["state"], e["supports_remove_device"])
		}
	}
	psh := o.waitDevice("power_strip_hub")
	if psh["disabled_by"] != "config_entry" {
		t.Errorf("a device of a disabled entry: disabled_by=%v", psh["disabled_by"])
	}
	o.ws.mustSucceed(t, map[string]any{"type": "config/device_registry/update", "device_id": psh["id"], "name_by_user": "pg_tombstone"})
	o.ws.mustSucceed(t, map[string]any{"type": "config/device_registry/remove", "device_id": psh["id"]})
	if still := o.hasDevice(str(psh["id"])); still {
		t.Error("the device of the not-loaded entry is still registered")
	}

	// 8. Nothing stops the integration from adding the device again: set up
	// once more, kitchen_sink registers it anew — and HA's tombstone gives it
	// back its old id and the user's name for it (D-254). A remove is not an
	// erase.
	o.ws.mustSucceed(t, map[string]any{"type": "config_entries/disable", "entry_id": ks, "disabled_by": nil})
	back := o.waitDevice("power_strip_hub")
	if back["id"] != psh["id"] || back["name_by_user"] != "pg_tombstone" {
		t.Errorf("re-added device: id %v (was %v), name_by_user %v, want both restored from the tombstone",
			back["id"], psh["id"], back["name_by_user"])
	}
}

type deviceOracle struct {
	t    *testing.T
	inst *hatest.Instance
	ws   *matchedWS
}

func hasIdent(d map[string]any, id string) bool {
	ids, _ := d["identifiers"].([]any)
	for _, pair := range ids {
		p, _ := pair.([]any)
		if len(p) == 2 && p[0] == "kitchen_sink" && p[1] == id {
			return true
		}
	}
	return false
}

func (o *deviceOracle) list(typ string) []map[string]any {
	o.t.Helper()
	env := o.ws.mustSucceed(o.t, map[string]any{"type": typ})
	var rows []map[string]any
	if err := json.Unmarshal(env.Result, &rows); err != nil {
		o.t.Fatalf("%s: %v", typ, err)
	}
	return rows
}

func (o *deviceOracle) devices() []map[string]any  { return o.list("config/device_registry/list") }
func (o *deviceOracle) entities() []map[string]any { return o.list("config/entity_registry/list") }

// waitDevice polls for the kitchen_sink device with identifier id.
func (o *deviceOracle) waitDevice(id string) map[string]any {
	o.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		for _, d := range o.devices() {
			if hasIdent(d, id) {
				return d
			}
		}
		if time.Now().After(deadline) {
			o.t.Fatalf("no kitchen_sink device %q appeared", id)
		}
		time.Sleep(time.Second)
	}
}

func (o *deviceOracle) hasDevice(id string) bool {
	o.t.Helper()
	for _, d := range o.devices() {
		if d["id"] == id {
			return true
		}
	}
	return false
}

// str is v as a string, "" when it is not one.
func str(v any) string {
	s, _ := v.(string)
	return s
}

func (o *deviceOracle) waitDeviceID(ident string) (string, bool) {
	o.t.Helper()
	for _, d := range o.devices() {
		if hasIdent(d, ident) {
			return str(d["id"]), true
		}
	}
	return "", false
}

// entityByUID finds the entity of platform with unique_id uid ("" = the
// first of the platform).
func (o *deviceOracle) entityByUID(platform, uid string) (map[string]any, bool) {
	o.t.Helper()
	for _, e := range o.entities() {
		if e["platform"] == platform && (uid == "" || e["unique_id"] == uid) {
			return e, true
		}
	}
	return nil, false
}

func (o *deviceOracle) rest(method, path string, body any) (int, []byte) {
	o.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, o.inst.URL()+path, r)
	if err != nil {
		o.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+o.inst.Token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		o.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (o *deviceOracle) version() string {
	_, b := o.rest(http.MethodGet, "/api/config", nil)
	var c struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(b, &c)
	return c.Version
}

func (o *deviceOracle) configEntries() []map[string]any {
	o.t.Helper()
	code, b := o.rest(http.MethodGet, "/api/config/config_entries/entry", nil)
	if code != http.StatusOK {
		o.t.Fatalf("config entries: %d %s", code, b)
	}
	var rows []map[string]any
	if err := json.Unmarshal(b, &rows); err != nil {
		o.t.Fatal(err)
	}
	return rows
}

func (o *deviceOracle) entryID(domain string) string {
	o.t.Helper()
	for _, e := range o.configEntries() {
		if e["domain"] == domain {
			return str(e["entry_id"])
		}
	}
	o.t.Fatalf("no %s config entry", domain)
	return ""
}

func (o *deviceOracle) hasState(entityID string) bool {
	code, _ := o.rest(http.MethodGet, "/api/states/"+entityID, nil)
	return code == http.StatusOK
}

// attachTemplate creates a UI template sensor attached to deviceID through
// the template helper's config flow.
func (o *deviceOracle) attachTemplate(deviceID string) {
	o.t.Helper()
	_, b := o.rest(http.MethodPost, "/api/config/config_entries/flow", map[string]any{"handler": "template"})
	var flow struct {
		FlowID string `json:"flow_id"`
		Type   string `json:"type"`
	}
	_ = json.Unmarshal(b, &flow)
	o.rest(http.MethodPost, "/api/config/config_entries/flow/"+flow.FlowID, map[string]any{"next_step_id": "sensor"})
	_, b = o.rest(http.MethodPost, "/api/config/config_entries/flow/"+flow.FlowID,
		map[string]any{"name": "pg_attached", "state": "{{ 1 }}", "device_id": deviceID})
	if err := json.Unmarshal(b, &flow); err != nil || flow.Type != "create_entry" {
		o.t.Fatalf("template helper attached to %s: %s", deviceID, b)
	}
}
