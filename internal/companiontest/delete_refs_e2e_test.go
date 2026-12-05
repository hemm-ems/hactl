//go:build companion

package companiontest

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// ============================================================================
// The delete checks' reference search over every source (#217, #228, #229;
// D-284..D-287), through the real companion: a helper's options, an ESPHome
// node file and the energy configuration each block `ent delete` of a ghost;
// a helper's options block `device delete`; `ref scan` lists an energy row;
// `ref validate` reports a reference to a real restored ghost as `ghost`.
// Each reference is written the way it is in a real house — the helper and
// the energy configuration by HA's own APIs, the node file into /config.
// ============================================================================

// waitForRefusal re-runs args until the output contains want — HA saves
// core.config_entries about a second after a flow ends (its debounced save),
// and the companion reads the file — and fails with the last output if it
// never does.
func waitForRefusal(t *testing.T, want string, args ...string) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, err := runHactlE2E(t, args...)
		if err != nil && strings.Contains(out, want) {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v never refused naming %q: err=%v\n%s", args, want, err, out)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// waitEntriesForget registers a cleanup that, once the helper entries created
// after it are deleted (cleanups run last-in first-out), waits until the
// companion no longer finds entityID in any entry's options: HA saves
// core.config_entries about a second after a delete too, and the next test
// in the tier must not inherit the stale reference.
func waitEntriesForget(t *testing.T, entityID string) {
	t.Helper()
	t.Cleanup(func() {
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			// Not runHactlE2E: its t.Context() is cancelled in a cleanup.
			cmd := exec.CommandContext(context.Background(), hactlBin, //nolint:gosec // binary built from source in TestMain
				"--dir", instanceDir, "ref", "scan", entityID, "--json", "--tokensmax", "0")
			cmd.Env = append(os.Environ(), "HACTL_MANUAL_MODE=off")
			stdout, err := cmd.Output()
			var rows []struct {
				Source string `json:"source"`
			}
			if err == nil && json.Unmarshal(stdout, &rows) == nil &&
				!slices.ContainsFunc(rows, func(r struct {
					Source string `json:"source"`
				}) bool {
					return r.Source == "entries"
				}) {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Errorf("cleanup: the companion still finds %s in a config entry's options", entityID)
	})
}

// TestE2EEntDeleteBlockedByAHelperOption — a template helper whose state
// template names a ghost script blocks `ent delete` of it, naming the config
// entry; --force-refs deletes it (D-284).
func TestE2EEntDeleteBlockedByAHelperOption(t *testing.T) {
	const key = "e2e_ghost_optref"
	const ghost = "script." + key
	makeGhostScript(t, key)
	assertNoGhostCleanup(t, ghost)
	waitEntriesForget(t, ghost)
	refSrcFlow(t, "template", map[string]any{"next_step_id": "sensor"},
		map[string]any{"name": "e2e optref reader", "state": "{{ states('" + ghost + "') }}"})

	out := waitForRefusal(t, `(template "e2e optref reader")`, "ent", "delete", ghost)
	t.Logf("ent delete %s (helper option), preview:\n%s", ghost, out)
	if !strings.Contains(out, "still referenced") || !strings.Contains(out, "--force-refs") {
		t.Errorf("the refusal does not say why or how past it:\n%s", out)
	}
	if out, err := runHactlE2E(t, "ent", "delete", "--confirm", ghost); err == nil || !strings.Contains(out, "config_entry:") {
		t.Errorf("--confirm was not blocked: %v\n%s", err, out)
	}
	if !registryHas(t, ghost) {
		t.Fatalf("%s left the registry although the delete was blocked", ghost)
	}
	if out, err := runHactlE2E(t, "ent", "delete", "--confirm", "--force-refs", ghost); err != nil ||
		!strings.Contains(out, "deleted registry entry "+ghost) {
		t.Fatalf("--force-refs: %v\n%s", err, out)
	}
	assertNoGhost(t, ghost)
}

// TestE2EEntDeleteBlockedByAnESPHomeNode — an ESPHome node file that imports a
// ghost's state blocks `ent delete` of it, naming the file (D-284).
func TestE2EEntDeleteBlockedByAnESPHomeNode(t *testing.T) {
	const key = "e2e_ghost_espref"
	const ghost = "script." + key
	const dir = "esphome/e2e_delrefs"
	makeGhostScript(t, key)
	assertNoGhostCleanup(t, ghost)
	node := "esphome:\n  name: e2e-delrefs\nbinary_sensor:\n  - platform: homeassistant\n    id: g\n    entity_id: " + ghost + "\n"
	cmd := exec.CommandContext(t.Context(), "docker", "exec", "-i", "hactl-companion-test-ha", "sh", "-c",
		"mkdir -p /config/"+dir+" && cat > /config/"+dir+"/node.yaml")
	cmd.Stdin = strings.NewReader(node)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: writing the node file: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "exec", "hactl-companion-test-ha", "rm", "-rf", "/config/"+dir).Run()
	})

	out, err := runHactlE2E(t, "ent", "delete", "--confirm", ghost)
	t.Logf("ent delete --confirm %s (esphome), err=%v:\n%s", ghost, err, out)
	if err == nil || !strings.Contains(out, dir+"/node.yaml") || !strings.Contains(out, "--force-refs") {
		t.Fatalf("an ESPHome reference did not block the delete: %v\n%s", err, out)
	}
	if !registryHas(t, ghost) {
		t.Fatalf("%s left the registry although the delete was blocked", ghost)
	}
}

