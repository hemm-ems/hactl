//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// D-263 (#199) end to end: grep, ref scan and ent rename over a real companion
// that searches the ESPHome node files and the options of config entries, with
// a helper Home Assistant itself wrote through its config-flow API — the only
// tier where the entry file looks the way HA writes it, about a second after
// the flow ends (its debounced save).

const (
	refSrcEntity  = "sensor.ref199h_source"
	refSrcRenamed = "sensor.ref199h_renamed"
	refSrcAutoID  = "ref199h_watch"
	refSrcESPDir  = "esphome/ref199h"
	refSrcESPNode = refSrcESPDir + "/node.yaml"
)

const refSrcAutomation = `id: ref199h_watch
alias: ref199h watch
triggers:
  - trigger: state
    entity_id: sensor.ref199h_source
actions:
  - delay: "00:00:01"
`

const refSrcNode = `esphome:
  name: ref199h-node
sensor:
  - platform: homeassistant
    id: src
    entity_id: sensor.ref199h_source
`

// refSrcFlow runs a config flow to its end through HA's REST API and returns
// the new entry's id, deleted on cleanup.
func refSrcFlow(t *testing.T, handler string, steps ...map[string]any) string {
	t.Helper()
	res := w1FlowStep(t, "/api/config/config_entries/flow", map[string]any{"handler": handler, "show_advanced_options": false})
	flowID, _ := res["flow_id"].(string)
	if flowID == "" {
		t.Fatalf("fixture: %s flow did not start: %v", handler, res)
	}
	for _, step := range steps {
		res = w1FlowStep(t, "/api/config/config_entries/flow/"+flowID, step)
	}
	result, _ := res["result"].(map[string]any)
	entryID, _ := result["entry_id"].(string)
	if res["type"] != "create_entry" || entryID == "" {
		t.Fatalf("fixture: %s flow did not create an entry: %v", handler, res)
	}
	t.Cleanup(func() { w1HARest(t, http.MethodDelete, "/api/config/config_entries/entry/"+entryID, nil) })
	return entryID
}

// refSrcWriteESPHome writes the node file into the shared /config volume
// directly: no hactl or companion route writes under esphome/, which is the
// point of the source.
func refSrcWriteESPHome(t *testing.T) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "docker", "exec", "-i", "hactl-companion-test-ha", "sh", "-c",
		"mkdir -p /config/"+refSrcESPDir+" && cat > /config/"+refSrcESPNode)
	cmd.Stdin = strings.NewReader(refSrcNode)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: writing %s: %v\n%s", refSrcESPNode, err, out)
	}
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "exec", "hactl-companion-test-ha",
			"rm", "-rf", "/config/"+refSrcESPDir).Run()
	})
}

// refSrcGrepDoc is the part of `grep --json` the assertions read.
type refSrcGrepDoc struct {
	Hits []struct {
		Source   string `json:"source"`
		Location string `json:"location"`
		Path     string `json:"path"`
		EntryID  string `json:"entry_id"`
		Domain   string `json:"domain"`
	} `json:"hits"`
	Searched []struct {
		Source  string `json:"source"`
		Files   *int   `json:"files"`
		Entries *int   `json:"entries"`
		Present bool   `json:"present"`
		Scope   string `json:"scope"`
	} `json:"searched"`
}

// refSrcSources is the set of sources a document's hits came from, each
// with the location it named.
func refSrcSources(t *testing.T, args ...string) (map[string][]string, string) {
	t.Helper()
	stdout, stderr, err := runHactlE2EStreams(t, append(args, "--json", "--tokensmax", "0")...)
	if err != nil {
		t.Fatalf("hactl %v: %v\n%s\n%s", args, err, stdout, stderr)
	}
	var rows []struct {
		Source   string `json:"source"`
		Location string `json:"location"`
	}
	if args[0] == "grep" {
		var doc refSrcGrepDoc
		if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
			t.Fatalf("grep --json: %v\n%s", err, stdout)
		}
		for _, h := range doc.Hits {
			rows = append(rows, struct {
				Source   string `json:"source"`
				Location string `json:"location"`
			}{h.Source, h.Location})
		}
	} else if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatalf("ref scan --json is not a bare array (D-7): %v\n%s", err, stdout)
	}
	out := map[string][]string{}
	for _, r := range rows {
		out[r.Source] = append(out[r.Source], r.Location)
	}
	return out, stdout
}

// TestE2ERefSourcesFindESPHomeAndHelperOptions: one id referenced from an
// automation, an ESPHome node and a min_max helper's options. grep and ref
// scan find all three and say what they searched; ent rename refuses without
// --allow-partial before the registry write, and with it rewrites the
// automation alone.
func TestE2ERefSourcesFindESPHomeAndHelperOptions(t *testing.T) {
	entryLoc := "config_entry:" + refSrcSeed(t)
	refSrcAssertScan(t, entryLoc)
	refSrcAssertGrep(t, entryLoc)
	refSrcAssertRename(t, strings.TrimPrefix(entryLoc, "config_entry:"), entryLoc)
}

