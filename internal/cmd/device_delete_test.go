package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// deviceDeleteRig is a small instance shaped like what TestOracleDeviceRemove
// observed (2026.10.4 / 2026.11.2 / dev): one config_entry_id per device row
// with the deprecated config_entries list beside it, a child device by
// parent_device_id, a device linked by via_device_id.
//
//	strip    kitchen_sink entry ks (supports_remove_device true)
//	  switch.strip_main   entry ks            -> removed with it
//	  sensor.strip_tpl    entry tpl           -> detached (another integration)
//	outlet1  child of strip, entry ks
//	  switch.outlet_1     entry ks            -> removed with it
//	  switch.outlet_off   entry ks, disabled  -> removed, never judged
//	hubsw    via strip, entry ks             -> HA clears its via link
//	lamp     demo entry (supports false)
//	node     esphome entry (supports false)
//	zbulb    zha entry (supports false)
//	orphan   no config entry at all
//	ghostent an entry id HA's list does not hold
type deviceDeleteRig struct {
	*cmdTestServer

	mu       sync.Mutex
	removed  bool
	veto     string            // non-empty: the remove answers this error
	states   map[string]string // entity_id -> state; "" = no state
	changed  map[string]string // entity_id -> last_changed
	history  string            // the recorder's answer for every query
	restHits map[string]int    // path prefix -> requests
}

func (r *deviceDeleteRig) hits(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.restHits[path]
}

func (r *deviceDeleteRig) removeSent() (int, map[string]any) {
	r.cmdTestServer.mu.Lock()
	defer r.cmdTestServer.mu.Unlock()
	return r.cmdCounts["config/device_registry/remove"], r.cmdParams["config/device_registry/remove"]
}

func ddDevice(id, name, entry string, extra ...string) map[string]any {
	d := map[string]any{
		"id": id, "name": name, "area_id": nil, "labels": []string{},
		"config_entry_id": entry, "config_subentry_id": nil, "config_entries": []string{},
	}
	if entry != "" {
		d["config_entries"] = []string{entry}
	} else {
		d["config_entry_id"] = nil
	}
	for i := 0; i+1 < len(extra); i += 2 {
		d[extra[i]] = extra[i+1]
	}
	return d
}

func ddEntity(id, device, entry string, disabled bool) map[string]any {
	e := map[string]any{
		"entity_id": id, "device_id": device, "config_entry_id": entry, "config_subentry_id": nil,
		"labels": []string{}, "unique_id": "u_" + id, "platform": "kitchen_sink",
	}
	if disabled {
		e["disabled_by"] = "user"
	}
	return e
}