// saveEnergyPrefs saves an energy configuration through HA's own API and
// restores the one before it on cleanup (or an empty one: energy/save_prefs
// has no delete, so "never set up" cannot come back).
func saveEnergyPrefs(t *testing.T, prefs map[string]any) {
	t.Helper()
	ws := haapi.NewWSClient(haURL, haToken)
	if err := ws.Connect(t.Context()); err != nil {
		t.Fatalf("fixture: connecting to HA: %v", err)
	}
	before, err := ws.EnergyPrefsDocument(t.Context())
	_ = ws.Close()
	restore := map[string]any{"energy_sources": []any{}, "device_consumption": []any{}, "device_consumption_water": []any{}}
	if err == nil {
		for k := range restore {
			if v, ok := before[k]; ok && v != nil {
				restore[k] = v
			}
		}
	}
	haWSCommand(t, "energy/save_prefs", prefs)
	t.Cleanup(func() { haWSCommand(t, "energy/save_prefs", restore) })
}

// TestE2EEntDeleteBlockedByAnEnergyPref — #228: an energy configuration that
// names a ghost blocks `ent delete` of it with the energy path, and `ref scan`
// lists the row (D-285).
func TestE2EEntDeleteBlockedByAnEnergyPref(t *testing.T) {
	const key = "e2e_ghost_energyref"
	const ghost = "script." + key
	makeGhostScript(t, key)
	assertNoGhostCleanup(t, ghost)
	saveEnergyPrefs(t, map[string]any{"device_consumption": []any{map[string]any{"stat_consumption": ghost}}})

	const where = "energy: device_consumption[0].stat_consumption"
	for _, extra := range [][]string{nil, {"--confirm"}} {
		out, err := runHactlE2E(t, append([]string{"ent", "delete", ghost}, extra...)...)
		t.Logf("ent delete %s %v (energy), err=%v:\n%s", ghost, extra, err, out)
		if err == nil || !strings.Contains(out, where) || !strings.Contains(out, "--force-refs") {
			t.Errorf("%v: an energy reference did not block the delete: %v\n%s", extra, err, out)
		}
	}
	if !registryHas(t, ghost) {
		t.Fatalf("%s left the registry although the delete was blocked", ghost)
	}

	stdout, stderr, err := runHactlE2EStreams(t, "ref", "scan", ghost, "--json", "--tokensmax", "0")
	if err != nil {
		t.Fatalf("ref scan --json: %v\n%s\n%s", err, stdout, stderr)
	}
	var rows []map[string]any
	if jsonErr := json.Unmarshal([]byte(stdout), &rows); jsonErr != nil {
		t.Fatalf("ref scan --json is not an array: %v\n%s", jsonErr, stdout)
	}
	found := false
	for _, r := range rows {
		if r["source"] == "energy" && r["path"] == "device_consumption[0].stat_consumption" {
			found = true
		}
	}
	if !found {
		t.Errorf("ref scan %s lists no energy row: %v", ghost, rows)
	}
	if text, _ := runHactlE2E(t, "ref", "scan", ghost); !strings.Contains(text, " · energy") {
		t.Errorf("ref scan's header does not name the energy configuration:\n%s", text)
	}
}

