//go:build integration

package integration

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/hatest"
)

// deviceDeleteHA is the devdelete fixture (kitchen_sink + demo), shared by
// the `device delete` tests: the refusal test changes nothing, the round
// trip removes only the power strip it names.
var (
	deviceDeleteHA   *hatest.Instance
	deviceDeleteOnce sync.Once
)

func getDeviceDeleteHA(t *testing.T) (*hatest.Instance, *deviceOracle) {
	t.Helper()
	deviceDeleteOnce.Do(func() {
		deviceDeleteHA = hatest.StartShared(t, hatest.WithFixture("devdelete"))
		waitForRunning(t, deviceDeleteHA)
	})
	if deviceDeleteHA == nil {
		t.Fatal("device delete HA instance unavailable")
	}
	return deviceDeleteHA, &deviceOracle{t: t, inst: deviceDeleteHA, ws: &matchedWS{rawWS: dialRawWS(t, deviceDeleteHA.URL(), deviceDeleteHA.Token())}}
}

func deviceDeletePreview(t *testing.T, dir string, args ...string) map[string]any {
	t.Helper()
	out := runHactlDir(t, dir, append(append([]string{"device", "delete"}, args...), "--json")...)
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not one JSON object: %v\n%s", err, out)
	}
	d, _ := m["details"].(map[string]any)
	return d
}