func startDeviceDeleteRig(t *testing.T) *deviceDeleteRig {
	t.Helper()
	old := time.Now().Add(-40 * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
	r := &deviceDeleteRig{
		// Idle by default: every judged entity has been unavailable for 40 days.
		states:   map[string]string{"switch.strip_main": "unavailable", "switch.outlet_1": "unavailable", "sensor.strip_tpl": "12"},
		changed:  map[string]string{"switch.strip_main": old, "switch.outlet_1": old, "sensor.strip_tpl": old},
		history:  `[]`,
		restHits: map[string]int{},
	}
	gone := func(id string) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.removed && (id == "strip" || id == "outlet1" || id == "switch.strip_main" || id == "switch.outlet_1" || id == "switch.outlet_off")
	}
	ws := map[string]any{
		"config/device_registry/list": wsAnswer(func(map[string]any) any {
			var out []any
			for _, d := range []map[string]any{
				ddDevice("strip", "Power strip", "ks"),
				ddDevice("outlet1", "Outlet 1", "ks", "parent_device_id", "strip"),
				ddDevice("hubsw", "Hub switch", "ks", "via_device_id", "strip"),
				ddDevice("lamp", "Demo lamp", "demo"),
				ddDevice("node", "Garage node", "esp"),
				ddDevice("zbulb", "Zigbee bulb", "zha1"),
				ddDevice("orphan", "Orphan", ""),
				ddDevice("ghostent", "Ghost entry", "nope"),
			} {
				if id, _ := d["id"].(string); !gone(id) {
					out = append(out, d)
				}
			}
			return out
		}),
		"config/entity_registry/list": wsAnswer(func(map[string]any) any {
			var out []any
			for _, e := range []map[string]any{
				ddEntity("switch.strip_main", "strip", "ks", false),
				ddEntity("sensor.strip_tpl", "strip", "tpl", false),
				ddEntity("switch.outlet_1", "outlet1", "ks", false),
				ddEntity("switch.outlet_off", "outlet1", "ks", true),
				ddEntity("light.demo_lamp", "lamp", "demo", false),
			} {
				id, _ := e["entity_id"].(string)
				if gone(id) {
					continue
				}
				if id == "sensor.strip_tpl" && gone("strip") {
					e["device_id"] = nil
				}
				out = append(out, e)
			}
			return out
		}),
		"config/area_registry/list":  []any{},
		"config/label_registry/list": []any{},
		"config/floor_registry/list": []any{},
		"config/device_registry/remove": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.veto != "" {
				return wsErrorResponse{Code: "home_assistant_error", Message: r.veto}
			}
			r.removed = true
			return nil
		}),
		"trace/list":      []any{},
		"system_log/list": []any{},
		"search/related":  map[string]any{},
	}
	hit := func(p string) {
		r.mu.Lock()
		r.restHits[p]++
		r.mu.Unlock()
	}
	entries := `[` +
		`{"entry_id":"ks","domain":"kitchen_sink","title":"Kitchen Sink","state":"loaded","source":"import","supports_remove_device":true},` +
		`{"entry_id":"demo","domain":"demo","title":"Demo","state":"loaded","source":"import","supports_remove_device":false},` +
		`{"entry_id":"tpl","domain":"template","title":"Tpl","state":"loaded","source":"user","supports_remove_device":false},` +
		`{"entry_id":"esp","domain":"esphome","title":"garage","state":"loaded","source":"user","supports_remove_device":false},` +
		`{"entry_id":"zha1","domain":"zha","title":"ZHA","state":"loaded","source":"user","supports_remove_device":false}]`
	httpH := map[string]http.HandlerFunc{
		"/api/config/config_entries/entry": func(w http.ResponseWriter, _ *http.Request) {
			hit("/api/config/config_entries/entry")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, entries)
		},
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			hit("/api/states")
			r.mu.Lock()
			var rows []map[string]any
			for _, id := range []string{"switch.strip_main", "sensor.strip_tpl", "switch.outlet_1", "light.demo_lamp"} {
				st := r.states[id]
				if st == "" || (r.removed && id != "sensor.strip_tpl" && id != "light.demo_lamp") {
					continue
				}
				lc := r.changed[id]
				if lc == "" {
					lc = time.Now().UTC().Format(time.RFC3339Nano)
				}
				rows = append(rows, map[string]any{"entity_id": id, "state": st, "attributes": map[string]any{}, "last_changed": lc, "last_updated": lc})
			}
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(rows)
		},
		"/api/history/period/": func(w http.ResponseWriter, _ *http.Request) {
			hit("/api/history/period/")
			r.mu.Lock()
			body := r.history
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, body)
		},
		"/api/error_log": func(w http.ResponseWriter, _ *http.Request) {},
	}
	r.cmdTestServer = startCmdServer(t, ws, httpH)
	return r
}

// withDeviceDeleteFlags sets the command's flags for one direct run and
// restores them afterwards.
func withDeviceDeleteFlags(t *testing.T, confirm bool, idle string, ignoreIdle, asJSON bool) {
	t.Helper()
	oc, oi, og, oj := flagDeviceConfirm, flagDeviceDeleteIdle, flagDeviceDeleteIgnoreIdle, flagJSON
	t.Cleanup(func() { flagDeviceConfirm, flagDeviceDeleteIdle, flagDeviceDeleteIgnoreIdle, flagJSON = oc, oi, og, oj })
	if idle == "" {
		idle = deviceDeleteIdleDefault
	}
	flagDeviceConfirm, flagDeviceDeleteIdle, flagDeviceDeleteIgnoreIdle, flagJSON = confirm, idle, ignoreIdle, asJSON
}