// TestE2EDeviceDeleteBlockedByAHelperOption — a min_max helper over the
// sensor of a removable device blocks `device delete`, naming the entry; the
// preview with --force-refs counts the hit in the widened scope (D-284).
func TestE2EDeviceDeleteBlockedByAHelperOption(t *testing.T) {
	deviceID, entityID := scrapeDevice(t)
	waitEntriesForget(t, entityID)
	refSrcFlow(t, "min_max", map[string]any{"name": "e2e devdel optref",
		"entity_ids": []string{entityID}, "type": "max", "round_digits": 2})

	out := waitForRefusal(t, `(min_max "e2e devdel optref")`, "device", "delete", deviceID, "--ignore-idle")
	t.Logf("device delete (helper option):\n%s", out)
	if !strings.Contains(out, entityID+" in 1 place(s)") || !strings.Contains(out, "--force-refs") {
		t.Errorf("the refusal does not name the entity and the way past it:\n%s", out)
	}
	if !registryHas(t, entityID) {
		t.Fatalf("%s left the registry although the delete was blocked", entityID)
	}
	out, err := runHactlE2E(t, "device", "delete", deviceID, "--ignore-idle", "--force-refs", "--json")
	if err != nil || !strings.Contains(out, `"references": "1 found in the config files, esphome/, the helpers' options, the energy configuration`) {
		t.Errorf("--force-refs preview: %v\n%s", err, out)
	}
}

