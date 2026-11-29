//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/hatest"
)

// zhaBulbIEEE and zhaBulbID are the zhadevice fixture's seeded ZHA device.
const (
	zhaBulbIEEE = "00:0d:6f:00:0a:90:69:e8"
	zhaBulbID   = "dev0000000000000000000000zbulb"
)

// TestDeviceDeleteZHAWithoutARadio — #226 against a real Home Assistant, as
// far as one without a Zigbee radio goes (D-289, D-290, D-293). The fixture's
// ZHA entry points at a closed socket, so ZHA never loads; asked of HA
// directly, never through hactl (H-12):
//
//   - the entry is not loaded and does not support device removal, and the
//     seeded device comes back from config/device_registry/list with its
//     identifier as a [domain, id] list, the IEEE address lower-case and
//     colon-separated;
//   - HA's own answer to zha.remove while ZHA has no gateway is a 400 naming
//     ZHA as not loaded (the source's no_gateway), and the device stays.
//
// Then through hactl: `device show` prints the identifier, and `device
// delete` refuses the device, preview and --confirm alike, with the entry's
// state and HA's words, before anything is sent. A removal ZHA performs
// needs a radio and is the unit tier's (TestDeviceDeleteZHAConfirmRemoves).
func TestDeviceDeleteZHAWithoutARadio(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("zhadevice"))
	waitForRunning(t, inst)
	o := &deviceOracle{t: t, inst: inst, ws: &matchedWS{rawWS: dialRawWS(t, inst.URL(), inst.Token())}}
	dir := inst.Dir()

	var entry map[string]any
	deadline := time.Now().Add(60 * time.Second)
	for {
		for _, e := range o.configEntries() {
			if e["domain"] == "zha" {
				entry = e
			}
		}
		// Wait out the first setup attempt: "setup_in_progress" and
		// "not_loaded" are where it starts.
		if st := str(entry["state"]); st != "" && st != "setup_in_progress" && st != "not_loaded" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the ZHA entry never left its first setup: %v", entry)
		}
		time.Sleep(time.Second)
	}
	state := str(entry["state"])
	t.Logf("observed: the ZHA entry without a radio is %q", state)
	if state == "loaded" || entry["supports_remove_device"] != false {
		t.Fatalf("ZHA entry = %v, want not loaded and no device removal", entry)
	}
	dev := o.deviceByID(zhaBulbID)
	if got, _ := json.Marshal(dev["identifiers"]); string(got) != `[["zha","`+zhaBulbIEEE+`"]]` {
		t.Fatalf("identifiers on the wire = %s", got)
	}

	code, body := o.rest(http.MethodPost, "/api/services/zha/remove", map[string]any{"ieee": zhaBulbIEEE})
	t.Logf("observed: zha.remove without a gateway answers %d %s", code, body)
	if code != http.StatusBadRequest || !strings.Contains(string(body), "ZHA is not loaded") {
		t.Errorf("zha.remove without a gateway = %d %s, want 400 naming ZHA as not loaded", code, body)
	}
	if !o.hasDevice(zhaBulbID) {
		t.Fatal("zha.remove without a gateway removed the device")
	}

	out := runHactlDir(t, dir, "device", "show", zhaBulbID)
	if !strings.Contains(out, "identifiers: zha "+zhaBulbIEEE+"\n") {
		t.Errorf("device show does not print the identifier:\n%s", out)
	}
	var shown map[string]any
	if err := json.Unmarshal([]byte(runHactlDir(t, dir, "device", "show", zhaBulbID, "--json")), &shown); err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(shown["identifiers"]); string(got) != `[["zha","`+zhaBulbIEEE+`"]]` {
		t.Errorf("device show --json identifiers = %s", got)
	}

	for _, extra := range [][]string{nil, {"--confirm"}, {"--ignore-idle", "--allow-partial", "--confirm"}} {
		out, err := runHactlDirErr(t, dir, append([]string{"device", "delete", zhaBulbID}, extra...)...)
		for _, want := range []string{"is removed through ZHA", "is " + state + ", not loaded", "ZHA is not loaded, so this action cannot be performed"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%v: err = %v, want %q\n%s", extra, err, want, out)
			}
		}
		if strings.Contains(out, "dry-run") {
			t.Errorf("%v: a refusal printed a plan:\n%s", extra, out)
		}
	}
	if !o.hasDevice(zhaBulbID) {
		t.Fatal("the refused device went")
	}
}

// TestDeviceShowIdentifiersMatchHomeAssistant — D-293 on a device HA made
// itself: kitchen_sink's power strip's identifiers, as `device show --json`
// prints them, are the ones config/device_registry/list sends.
func TestDeviceShowIdentifiersMatchHomeAssistant(t *testing.T) {
	inst, o := getDeviceDeleteHA(t)
	var dev map[string]any
	for _, d := range o.devices() {
		if ids, _ := d["identifiers"].([]any); len(ids) > 0 && d["name"] != nil && slices.ContainsFunc(ids, func(p any) bool {
			pair, _ := p.([]any)
			return len(pair) == 2 && pair[0] == "kitchen_sink"
		}) {
			dev = d
			break
		}
	}
	if dev == nil {
		t.Fatal("no kitchen_sink device")
	}
	var shown map[string]any
	if err := json.Unmarshal([]byte(runHactlDir(t, inst.Dir(), "device", "show", str(dev["id"]), "--json")), &shown); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(dev["identifiers"])
	if got, _ := json.Marshal(shown["identifiers"]); string(got) != string(want) {
		t.Errorf("device show identifiers = %s, HA sends %s", got, want)
	}
}