// TestDeviceDeleteDryRunRefusesUnresolvable — H-2 for the target: a device
// that does not resolve, one with no config entry, and one whose entry HA's
// list does not hold all refuse before any plan, in preview and confirm alike,
// and nothing is removed (confirm.manifest row).
func TestDeviceDeleteDryRunRefusesUnresolvable(t *testing.T) {
	for _, confirm := range []bool{false, true} {
		rig := startDeviceDeleteRig(t)
		withFlagDir(t, rig.dir)
		withDeviceDeleteFlags(t, confirm, "", true, false)
		for ref, want := range map[string]string{
			"no_such_device": `device "no_such_device" not found`,
			"orphan":         `names no config entry; Home Assistant answers "Unknown config entry"`,
			"ghostent":       `its config entry nope is not in Home Assistant's list`,
		} {
			var buf bytes.Buffer
			err := runDeviceDelete(context.Background(), &buf, ref, false)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("confirm=%v %s: err = %v, want %q", confirm, ref, err, want)
			}
			if buf.Len() > 0 {
				t.Errorf("confirm=%v %s: refusal printed a plan first: %q", confirm, ref, buf.String())
			}
		}
		if n, _ := rig.removeSent(); n != 0 {
			t.Errorf("confirm=%v: an unresolvable device sent the remove %d times", confirm, n)
		}
	}
}

// TestDeviceDeleteDryRunRefusesWhatHAWould — H-2 for the values: an
// integration without device removal is refused in HA's own words and names
// what can remove it (D-251); a bad --idle, and --idle with --ignore-idle,
// are refused before anything is read (D-253).
func TestDeviceDeleteDryRunRefusesWhatHAWould(t *testing.T) {
	rig := startDeviceDeleteRig(t)
	withFlagDir(t, rig.dir)
	for _, tc := range []struct {
		ref  string
		want []string
	}{
		{"lamp", []string{`its integration, demo, has no device removal`, `"Config entry does not support device removal"`, "hactl config delete demo"}},
		{"node", []string{"ESPHome node is its own config entry", "hactl config delete esp"}},
		{"zbulb", []string{"hactl svc call zha.remove"}},
	} {
		for _, confirm := range []bool{false, true} {
			withDeviceDeleteFlags(t, confirm, "", true, false)
			var buf bytes.Buffer
			err := runDeviceDelete(context.Background(), &buf, tc.ref, false)
			for _, w := range tc.want {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Errorf("%s confirm=%v: err = %v, want it to contain %q", tc.ref, confirm, err, w)
				}
			}
			if buf.Len() > 0 {
				t.Errorf("%s: refusal printed a plan first: %q", tc.ref, buf.String())
			}
		}
	}
	for _, tc := range []struct {
		idle    string
		ignore  bool
		idleSet bool
		want    string
	}{
		{"31d", false, true, `--idle "31d": longer than 30d`},
		{"soon", false, true, `--idle "soon"`},
		{"0s", false, true, `--idle "0s"`},
		{"14d", true, true, "--idle and --ignore-idle contradict each other"},
	} {
		withDeviceDeleteFlags(t, true, tc.idle, tc.ignore, false)
		before := rig.hits("/api/config/config_entries/entry")
		err := runDeviceDelete(context.Background(), &bytes.Buffer{}, "strip", tc.idleSet)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("--idle %s ignore=%v: err = %v, want %q", tc.idle, tc.ignore, err, tc.want)
		}
		if rig.hits("/api/config/config_entries/entry") != before {
			t.Errorf("--idle %s: a refused value still read the instance", tc.idle)
		}
	}
	if n, _ := rig.removeSent(); n != 0 {
		t.Errorf("a refused device sent the remove %d times", n)
	}
}