// TestE2ERefValidateReportsAGhost — #229 / D-287: an automation that calls a
// real restored ghost is a `ghost` row in `ref validate`, which --ghosts=false
// counts as live.
func TestE2ERefValidateReportsAGhost(t *testing.T) {
	const ghostID = "e2e_validate_ghost"
	const ghost = "automation." + ghostID
	makeGhostAutomation(t, ghostID, "E2E Validate Ghost")
	assertNoGhostCleanup(t, ghost)
	const autoID = "e2e_validate_ghost_caller"
	content := "id: " + autoID + "\nalias: E2E Validate Ghost Caller\nmode: single\n" +
		"triggers:\n  - trigger: time\n    at: \"05:40:00\"\nactions:\n  - action: automation.trigger\n    target:\n      entity_id: " + ghost + "\n"
	if out, err := runHactlE2E(t, "auto", "create", "--confirm", "-f", writeTempYAML(t, autoID+".yaml", content)); err != nil {
		t.Fatalf("auto create: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = runHactlE2E(t, "auto", "delete", "--confirm", autoID) })

	status := func(args ...string) any {
		t.Helper()
		stdout, stderr, err := runHactlE2EStreams(t, append([]string{"ref", "validate", "--json", "--tokensmax", "0"}, args...)...)
		if err != nil {
			t.Fatalf("ref validate --json %v: %v\n%s\n%s", args, err, stdout, stderr)
		}
		var rows []map[string]any
		if jsonErr := json.Unmarshal([]byte(stdout), &rows); jsonErr != nil {
			t.Fatalf("ref validate --json is not an array: %v\n%s", jsonErr, stdout)
		}
		for _, r := range rows {
			if r["entity"] == ghost {
				return r["status"]
			}
		}
		return nil
	}
	if got := status(); got != "ghost" {
		t.Errorf("ref validate: %s has status %v, want ghost", ghost, got)
	}
	if got := status("--ghosts=false"); got != nil {
		t.Errorf("ref validate --ghosts=false: %s is a row (%v), want it counted as live", ghost, got)
	}
}

// TestE2EEntRenameReportsAnEnergyPref — #234 (D-340): `ent rename` of an
// entity the energy configuration uses names the energy path, refuses before
// the registry update, and with --allow-partial renames the entity and reports
// the energy reference skipped — the energy configuration is left as it was.
func TestE2EEntRenameReportsAnEnergyPref(t *testing.T) {
	const source = "sensor.ref234_energy_source"
	const renamed = "sensor.ref234_energy_renamed"
	refSrcFlow(t, "template", map[string]any{"next_step_id": "sensor"},
		map[string]any{"name": "ref234 energy source", "state": "{{ 1 }}"})
	waitForHAState(t, source)
	saveEnergyPrefs(t, map[string]any{"device_consumption": []any{map[string]any{"stat_consumption": source}}})

	const where = "energy: device_consumption[0].stat_consumption (change it in the Energy dashboard)"
	for _, extra := range [][]string{nil, {"--confirm"}} {
		out, err := runHactlE2E(t, append([]string{"ent", "rename", source, renamed}, extra...)...)
		t.Logf("ent rename %v (energy), err=%v:\n%s", extra, err, out)
		if err == nil || !strings.Contains(out, where) || !strings.Contains(out, "Energy dashboard's settings") {
			t.Errorf("%v: the energy reference was not named in a refusal: %v\n%s", extra, err, out)
		}
	}
	if _, _, ok := haStateOf(t, source); !ok {
		t.Fatalf("the refused rename renamed %s anyway", source)
	}

	out, err := runHactlE2E(t, "ent", "rename", source, renamed, "--confirm", "--allow-partial")
	t.Logf("ent rename --confirm --allow-partial (energy), err=%v:\n%s", err, out)
	if err != nil {
		t.Fatalf("ent rename --allow-partial: %v\n%s", err, out)
	}
	for _, want := range []string{"renamed registry entry " + source + " -> " + renamed,
		"skipped: change it in the Energy dashboard", "device_consumption[0].stat_consumption"} {
		if !strings.Contains(out, want) {
			t.Errorf("--allow-partial report lacks %q:\n%s", want, out)
		}
	}
	waitForHAState(t, renamed)

	ws := haapi.NewWSClient(haURL, haToken)
	if err = ws.Connect(t.Context()); err != nil {
		t.Fatalf("connecting to HA: %v", err)
	}
	defer func() { _ = ws.Close() }()
	doc, err := ws.EnergyPrefsDocument(t.Context())
	if err != nil {
		t.Fatalf("energy/get_prefs: %v", err)
	}
	raw, _ := json.Marshal(doc["device_consumption"])
	if !strings.Contains(string(raw), source) {
		t.Errorf("the energy configuration changed although hactl does not write it: %s", raw)
	}
}

// TestE2ERefReplaceReportsAnEnergyPref — #244 (D-359): `ref replace` alone
// reads the energy configuration as `ent rename` does. A statistic the Energy
// dashboard uses is named in the preview and refused, a confirmed run refuses
// before writing, and --allow-partial reports it skipped and leaves the energy
// configuration as it was.
func TestE2ERefReplaceReportsAnEnergyPref(t *testing.T) {
	const source = "sensor.ref244_energy_source"
	const renamed = "sensor.ref244_energy_renamed"
	refSrcFlow(t, "template", map[string]any{"next_step_id": "sensor"},
		map[string]any{"name": "ref244 energy source", "state": "{{ 1 }}"})
	waitForHAState(t, source)
	saveEnergyPrefs(t, map[string]any{"device_consumption": []any{map[string]any{"stat_consumption": source}}})

	const where = "energy: device_consumption[0].stat_consumption (change it in the Energy dashboard)"
	for _, extra := range [][]string{nil, {"--confirm"}} {
		out, err := runHactlE2E(t, append([]string{"ref", "replace", source, renamed}, extra...)...)
		t.Logf("ref replace %v (energy), err=%v:\n%s", extra, err, out)
		if err == nil || !strings.Contains(out, where) || !strings.Contains(out, "nothing was renamed") {
			t.Errorf("%v: the energy reference was not named in a refusal: %v\n%s", extra, err, out)
		}
	}

	out, err := runHactlE2E(t, "ref", "replace", source, renamed, "--confirm", "--allow-partial")
	t.Logf("ref replace --confirm --allow-partial (energy), err=%v:\n%s", err, out)
	if err != nil {
		t.Fatalf("ref replace --allow-partial: %v\n%s", err, out)
	}
	for _, want := range []string{"not written: 1 (energy 1)", "· energy",
		"skipped: change it in the Energy dashboard", "device_consumption[0].stat_consumption"} {
		if !strings.Contains(out, want) {
			t.Errorf("--allow-partial report lacks %q:\n%s", want, out)
		}
	}

	ws := haapi.NewWSClient(haURL, haToken)
	if err = ws.Connect(t.Context()); err != nil {
		t.Fatalf("connecting to HA: %v", err)
	}
	defer func() { _ = ws.Close() }()
	doc, err := ws.EnergyPrefsDocument(t.Context())
	if err != nil {
		t.Fatalf("energy/get_prefs: %v", err)
	}
	raw, _ := json.Marshal(doc["device_consumption"])
	if !strings.Contains(string(raw), source) || strings.Contains(string(raw), renamed) {
		t.Errorf("the energy configuration changed although hactl does not write it: %s", raw)
	}
}

// TestE2EEntDeleteNamesAnUnparseableNodeAsAnException — #247, D-342: an
// ESPHome node file with a real syntax error is skipped by the companion's
// walk as `unparseable`. Its text names the ghost, so the companion cannot rule
// it out (D-347) and the delete still refuses without --allow-partial,
// naming the file once as the one config file that could not be read; with
// --allow-partial the references line says the config files were searched
// except that file — not "only … (config files unread …)", which would claim
// the other files' hits were never looked for.
func TestE2EEntDeleteNamesAnUnparseableNodeAsAnException(t *testing.T) {
	const key = "e2e_ghost_h247"
	const ghost = "script." + key
	const dir = "esphome/e2e_h247"
	const bad = dir + "/bad.yaml"
	makeGhostScript(t, key)
	assertNoGhostCleanup(t, ghost)
	cmd := exec.CommandContext(t.Context(), "docker", "exec", "-i", "hactl-companion-test-ha", "sh", "-c",
		"mkdir -p /config/"+dir+" && cat > /config/"+bad)
	cmd.Stdin = strings.NewReader("sensor:\n  - platform: [\n    entity_id: " + ghost + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: writing %s: %v\n%s", bad, err, out)
	}
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "exec", "hactl-companion-test-ha", "rm", "-rf", "/config/"+dir).Run()
	})

	out, err := runHactlE2E(t, "ent", "delete", ghost)
	t.Logf("ent delete %s (unparseable node), err=%v:\n%s", ghost, err, out)
	if err == nil || !strings.Contains(out, "1 config file(s) could not be read") ||
		!strings.Contains(out, bad+": unparseable") || strings.Count(out, bad) != 1 {
		t.Fatalf("the refusal does not name the one unparseable file once: %v\n%s", err, out)
	}

	stdout, stderr, err := runHactlE2EStreams(t, "ent", "delete", ghost, "--allow-partial", "--json", "--tokensmax", "0")
	if err != nil {
		t.Fatalf("--allow-partial preview: %v\n%s\n%s", err, stdout, stderr)
	}
	var doc struct {
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("preview --json: %v\n%s", err, stdout)
	}
	ref, _ := doc.Details["references"].(string)
	t.Logf("references = %q", ref)
	if !strings.HasPrefix(ref, "none found in the config files except "+bad+" (unparseable), esphome/, ") ||
		strings.Contains(ref, "only ") || strings.Contains(ref, "config files unread") || strings.Count(ref, bad) != 1 {
		t.Errorf("references = %q, want the config files searched except %s", ref, bad)
	}
	if !registryHas(t, ghost) {
		t.Fatalf("%s left the registry although nothing was confirmed", ghost)
	}
}

