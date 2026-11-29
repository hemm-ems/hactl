//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// D-310 end to end: `ref validate` over a real companion (v2026.11.4, #169)
// reads the ESPHome node files and the helpers' options, so a reference that
// only an ESPHome node or a helper's options hold is found dangling once its
// entity is gone. The helper is written by Home Assistant's own config flow,
// so its options look the way HA writes them.

const (
	refValEntity  = "sensor.ref310v_source"
	refValESPDir  = "esphome/ref310v"
	refValESPNode = refValESPDir + "/node.yaml"
	refValMinMax  = "ref310v max"
)

const refValNode = `esphome:
  name: ref310v-node
sensor:
  - platform: homeassistant
    id: src
    entity_id: sensor.ref310v_source
`

func refValWriteESPHome(t *testing.T) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "docker", "exec", "-i", "hactl-companion-test-ha", "sh", "-c",
		"mkdir -p /config/"+refValESPDir+" && cat > /config/"+refValESPNode)
	cmd.Stdin = strings.NewReader(refValNode)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: writing %s: %v\n%s", refValESPNode, err, out)
	}
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "exec", "hactl-companion-test-ha",
			"rm", "-rf", "/config/"+refValESPDir).Run()
	})
}

// refValRow is one row of `ref validate --json`.
type refValRow struct {
	Source   string `json:"source"`
	Location string `json:"location"`
	Path     string `json:"path"`
	Entity   string `json:"entity"`
	Status   string `json:"status"`
}

// TestE2ERefValidateFindsESPHomeAndHelperOptionReferences: a template sensor
// helper is referenced by a min_max helper's options and by an ESPHome node,
// and by nothing in the include graph; once the template helper is deleted,
// validate reports both references dangling, each with its source, and the
// text names what it searched — entries as helper entries.
func TestE2ERefValidateFindsESPHomeAndHelperOptionReferences(t *testing.T) {
	tpl := refSrcFlow(t, "template", map[string]any{"next_step_id": "sensor"},
		map[string]any{"name": "ref310v source", "state": "{{ 1 }}"})
	waitForHAState(t, refValEntity)
	minmax := refSrcFlow(t, "min_max", map[string]any{"name": refValMinMax,
		"entity_ids": []string{refValEntity}, "type": "max", "round_digits": 2})
	refValWriteESPHome(t)
	if status, body := w1HARest(t, http.MethodDelete, "/api/config/config_entries/entry/"+tpl, nil); status != http.StatusOK {
		t.Fatalf("fixture: deleting the template helper: %d %s", status, body)
	}
	entryLoc := "config_entry:" + minmax

	// HA saves core.config_entries about a second after a flow ends, and
	// removes the deleted helper's state as it unloads it.
	var mine map[string]refValRow
	deadline := time.Now().Add(30 * time.Second)
	for {
		stdout, stderr, err := runHactlE2EStreams(t, "ref", "validate", "--json", "--allow-partial", "--tokensmax", "0")
		if err != nil {
			t.Fatalf("ref validate --json: %v\n%s\n%s", err, stdout, stderr)
		}
		var rows []refValRow
		if jerr := json.Unmarshal([]byte(stdout), &rows); jerr != nil {
			t.Fatalf("ref validate --json is not a bare array (D-7): %v\n%s", jerr, stdout)
		}
		mine = map[string]refValRow{}
		for _, r := range rows {
			if r.Entity == refValEntity {
				mine[r.Source] = r
			}
		}
		if mine["entries"].Status == "dangling" && mine["esphome"].Status == "dangling" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ref validate never reported %s dangling from both esphome and entries: %+v", refValEntity, mine)
		}
		time.Sleep(time.Second)
	}
	if e := mine["entries"]; e.Location != entryLoc || e.Path != "options.entity_ids[0]" {
		t.Errorf("entries row = %+v, want %s options.entity_ids[0]", e, entryLoc)
	}
	if e := mine["esphome"]; e.Location != refValESPNode || e.Path != "sensor[0].entity_id" {
		t.Errorf("esphome row = %+v, want %s sensor[0].entity_id", e, refValESPNode)
	}
	if _, ok := mine["config"]; ok || len(mine) != 2 {
		t.Errorf("rows for %s = %+v, want the esphome and entries rows alone", refValEntity, mine)
	}

	text, err := runHactlE2E(t, "ref", "validate", "--allow-partial", "--tokensmax", "0")
	if err != nil {
		t.Fatalf("ref validate: %v\n%s", err, text)
	}
	for _, want := range []string{
		"searched: config ", " · esphome ", " helper entries · dashboards ",
		"not validated: the options of config entries other than helpers",
		entryLoc + ` (min_max "` + refValMinMax + `")`, refValESPNode,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("ref validate text lacks %q:\n%s", want, text)
		}
	}
}