// TestDeviceDeleteIdleGuard — D-253: an entity the remove takes with a valid
// state is in use and refuses it, naming the entity; one the recorder cannot
// answer for refuses too; the detached entity of another integration and a
// disabled one are not judged. A device idle over the window previews the
// whole cascade.
func TestDeviceDeleteIdleGuard(t *testing.T) {
	rig := startDeviceDeleteRig(t)
	withFlagDir(t, rig.dir)

	// In use: switch.strip_main is on.
	rig.mu.Lock()
	rig.states["switch.strip_main"] = "on"
	rig.mu.Unlock()
	withDeviceDeleteFlags(t, true, "", false, false)
	var buf bytes.Buffer
	err := runDeviceDelete(context.Background(), &buf, "strip", false)
	if err == nil || !strings.Contains(err.Error(), "is in use, so it is not removed: switch.strip_main had a valid state within 7d") ||
		!strings.Contains(err.Error(), "--ignore-idle") {
		t.Fatalf("an entity in use: err = %v", err)
	}
	if strings.Contains(err.Error(), "sensor.strip_tpl") {
		t.Errorf("the detached entity of another integration was judged: %v", err)
	}
	if n, _ := rig.removeSent(); n != 0 || buf.Len() > 0 {
		t.Fatalf("a device in use was removed (%d) or previewed: %q", n, buf.String())
	}

	// Cannot be proven idle: switch.outlet_1 went unavailable within the
	// window and the recorder holds nothing for it.
	recent := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	rig.mu.Lock()
	rig.states["switch.strip_main"] = "unavailable"
	rig.changed["switch.outlet_1"] = recent
	rig.mu.Unlock()
	err = runDeviceDelete(context.Background(), &buf, "strip", false)
	if err == nil || !strings.Contains(err.Error(), "switch.outlet_1 cannot be proven idle (unrecorded)") {
		t.Fatalf("an unrecorded entity: err = %v", err)
	}
	if strings.Contains(err.Error(), "switch.strip_main") || strings.Contains(err.Error(), "switch.outlet_off") {
		t.Errorf("an idle or disabled entity was named: %v", err)
	}

	// Idle over the window: the preview lists the cascade and removes nothing.
	rig.mu.Lock()
	rig.changed["switch.outlet_1"] = rig.changed["switch.strip_main"]
	rig.mu.Unlock()
	withDeviceDeleteFlags(t, false, "14d", false, true)
	buf.Reset()
	if err := runDeviceDelete(context.Background(), &buf, "strip", true); err != nil {
		t.Fatalf("an idle device: %v", err)
	}
	m := decodeObject(t, buf.String())
	d, _ := m["details"].(map[string]any)
	for k, want := range map[string]any{
		"device_id":         "strip",
		"device_name":       "Power strip",
		"integration":       "kitchen_sink",
		"config_entry":      "ks",
		"devices_removed":   []any{"strip", "outlet1"},
		"entities_removed":  []any{"switch.strip_main", "switch.outlet_1", "switch.outlet_off"},
		"entities_detached": []any{"sensor.strip_tpl"},
		"via_unlinked":      []any{"hubsw"},
		"idle_check":        "passed: 2 entities without a valid state for 14d",
	} {
		if got, _ := json.Marshal(d[k]); string(got) != ddJSON(want) {
			t.Errorf("preview %s = %s, want %s", k, got, ddJSON(want))
		}
	}
	if n, _ := rig.removeSent(); n != 0 {
		t.Errorf("the preview sent the remove %d times", n)
	}
}

// TestDeviceDeleteIgnoreIdleSkipsTheRecorder — D-253: --ignore-idle reads
// neither the states nor the recorder and says so in the preview; confirmed,
// it sends HA's one remove and reads both registries back (D-254).
func TestDeviceDeleteIgnoreIdleSkipsTheRecorder(t *testing.T) {
	rig := startDeviceDeleteRig(t)
	withFlagDir(t, rig.dir)
	rig.mu.Lock()
	rig.states["switch.strip_main"] = "on"
	rig.mu.Unlock()

	withDeviceDeleteFlags(t, false, "", true, false)
	var buf bytes.Buffer
	if err := runDeviceDelete(context.Background(), &buf, "strip", false); err != nil {
		t.Fatalf("--ignore-idle preview: %v", err)
	}
	if !strings.Contains(buf.String(), "idle_check:") || !strings.Contains(buf.String(), "skipped (--ignore-idle)") {
		t.Errorf("the preview does not say the guard was skipped:\n%s", buf.String())
	}
	if rig.hits("/api/states") != 0 || rig.hits("/api/history/period/") != 0 {
		t.Errorf("--ignore-idle read the states (%d) or the recorder (%d)", rig.hits("/api/states"), rig.hits("/api/history/period/"))
	}

	withDeviceDeleteFlags(t, true, "", true, true)
	buf.Reset()
	if err := runDeviceDelete(context.Background(), &buf, "Power strip", false); err != nil {
		t.Fatalf("--ignore-idle --confirm: %v", err)
	}
	n, params := rig.removeSent()
	if n != 1 || params["device_id"] != "strip" {
		t.Fatalf("remove sent %d times with %v, want once for strip", n, params)
	}
	m := decodeObject(t, buf.String())
	if w, ok := m["warnings"]; ok && w != nil {
		t.Errorf("a clean removal warned: %v", w)
	}
	details, _ := m["details"].(map[string]any)
	if got := ddJSON(details["entities_detached"]); got != ddJSON([]any{"sensor.strip_tpl"}) {
		t.Errorf("entities_detached = %s\n%s", got, buf.String())
	}
	if rig.hits("/api/states") != 0 {
		t.Errorf("the confirmed --ignore-idle run read the states")
	}
}