// TestE2EEntDeleteIgnoresANodeThatCannotNameTheID — #247 item 3, D-347, the
// real-house case end to end: an ESPHome node with a prose line missing its
// `#` (and the `- <<: !include` items the real one had) is unparseable, and its
// text does not contain the ghost. hactl sends the id, the companion answers
// `mentions: false`, and the delete previews WITHOUT --allow-partial — naming
// the node as unread, in the text and in --json, never as searched.
func TestE2EEntDeleteIgnoresANodeThatCannotNameTheID(t *testing.T) {
	const key = "e2e_ghost_h247m"
	const ghost = "script." + key
	const dir = "esphome/e2e_h247m"
	const bad = dir + "/node.yaml"
	makeGhostScript(t, key)
	assertNoGhostCleanup(t, ghost)
	cmd := exec.CommandContext(t.Context(), "docker", "exec", "-i", "hactl-companion-test-ha", "sh", "-c",
		"mkdir -p /config/"+dir+" && cat > /config/"+bad)
	cmd.Stdin = strings.NewReader("esphome:\n  name: node\npackages:\n  - <<: !include common.yaml\n" +
		"this note lost its hash\nsensor:\n  - platform: homeassistant\n    entity_id: sensor.outdoor\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: writing %s: %v\n%s", bad, err, out)
	}
	t.Cleanup(func() {
		_ = exec.CommandContext(context.Background(), "docker", "exec", "hactl-companion-test-ha", "rm", "-rf", "/config/"+dir).Run()
	})
	clause := bad + " unread (unparseable) but its text does not contain " + ghost

	out, err := runHactlE2E(t, "ent", "delete", ghost)
	t.Logf("ent delete %s (node that cannot name it), err=%v:\n%s", ghost, err, out)
	if err != nil || !strings.Contains(out, clause) || strings.Contains(out, "could not be read") {
		t.Fatalf("the preview refused, or did not name the node as unread: %v\n%s", err, out)
	}

	stdout, stderr, err := runHactlE2EStreams(t, "ent", "delete", ghost, "--json", "--tokensmax", "0")
	if err != nil {
		t.Fatalf("--json preview: %v\n%s\n%s", err, stdout, stderr)
	}
	var doc struct {
		Details map[string]any `json:"details"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("preview --json: %v\n%s", err, stdout)
	}
	ref, _ := doc.Details["references"].(string)
	t.Logf("references = %q", ref)
	if !strings.HasPrefix(ref, "none found in the config files, esphome/, ") || !strings.HasSuffix(ref, "("+clause+")") ||
		strings.Contains(ref, " except ") || strings.Contains(ref, "only ") {
		t.Errorf("references = %q, want the config files searched and the node named last as unread", ref)
	}
	if !registryHas(t, ghost) {
		t.Fatalf("%s left the registry although nothing was confirmed", ghost)
	}
}