func strs(v any) []string {
	l, _ := v.([]any)
	out := make([]string, 0, len(l))
	for _, x := range l {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

// TestDeviceDeleteRoundTrip — #197 against a real Home Assistant, read back
// from HA's own registries and states (H-12), never through hactl:
//
//   - this tier has no companion, so the reference search over the config
//     files is partial and refuses the remove until --allow-partial (D-255);
//   - the default idle guard refuses a device whose switches have a state;
//   - the --ignore-idle preview lists the cascade (the strip, its two
//     outlets, their kitchen_sink switches; the template sensor of another
//     integration as detached) and changes nothing;
//   - the hub's preview names the devices linked via it;
//   - confirmed, the strip, its outlets and their switches are gone, the
//     template sensor stays with device_id null, and the result reports no
//     leftovers.
func TestDeviceDeleteRoundTrip(t *testing.T) {
	inst, o := getDeviceDeleteHA(t)
	dir := inst.Dir()

	strip := o.waitDevice("2_ch_power_strip_via_hub")
	stripID := str(strip["id"])
	children := []string{str(o.waitDevice("outlet_3")["id"]), str(o.waitDevice("outlet_4")["id"])}
	switches := make([]string, 0, 2)
	for _, uid := range []string{"outlet_3", "outlet_4"} {
		e, ok := o.entityByUID("kitchen_sink", uid)
		if !ok {
			t.Fatalf("no kitchen_sink entity %s", uid)
		}
		switches = append(switches, str(e["entity_id"]))
	}
	o.attachTemplate(stripID)
	tpl, ok := o.entityByUID("template", "")
	if !ok || tpl["device_id"] != stripID {
		t.Fatalf("the template sensor is not on the strip: %v", tpl)
	}
	tplID := str(tpl["entity_id"])

	assertPartialSearchRefuses(t, dir, stripID)

	// The idle guard: the outlets' switches hold a valid state right now.
	out, err := runHactlDirErr(t, dir, "device", "delete", stripID, "--allow-partial")
	if err == nil || !strings.Contains(err.Error(), "is in use, so it is not removed") ||
		!strings.Contains(err.Error(), switches[0]+" had a valid state within 7d") {
		t.Fatalf("an active device: err = %v\n%s", err, out)
	}
	if strings.Contains(err.Error(), tplID) {
		t.Errorf("the detached template sensor was judged: %v", err)
	}

	// The preview lists the cascade and changes nothing.
	d := deviceDeletePreview(t, dir, stripID, "--ignore-idle", "--allow-partial")
	if got := strs(d["devices_removed"]); len(got) != 3 || got[0] != stripID || !slices.Contains(got, children[0]) || !slices.Contains(got, children[1]) {
		t.Errorf("devices_removed = %v, want %s then %v", got, stripID, children)
	}
	if got := strs(d["entities_removed"]); !slices.Contains(got, switches[0]) || !slices.Contains(got, switches[1]) || slices.Contains(got, tplID) {
		t.Errorf("entities_removed = %v, want %v and not %s", got, switches, tplID)
	}
	if got := strs(d["entities_detached"]); !slices.Equal(got, []string{tplID}) {
		t.Errorf("entities_detached = %v, want [%s]", got, tplID)
	}
	if ref, _ := d["references"].(string); !strings.HasPrefix(ref, "none found in only ") || !strings.Contains(ref, "config files unread") {
		t.Errorf("preview references = %q, want a partial search that found nothing", ref)
	}
	if d["idle_check"] != "skipped (--ignore-idle)" || d["integration"] != "kitchen_sink" {
		t.Errorf("preview idle_check %v integration %v", d["idle_check"], d["integration"])
	}
	if still := o.hasDevice(stripID); !still {
		t.Fatal("the preview removed the strip")
	}

	// The hub's preview names the devices HA unlinks (dry run only).
	hub := o.waitDevice("hub")
	hubSwitch := o.waitDevice("hub_switch")
	if got := strs(deviceDeletePreview(t, dir, str(hub["id"]), "--ignore-idle", "--allow-partial")["via_unlinked"]); !slices.Contains(got, str(hubSwitch["id"])) {
		t.Errorf("hub via_unlinked = %v, want it to hold Hub switch %s", got, hubSwitch["id"])
	}

	// Confirmed: removed, read back from HA.
	res := runHactlDir(t, dir, "device", "delete", stripID, "--ignore-idle", "--allow-partial", "--confirm", "--json")
	var m map[string]any
	if err := json.Unmarshal([]byte(res), &m); err != nil {
		t.Fatalf("result: %v\n%s", err, res)
	}
	if w, _ := m["warnings"].([]any); len(w) > 0 {
		t.Errorf("the result warned: %v", w)
	}
	assertDeviceRemovedInHA(t, o, append([]string{stripID}, children...), switches)
	if after, ok := o.entityByUID("template", ""); !ok || after["device_id"] != nil {
		t.Errorf("the template sensor after the remove: %v (registered %v), want it kept with device_id null", after, ok)
	}
	if still := o.hasDevice(str(hub["id"])); !still {
		t.Error("the hub went with the strip")
	}
}

// assertPartialSearchRefuses — no companion runs in this tier, so the
// reference search is partial, and that refuses before the idle guard is
// asked (D-255).
func assertPartialSearchRefuses(t *testing.T, dir, deviceID string) {
	t.Helper()
	out, err := runHactlDirErr(t, dir, "device", "delete", deviceID)
	if err == nil || !strings.Contains(err.Error(), "config files could not be read") ||
		!strings.Contains(err.Error(), "--allow-partial") || strings.Contains(err.Error(), "is in use") {
		t.Fatalf("no companion: err = %v\n%s", err, out)
	}
}

// assertDeviceRemovedInHA reads HA's registries and states: none of devices
// is registered, and none of entities is registered or has a state.
func assertDeviceRemovedInHA(t *testing.T, o *deviceOracle, devices, entities []string) {
	t.Helper()
	for _, id := range devices {
		if still := o.hasDevice(id); still {
			t.Errorf("device %s is still registered", id)
		}
	}
	ents := o.entities()
	for _, id := range entities {
		if slices.ContainsFunc(ents, func(e map[string]any) bool { return e["entity_id"] == id }) {
			t.Errorf("%s is still registered", id)
		}
		if ok := o.hasState(id); ok {
			t.Errorf("%s still has a state", id)
		}
	}
}

// TestDeviceDeleteRefusesAnIntegrationWithoutRemoval — D-251 against a real
// Home Assistant: a demo device is refused in HA's words before anything is
// sent, preview and confirm alike, and the refusal names what can remove it;
// kitchen_sink's statistics_issues device is vetoed by the integration and
// the veto reaches the caller verbatim. Both stay registered.
func TestDeviceDeleteRefusesAnIntegrationWithoutRemoval(t *testing.T) {
	inst, o := getDeviceDeleteHA(t)
	dir := inst.Dir()
	demo := o.entryID("demo")
	var lamp string
	for _, d := range o.devices() {
		if d["config_entry_id"] == demo {
			lamp = str(d["id"])
			break
		}
	}
	if lamp == "" {
		t.Fatal("no demo device")
	}
	for _, extra := range [][]string{nil, {"--confirm"}, {"--ignore-idle", "--confirm"}} {
		out, err := runHactlDirErr(t, dir, append([]string{"device", "delete", lamp}, extra...)...)
		if err == nil || !strings.Contains(err.Error(), `"Config entry does not support device removal"`) ||
			!strings.Contains(err.Error(), "hactl config delete "+demo) {
			t.Errorf("%v: err = %v\n%s", extra, err, out)
		}
		if strings.Contains(out, "dry-run") {
			t.Errorf("%v: a refusal printed a plan:\n%s", extra, out)
		}
	}
	if still := o.hasDevice(lamp); !still {
		t.Fatal("the demo device went")
	}

	vetoed := str(o.waitDevice("statistics_issues")["id"])
	_, err := runHactlDirErr(t, dir, "device", "delete", vetoed, "--ignore-idle", "--allow-partial", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "Failed to remove device entry, rejected by integration") ||
		!strings.Contains(err.Error(), "nothing was removed") {
		t.Errorf("the veto: err = %v", err)
	}
	if still := o.hasDevice(vetoed); !still {
		t.Error("the vetoed device went anyway")
	}
}

// TestDeviceDeleteBlockedByADashboardReference — D-255 against a real Home
// Assistant: a dashboard card naming a switch of kitchen_sink's 2-channel
// power strip blocks the remove, preview and confirm alike, and names the
// dashboard; --force-refs removes the strip, read back from HA's registries.
// No companion runs in this tier, so every call carries --allow-partial: the
// dashboards are what is searched here, the config files through the
// companion are TestE2EDeviceDeleteBlockedByAReference's.
func TestDeviceDeleteBlockedByADashboardReference(t *testing.T) {
	inst, o := getDeviceDeleteHA(t)
	dir := inst.Dir()

	strip := str(o.waitDevice("2_ch_power_strip")["id"])
	children := []string{str(o.waitDevice("outlet_1")["id"]), str(o.waitDevice("outlet_2")["id"])}
	sw, ok := o.entityByUID("kitchen_sink", "outlet_1")
	if !ok {
		t.Fatal("no kitchen_sink entity outlet_1")
	}
	switchID := str(sw["entity_id"])
	pgCreateDashboard(t, inst, "devdel-refs", map[string]any{
		"views": []any{map[string]any{"title": "Strip", "cards": []any{map[string]any{"type": "entities", "entities": []any{switchID}}}}},
	})

	for _, extra := range [][]string{nil, {"--confirm"}} {
		args := append([]string{"device", "delete", strip, "--ignore-idle", "--allow-partial"}, extra...)
		out, err := runHactlDirErr(t, dir, args...)
		if err == nil || !strings.Contains(err.Error(), "still referenced") ||
			!strings.Contains(err.Error(), switchID+" in 1 place(s) (dashboard devdel-refs") || !strings.Contains(err.Error(), "--force-refs") {
			t.Errorf("%v: err = %v\n%s", extra, err, out)
		}
	}
	if still := o.hasDevice(strip); !still {
		t.Fatal("a referenced strip was removed")
	}

	d := deviceDeletePreview(t, dir, strip, "--ignore-idle", "--allow-partial", "--force-refs")
	if ref, _ := d["references"].(string); !strings.HasPrefix(ref, "1 found in only ") || !strings.Contains(ref, "--force-refs") {
		t.Errorf("--force-refs preview references = %q", ref)
	}
	runHactlDir(t, dir, "device", "delete", strip, "--ignore-idle", "--allow-partial", "--force-refs", "--confirm")
	assertDeviceRemovedInHA(t, o, append([]string{strip}, children...), []string{switchID})
}