// TestDeviceDeleteReportsTheVetoVerbatim — D-251: the integration's own veto
// is the one refusal nothing can foresee; it reaches the caller in HA's words
// and says nothing was removed.
func TestDeviceDeleteReportsTheVetoVerbatim(t *testing.T) {
	rig := startDeviceDeleteRig(t)
	withFlagDir(t, rig.dir)
	rig.mu.Lock()
	rig.veto = "Failed to remove device entry, rejected by integration"
	rig.mu.Unlock()
	withDeviceDeleteFlags(t, true, "", true, false)
	var buf bytes.Buffer
	err := runDeviceDelete(context.Background(), &buf, "strip", false)
	if err == nil || !strings.Contains(err.Error(), "Failed to remove device entry, rejected by integration") ||
		!strings.Contains(err.Error(), "nothing was removed") {
		t.Fatalf("veto: err = %v", err)
	}
	if strings.Contains(buf.String(), "removed device") {
		t.Errorf("a vetoed remove reported success:\n%s", buf.String())
	}
}

// TestDeviceDeleteRefusedByItsPlan — D-252 through the CLI: the plan is the
// device, its child and the entities HA removes with them; a deny on any of
// them refuses the preview and the confirmed run before the remove is sent,
// and a deny on the detached entity (not deleted, not in the plan) does not.
func TestDeviceDeleteRefusedByItsPlan(t *testing.T) {
	t.Setenv("HACTL_MANUAL_MODE", "off")
	rig := startDeviceDeleteRig(t)
	for _, tc := range []struct{ deny, denied string }{
		{`"entity:switch.outlet_1": [delete]`, `delete entity:switch.outlet_1 — deny "entity:switch.outlet_1" [delete] (line 6)`},
		{`"device:outlet1": [delete]`, `delete device:outlet1 — deny "device:outlet1" [delete] (line 6)`},
	} {
		writePolicyFile(t, rig.dir, denyPolicy(tc.deny))
		for _, extra := range [][]string{nil, {"--confirm"}} {
			args := append([]string{"device", "delete", "strip", "--ignore-idle"}, extra...)
			out, err := runPolicyCLI(t, rig.dir, args...)
			if want := "policy_denied: 1 of 5 resources denied (profile agent)"; err == nil || err.Error() != want {
				t.Fatalf("%v: err = %v, want %q\n%s", args, err, want, out)
			}
			if !strings.Contains(out, "  denied: "+tc.denied) || !strings.Contains(out, "checked: 5 resources") {
				t.Errorf("%v: the report does not name the denial or count the plan:\n%s", args, out)
			}
		}
	}
	if n, _ := rig.removeSent(); n != 0 {
		t.Fatalf("a refused plan sent the remove %d times", n)
	}
	writePolicyFile(t, rig.dir, denyPolicy(`"entity:sensor.strip_tpl": [delete]`))
	if out, err := runPolicyCLI(t, rig.dir, "device", "delete", "strip", "--ignore-idle"); err != nil {
		t.Errorf("a deny on the detached entity refused the remove: %v\n%s", err, out)
	}
}

func ddJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
