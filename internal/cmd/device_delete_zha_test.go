package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// useFakeRemovalClock runs the removal wait (D-292) on a fake clock.
func useFakeRemovalClock(t *testing.T) *fakeStatsClock {
	t.Helper()
	c := &fakeStatsClock{now: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	old := deviceRemovalClock
	deviceRemovalClock = c
	t.Cleanup(func() { deviceRemovalClock = old })
	return c
}

// TestDeviceDeleteZHAPreview — D-290: a ZHA device previews like any other
// — its cascade, references, idle check — plus the removal service it goes
// through and its own undo, and nothing is sent.
func TestDeviceDeleteZHAPreview(t *testing.T) {
	rig := startDeviceDeleteRig(t)
	withFlagDir(t, rig.dir)
	withDeviceDeleteFlags(t, false, "", false, true)
	var buf bytes.Buffer
	if err := runDeviceDelete(context.Background(), &buf, "zbulb", false); err != nil {
		t.Fatalf("preview: %v", err)
	}
	d, _ := decodeObject(t, buf.String())["details"].(map[string]any)
	for k, want := range map[string]any{
		"device_id":         "zbulb",
		"integration":       "zha",
		"config_entry":      "zha1",
		"devices_removed":   []any{"zbulb"},
		"entities_removed":  []any{"light.zbulb"},
		"entities_detached": []any{},
		"removal":           "zha.remove (ieee " + zbulbIEEE + ")",
		"idle_check":        "passed: 1 entities without a valid state for 7d",
	} {
		if got, _ := json.Marshal(d[k]); string(got) != ddJSON(want) {
			t.Errorf("preview %s = %s, want %s", k, got, ddJSON(want))
		}
	}
	if u, _ := d["undo"].(string); !strings.HasPrefix(u, "re-pair the device") {
		t.Errorf("undo = %q, want the re-pair", u)
	}
	if len(rig.zhaRemoves()) != 0 {
		t.Fatal("the preview called zha.remove")
	}

	// The registry route keeps its own preview: no removal line.
	buf.Reset()
	withDeviceDeleteFlags(t, false, "", true, true)
	if err := runDeviceDelete(context.Background(), &buf, "strip", false); err != nil {
		t.Fatal(err)
	}
	d, _ = decodeObject(t, buf.String())["details"].(map[string]any)
	if u, _ := d["undo"].(string); d["removal"] != nil || !strings.HasPrefix(u, "none: Home Assistant keeps a tombstone") {
		t.Errorf("the registry route's preview changed: %v", d)
	}
}

// TestDeviceDeleteZHARefusesLikeAnyDevice — D-255, D-253 and D-290 on the
// ZHA route: a referenced entity, an entity in use and an entry that is not
// loaded each refuse the preview and the confirmed run, and zha.remove is
// never sent.
func TestDeviceDeleteZHARefusesLikeAnyDevice(t *testing.T) {
	useFakeRemovalClock(t)
	for _, tc := range []struct {
		name string
		set  func(r *deviceDeleteRig)
		want string
	}{
		{"referenced", func(r *deviceDeleteRig) { r.grepBody = ddGrepHit("light.zbulb") },
			"light.zbulb in 1 place(s) (automations.yaml: [0].actions[0].target.entity_id)"},
		{"in use", func(r *deviceDeleteRig) { r.states["light.zbulb"] = "on" },
			"light.zbulb had a valid state within 7d"},
		{"not loaded", func(r *deviceDeleteRig) { r.zhaState = "setup_retry" },
			`its config entry zha1 is setup_retry, not loaded; Home Assistant answers zha.remove with "ZHA is not loaded, so this action cannot be performed"`},
	} {
		for _, confirm := range []bool{false, true} {
			rig := startDeviceDeleteRig(t)
			withFlagDir(t, rig.dir)
			rig.mu.Lock()
			tc.set(rig)
			rig.mu.Unlock()
			withDeviceDeleteFlags(t, confirm, "", false, false)
			var buf bytes.Buffer
			err := runDeviceDelete(context.Background(), &buf, "zbulb", false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s confirm=%v: err = %v, want %q", tc.name, confirm, err, tc.want)
			}
			if n := len(rig.zhaRemoves()); n != 0 || buf.Len() > 0 {
				t.Errorf("%s confirm=%v: zha.remove sent %d times, output %q", tc.name, confirm, n, buf.String())
			}
		}
	}
}

// TestDeviceDeleteZHAConfirmRemoves — D-292: --confirm sends zha.remove once
// with the device's IEEE address, never the registry remove, reads the
// registries until the device is gone, and reports it removed.
func TestDeviceDeleteZHAConfirmRemoves(t *testing.T) {
	clk := useFakeRemovalClock(t)
	start := clk.Now()
	rig := startDeviceDeleteRig(t)
	withFlagDir(t, rig.dir)
	rig.mu.Lock()
	rig.zhaLinger = 2 // HA removes it from the registry a little after ZHA answers
	rig.mu.Unlock()
	withDeviceDeleteFlags(t, true, "", false, true)
	var buf bytes.Buffer
	if err := runDeviceDelete(context.Background(), &buf, "zbulb", false); err != nil {
		t.Fatalf("confirm: %v\n%s", err, buf.String())
	}
	calls := rig.zhaRemoves()
	if len(calls) != 1 || ddJSON(calls[0]) != ddJSON(map[string]any{"ieee": zbulbIEEE}) {
		t.Fatalf("zha.remove calls = %v, want one with ieee %s", calls, zbulbIEEE)
	}
	if n, _ := rig.removeSent(); n != 0 {
		t.Errorf("a ZHA device also sent config/device_registry/remove (%d)", n)
	}
	m := decodeObject(t, buf.String())
	d, _ := m["details"].(map[string]any)
	if d["status"] != "removed" || d["removal"] != "zha.remove (ieee "+zbulbIEEE+")" || ddJSON(d["entities_removed"]) != `["light.zbulb"]` {
		t.Errorf("result details = %v", d)
	}
	if w, _ := m["warnings"].([]any); len(w) != 0 {
		t.Errorf("a clean removal warned: %v", w)
	}
	if el := clk.elapsed(start); el <= 0 || el >= deviceRemovalWait {
		t.Errorf("the wait took %s, want more than nothing and less than the bound", el)
	}
}

// TestDeviceDeleteZHANotGoneIsNotDone — D-292: a device still registered
// when the wait runs out is reported as requested, never as removed, and the
// run fails; zha.remove was sent once.
func TestDeviceDeleteZHANotGoneIsNotDone(t *testing.T) {
	clk := useFakeRemovalClock(t)
	start := clk.Now()
	rig := startDeviceDeleteRig(t)
	withFlagDir(t, rig.dir)
	rig.mu.Lock()
	rig.zhaLinger = -1
	rig.mu.Unlock()
	withDeviceDeleteFlags(t, true, "", false, false)
	var buf bytes.Buffer
	err := runDeviceDelete(context.Background(), &buf, "zbulb", false)
	if err == nil || !strings.Contains(err.Error(), `device "Zigbee bulb" (zbulb) is not confirmed removed`) ||
		!strings.Contains(err.Error(), "still in the device registry after 30s") {
		t.Fatalf("err = %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "requested removal of device Zigbee bulb (zbulb) through zha.remove (ieee "+zbulbIEEE+"): not yet gone") ||
		!strings.Contains(out, "check 'hactl device ls'") || strings.Contains(out, "removed device") {
		t.Errorf("output does not say requested-not-gone:\n%s", out)
	}
	if n := len(rig.zhaRemoves()); n != 1 {
		t.Errorf("zha.remove sent %d times, want 1", n)
	}
	if el := clk.elapsed(start); el < deviceRemovalWait {
		t.Errorf("gave up after %s, before the %s bound", el, deviceRemovalWait)
	}
}

// TestDeviceDeleteZHANeverRetries — D-292: a 5xx answer is reported as
// possibly delivered and not sent again; a 4xx is HA's refusal and says
// nothing was removed.
func TestDeviceDeleteZHANeverRetries(t *testing.T) {
	useFakeRemovalClock(t)
	for status, want := range map[int]string{
		500: "it was sent once and not retried",
		400: "home assistant refused zha.remove (ieee " + zbulbIEEE + ") for device \"Zigbee bulb\" (zbulb)",
	} {
		rig := startDeviceDeleteRig(t)
		withFlagDir(t, rig.dir)
		rig.mu.Lock()
		rig.zhaStatus = status
		rig.mu.Unlock()
		withDeviceDeleteFlags(t, true, "", false, false)
		var buf bytes.Buffer
		err := runDeviceDelete(context.Background(), &buf, "zbulb", false)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%d: err = %v, want %q", status, err, want)
		}
		if n := len(rig.zhaRemoves()); n != 1 {
			t.Errorf("%d: zha.remove sent %d times, want exactly 1", status, n)
		}
		if strings.Contains(buf.String(), "removed device") {
			t.Errorf("%d: a failed call reported success:\n%s", status, buf.String())
		}
	}
}

// TestDeviceDeleteZHARefusedByItsPlan — D-291 through the CLI: the plan is
// the zha.remove call and the device delete it is; a deny on the service, on
// the device or on its entity refuses the preview and the confirmed run
// before anything is sent.
func TestDeviceDeleteZHARefusedByItsPlan(t *testing.T) {
	t.Setenv("HACTL_MANUAL_MODE", "off")
	useFakeRemovalClock(t)
	rig := startDeviceDeleteRig(t)
	for _, tc := range []struct{ deny, denied string }{
		{`"service:zha.remove": [control]`, `control service:zha.remove — deny "service:zha.remove" [control] (line 6)`},
		{`"device:zbulb": [delete]`, `delete device:zbulb — deny "device:zbulb" [delete] (line 6)`},
		{`"entity:light.zbulb": [delete]`, `delete entity:light.zbulb — deny "entity:light.zbulb" [delete] (line 6)`},
	} {
		writePolicyFile(t, rig.dir, denyPolicy(tc.deny))
		for _, extra := range [][]string{nil, {"--confirm"}} {
			args := append([]string{"device", "delete", "zbulb", "--ignore-idle"}, extra...)
			out, err := runPolicyCLI(t, rig.dir, args...)
			if want := "policy_denied: 1 of 3 resources denied (profile agent)"; err == nil || err.Error() != want {
				t.Fatalf("%v: err = %v, want %q\n%s", args, err, want, out)
			}
			if !strings.Contains(out, "  denied: "+tc.denied) {
				t.Errorf("%v: the report does not name the denial:\n%s", args, out)
			}
		}
	}
	if n := len(rig.zhaRemoves()); n != 0 {
		t.Fatalf("a refused plan sent zha.remove %d times", n)
	}
	// The policy refuses before the integration's own refusal (D-251).
	rig.mu.Lock()
	rig.zhaState = "not_loaded"
	rig.mu.Unlock()
	writePolicyFile(t, rig.dir, denyPolicy(`"device:zbulb": [delete]`))
	if _, err := runPolicyCLI(t, rig.dir, "device", "delete", "zbulb", "--ignore-idle"); err == nil || !strings.HasPrefix(err.Error(), "policy_denied") {
		t.Errorf("not loaded and denied: err = %v, want the policy first", err)
	}
}