// refSrcSeed creates the three references and returns the min_max entry id
// once HA's debounced save has made it visible to the companion.
func refSrcSeed(t *testing.T) string {
	t.Helper()
	// The entity to rename: a template sensor helper, so it has a registry
	// row HA lets hactl rename.
	refSrcFlow(t, "template", map[string]any{"next_step_id": "sensor"},
		map[string]any{"name": "ref199h source", "state": "{{ 1 }}"})
	waitForHAState(t, refSrcEntity)
	// The reference in a helper's options, written by HA.
	minmax := refSrcFlow(t, "min_max", map[string]any{"name": "ref199h minmax",
		"entity_ids": []string{refSrcEntity}, "type": "max", "round_digits": 2})
	refSrcWriteESPHome(t)

	auto := filepath.Join(t.TempDir(), "auto.yaml")
	if err := os.WriteFile(auto, []byte(refSrcAutomation), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runHactlE2E(t, "auto", "create", "--confirm", "-f", auto); err != nil {
		t.Fatalf("auto create: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = runHactlE2E(t, "auto", "delete", refSrcAutoID, "--confirm") })

	// HA saves core.config_entries about a second after the flow ends.
	deadline := time.Now().Add(20 * time.Second)
	for {
		scan, _ := refSrcSources(t, "ref", "scan", refSrcEntity)
		if slices.Contains(scan["entries"], "config_entry:"+minmax) {
			return minmax
		}
		if time.Now().After(deadline) {
			t.Fatalf("the min_max entry's options never showed up in ref scan: %v", scan)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// refSrcAssertScan: ref scan finds all three sources, each with its own
// location, and names what it searched above the table.
func refSrcAssertScan(t *testing.T, entryLoc string) {
	t.Helper()
	scan, _ := refSrcSources(t, "ref", "scan", refSrcEntity)
	if !slices.Contains(scan["config"], "automations.yaml") || !slices.Contains(scan["esphome"], refSrcESPNode) ||
		!slices.Contains(scan["entries"], entryLoc) {
		t.Fatalf("ref scan %s: want automations.yaml, %s and %s, got %v", refSrcEntity, refSrcESPNode, entryLoc, scan)
	}
	text, err := runHactlE2E(t, "ref", "scan", refSrcEntity)
	if err != nil {
		t.Fatalf("ref scan: %v\n%s", err, text)
	}
	for _, want := range []string{"searched: config ", " · esphome ", " · entries ", `(min_max "ref199h minmax")`} {
		if !strings.Contains(text, want) {
			t.Errorf("ref scan text missing %q:\n%s", want, text)
		}
	}
}

// refSrcAssertGrep: grep finds the same three and reports `searched` with
// counts, the entries source scoped to helpers.
func refSrcAssertGrep(t *testing.T, entryLoc string) {
	t.Helper()
	grep, raw := refSrcSources(t, "grep", "ref199h_source")
	if !slices.Contains(grep["config"], "automations.yaml") || !slices.Contains(grep["esphome"], refSrcESPNode) ||
		!slices.Contains(grep["entries"], entryLoc) {
		t.Errorf("grep ref199h_source: want automations.yaml, %s and %s, got %v", refSrcESPNode, entryLoc, grep)
	}
	var doc refSrcGrepDoc
	_ = json.Unmarshal([]byte(raw), &doc)
	seen := map[string]bool{}
	for _, s := range doc.Searched {
		seen[s.Source] = true
		if s.Source == "entries" && (s.Scope != "helpers" || s.Entries == nil || *s.Entries < 2) {
			t.Errorf("grep's entries row %+v, want scope helpers counting at least the two helpers", s)
		}
		if s.Source == "esphome" && (!s.Present || s.Files == nil || *s.Files < 1) {
			t.Errorf("grep's esphome row %+v, want the seeded node counted", s)
		}
	}
	for _, src := range []string{"config", "esphome", "entries", "dashboard"} {
		if !seen[src] {
			t.Errorf("grep --json searched lacks %s: %+v", src, doc.Searched)
		}
	}
	text, err := runHactlE2E(t, "grep", "ref199h_source", "--tokensmax", "0")
	if err != nil || !strings.Contains(text, "searched: config ") || !strings.Contains(text, " helper entries") {
		t.Errorf("grep text does not name what it searched (err %v):\n%s", err, text)
	}
}

// refSrcAssertRename: without --allow-partial the rename refuses before the
// registry write; with it the automation is rewritten and the node and the
// entry keep the old id, reported skipped.
func refSrcAssertRename(t *testing.T, minmax, entryLoc string) {
	t.Helper()
	out, err := runHactlE2E(t, "ent", "rename", refSrcEntity, refSrcRenamed, "--confirm")
	if err == nil {
		t.Fatalf("ent rename over esphome and entries references must refuse:\n%s", out)
	}
	for _, want := range []string{"esphome (reflash needed)", "config entry " + minmax + " (use the options flow)", "--allow-partial"} {
		if !strings.Contains(out, want) {
			t.Errorf("refusal missing %q:\n%s", want, out)
		}
	}
	if _, _, ok := haStateOf(t, refSrcEntity); !ok {
		t.Fatalf("the refused rename renamed the registry entity anyway")
	}
	if !strings.Contains(readConfigFileE2E(t, "automations.yaml"), "entity_id: "+refSrcEntity) {
		t.Fatalf("the refused rename rewrote automations.yaml")
	}

	out, err = runHactlE2E(t, "ent", "rename", refSrcEntity, refSrcRenamed, "--confirm", "--allow-partial")
	if err != nil {
		t.Fatalf("ent rename --allow-partial: %v\n%s", err, out)
	}
	for _, want := range []string{"skipped: esphome (reflash needed)", "skipped: config entry " + minmax} {
		if !strings.Contains(out, want) {
			t.Errorf("--allow-partial report missing %q:\n%s", want, out)
		}
	}
	waitForHAState(t, refSrcRenamed)
	if cfg := readConfigFileE2E(t, "automations.yaml"); !strings.Contains(cfg, "entity_id: "+refSrcRenamed) {
		t.Errorf("automations.yaml was not rewritten:\n%s", cfg)
	}
	left, _ := refSrcSources(t, "ref", "scan", refSrcEntity)
	if len(left["config"]) != 0 || !slices.Contains(left["esphome"], refSrcESPNode) || !slices.Contains(left["entries"], entryLoc) {
		t.Errorf("after the partial rename the old id should remain only in esphome and the entry, got %v", left)
	}
}
