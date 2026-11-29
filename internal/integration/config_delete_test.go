//go:build integration

package integration

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/hatest"
)

// TestConfigDeletePreviewOnARealEntry — #221 / D-286 against a real Home
// Assistant, read back from HA's own registries (H-12), on an instance of its
// own (it deletes the kitchen_sink entry):
//
//   - this tier has no companion, so the reference search is partial and the
//     preview refuses until --allow-partial (D-284);
//   - the preview's devices_removed and entities_removed are what HA's
//     registries list for the entry, counted whole and capped at 20 names;
//     the template helper attached to the hub is entities_detached; the
//     loaded entry is warned about; the undo is stated; nothing is written;
//   - confirmed, exactly those devices and entities are gone, and the helper
//     stays with device_id null.
func TestConfigDeletePreviewOnARealEntry(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("devdelete"))
	waitForRunning(t, inst)
	o := &deviceOracle{t: t, inst: inst, ws: &matchedWS{rawWS: dialRawWS(t, inst.URL(), inst.Token())}}

	ks := o.entryID("kitchen_sink")
	hub := o.waitDevice("hub")
	o.attachTemplate(str(hub["id"]))
	helper, ok := o.entityByUID("template", "")
	if !ok {
		t.Fatal("fixture: the template helper on the hub is not registered")
	}
	var wantDevices, wantEntities []string
	for _, d := range o.devices() {
		if d["config_entry_id"] == ks {
			wantDevices = append(wantDevices, str(d["id"]))
		}
	}
	for _, e := range o.entities() {
		if e["config_entry_id"] == ks {
			wantEntities = append(wantEntities, str(e["entity_id"]))
		}
	}

	out, err := runHactlDirErr(t, inst.Dir(), "config", "delete", ks)
	if err == nil || !strings.Contains(err.Error(), "--allow-partial") || !strings.Contains(err.Error(), "config files could not be read") {
		t.Fatalf("without a companion the preview must refuse as partial: %v\n%s", err, out)
	}

	out = runHactlDir(t, inst.Dir(), "config", "delete", ks, "--allow-partial", "--json")
	t.Logf("config delete %s --allow-partial --json:\n%s", ks, out)
	var doc map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &doc); jsonErr != nil {
		t.Fatalf("not one JSON object: %v\n%s", jsonErr, out)
	}
	d, _ := doc["details"].(map[string]any)
	assertCapped := func(key string, want []string) {
		t.Helper()
		m, _ := d[key].(map[string]any)
		shown := strs(m["shown"])
		if m["count"] != float64(len(want)) || len(shown) != min(len(want), 20) {
			t.Errorf("%s = count %v, %d shown; HA lists %d", key, m["count"], len(shown), len(want))
		}
		for _, s := range shown {
			if !slices.Contains(want, s) {
				t.Errorf("%s names %s, which HA does not list for the entry", key, s)
			}
		}
	}
	assertCapped("devices_removed", wantDevices)
	assertCapped("entities_removed", wantEntities)
	if det, _ := d["entities_detached"].(map[string]any); !slices.Equal(strs(det["shown"]), []string{str(helper["entity_id"])}) {
		t.Errorf("entities_detached = %v, want the template helper %v", det, helper["entity_id"])
	}
	if st, _ := d["state"].(string); !strings.HasPrefix(st, "loaded") || !strings.Contains(st, "warning") {
		t.Errorf("state = %q, want loaded with a warning", st)
	}
	if ref, _ := d["references"].(string); !strings.HasPrefix(ref, "none found in only ") || !strings.Contains(ref, "config files unread") {
		t.Errorf("references = %q", ref)
	}
	if u, _ := d["undo"].(string); !strings.Contains(u, "new entry") {
		t.Errorf("undo = %q", u)
	}
	if o.entryID("kitchen_sink") != ks {
		t.Fatal("the preview deleted the entry")
	}

	out = runHactlDir(t, inst.Dir(), "config", "delete", ks, "--allow-partial", "--confirm")
	t.Logf("--confirm:\n%s", out)
	if strings.Contains(out, "still registered") {
		t.Errorf("the read-back found leftovers:\n%s", out)
	}
	o.waitEntryGone(ks)
	assertDeviceRemovedInHA(t, o, wantDevices, wantEntities)
	kept, ok := o.entityByUID("template", "")
	if !ok || kept["device_id"] != nil {
		t.Errorf("the template helper after the delete: %v (present %v), want kept with device_id null", kept, ok)
	}
}

// waitEntryGone waits until the entry list no longer has id.
func (o *deviceOracle) waitEntryGone(id string) {
	o.t.Helper()
	for range 60 {
		gone := true
		for _, e := range o.configEntries() {
			if e["entry_id"] == id {
				gone = false
			}
		}
		if gone {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	o.t.Fatalf("entry %s is still listed after its delete", id)
}
