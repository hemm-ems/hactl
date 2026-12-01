//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// `stats ls` / `stats clear` against a real HA (#200, D-256..D-262).
//
// One rig on statsHA: two mean statistics of sensors that never existed (the
// orphans), one the energy configuration names, one external statistic, and
// one of a sensor the entity registry holds disabled — HA reports that one
// no_state exactly like a gone one (TestOracleValidateStatisticsDisabledSensorIsNoState).
// This tier has no companion, so the reference search is partial: `stats ls
// --orphaned` says "unproven", and `stats clear` needs --allow-partial.
// ---------------------------------------------------------------------------

const (
	statsCLIGoneA  = "sensor.statscli_gone_a"
	statsCLIGoneB  = "sensor.statscli_gone_b"
	statsCLIEnergy = "sensor.statscli_energy"
	statsCLIExt    = "statscli:ext"
)

var (
	statsCLIOnce     sync.Once
	statsCLIDisabled string
)

// statsCLIRig imports the rig's statistics once and saves the energy
// configuration that names statsCLIEnergy.
func statsCLIRig(t *testing.T) *rawWS {
	t.Helper()
	inst := getStatsHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	statsCLIOnce.Do(func() {
		statsCLIDisabled = disabledSunSensor(t, ws)
		// The orphans meant to be cleared are mean statistics: a kWh sum is an
		// energy statistic, which stats clear keeps (D-346).
		importMeanStats(t, ws, statsCLIGoneA, statsCLIGoneB)
		importStats(t, ws, statsCLIEnergy, statsCLIExt, statsCLIDisabled)
		ws.mustSucceed(t, map[string]any{"type": "energy/save_prefs",
			"device_consumption": []any{map[string]any{"stat_consumption": statsCLIEnergy}}})
	})
	if statsCLIDisabled == "" {
		t.Fatal("the stats CLI rig was not built")
	}
	return ws
}

func statsLsRows(t *testing.T, args ...string) map[string]map[string]any {
	t.Helper()
	out, err := runHactlDirErr(t, getStatsHA(t).Dir(), append([]string{"stats", "ls", "--json"}, args...)...)
	if err != nil {
		t.Fatalf("stats ls %v: %v\n%s", args, err, out)
	}
	var rows []map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &rows); jsonErr != nil {
		t.Fatalf("stats ls %v --json is not one array: %v\n%s", args, jsonErr, out)
	}
	byID := map[string]map[string]any{}
	for _, r := range rows {
		id, _ := r["statistic_id"].(string)
		byID[id] = r
	}
	return byID
}

func anyStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

// TestStatsLsOrphanedOnARealInstance — the listing reads HA's own
// validation: the external statistic and the disabled entity's are listed
// plainly and never as orphans, the energy-referenced one is `referenced`
// with the path that names it, and the orphans are `unproven` on a tier the
// config files cannot be searched on.
func TestStatsLsOrphanedOnARealInstance(t *testing.T) {
	statsCLIRig(t)

	all := statsLsRows(t)
	if r := all[statsCLIExt]; r == nil || r["source"] != "statscli" {
		t.Errorf("stats ls: external statistic row %v, want source statscli", r)
	}
	if r := all[statsCLIDisabled]; r == nil || !slices.Contains(anyStrings(r["issues"]), "no_state") {
		t.Errorf("stats ls: disabled %s row %v, want issue no_state", statsCLIDisabled, r)
	}

	orphans := statsLsRows(t, "--orphaned")
	for _, id := range []string{statsCLIExt, statsCLIDisabled} {
		if r, listed := orphans[id]; listed {
			t.Errorf("--orphaned lists %s: %v", id, r)
		}
	}
	for _, id := range []string{statsCLIGoneA, statsCLIGoneB} {
		if r := orphans[id]; r == nil || r["status"] != "unproven" {
			t.Errorf("--orphaned: %s row %v, want status unproven (no companion on this tier)", id, r)
		}
	}
	r := orphans[statsCLIEnergy]
	if r == nil || r["status"] != "referenced" ||
		!slices.Contains(anyStrings(r["references"]), "energy: device_consumption[0].stat_consumption") {
		t.Errorf("--orphaned: %s row %v, want referenced by energy: device_consumption[0].stat_consumption", statsCLIEnergy, r)
	}
}

// TestStatsClearOrphanedRoundTrip — writeback row: the confirmed bulk clear
// is read back from HA's own recorder over raw WebSocket — the orphans' metadata,
// rows and validation gone, the energy-referenced, disabled-entity and
// external statistics still there — and the refused and dry runs before it
// changed nothing.
func TestStatsClearOrphanedRoundTrip(t *testing.T) {
	ws := statsCLIRig(t)
	dir := getStatsHA(t).Dir()
	everything := []string{statsCLIGoneA, statsCLIGoneB, statsCLIEnergy, statsCLIExt, statsCLIDisabled}
	assertAllThere := func(when string) {
		t.Helper()
		got := statsMetadataIDs(t, ws, everything)
		for _, id := range everything {
			if _, ok := got[id]; !ok {
				t.Fatalf("%s: %s left the metadata although nothing was cleared", when, id)
			}
		}
	}

	out, err := runHactlDirErr(t, dir, "stats", "clear", "--orphaned", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "--allow-partial") {
		t.Errorf("without --allow-partial: err = %v, want the partial-search refusal\n%s", err, out)
	}
	assertAllThere("refused (partial search)")

	out, err = runHactlDirErr(t, dir, "stats", "clear", statsCLIDisabled, "--allow-partial", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("named disabled entity: err = %v, want a refusal naming it disabled\n%s", err, out)
	}
	assertAllThere("refused (registered entity)")

	out, err = runHactlDirErr(t, dir, "stats", "clear", "--orphaned", "--allow-partial")
	if err != nil || !strings.Contains(out, "dry-run") {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	assertAllThere("dry run")

	out, err = runHactlDirErr(t, dir, "stats", "clear", "--orphaned", "--allow-partial", "--confirm", "--json")
	if err != nil {
		t.Fatalf("--confirm: %v\n%s", err, out)
	}
	var res map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &res); jsonErr != nil {
		t.Fatalf("--confirm --json is not one object: %v\n%s", jsonErr, out)
	}
	details, _ := res["details"].(map[string]any)
	if details == nil {
		details = res
	}
	cleared := anyStrings(details["cleared"])
	for _, id := range []string{statsCLIGoneA, statsCLIGoneB} {
		if !slices.Contains(cleared, id) {
			t.Errorf("result: cleared %v lacks %s", cleared, id)
		}
	}
	kept, _ := details["kept"].(map[string]any)
	for _, id := range []string{statsCLIEnergy, statsCLIDisabled} {
		if _, ok := kept[id]; !ok {
			t.Errorf("result: kept %v lacks %s", kept, id)
		}
	}

	// HA's own recorder, read back over raw WebSocket — never through hactl.
	got := statsMetadataIDs(t, ws, everything)
	for _, id := range []string{statsCLIGoneA, statsCLIGoneB} {
		if _, there := got[id]; there {
			t.Errorf("%s is still in HA's statistics metadata after the confirmed clear", id)
		}
	}
	for _, id := range []string{statsCLIEnergy, statsCLIDisabled, statsCLIExt} {
		if _, there := got[id]; !there {
			t.Errorf("%s left HA's statistics metadata although the run kept it", id)
		}
	}
	now := time.Now()
	if rows := statsRaw(t, ws, []string{statsCLIGoneA, statsCLIGoneB}, now.Add(-24*time.Hour), now, "hour"); len(rows) != 0 {
		t.Errorf("rows survive the clear: %v", rows)
	}
	issues := validateStatsRaw(t, ws)
	for _, id := range []string{statsCLIGoneA, statsCLIGoneB} {
		if list, named := issues[id]; named {
			t.Errorf("validate_statistics still names %s: %v", id, list)
		}
	}
}

// TestStatsClearMultiChunkCompletesWithSummary — #222 / D-272 / D-273 on a
// real recorder: 110 orphaned statistics are previewed as 3 chunks, cleared
// one chunk at a time with each confirmed gone before the next, and the run
// ends with the summary line and no resume line. HA's metadata, read over raw
// WebSocket, is the proof.
func TestStatsClearMultiChunkCompletesWithSummary(t *testing.T) {
	inst := getStatsHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	ids := make([]string, 0, 110)
	for i := range 110 {
		ids = append(ids, fmt.Sprintf("sensor.statscli_chunk_%03d", i))
	}
	importMeanStats(t, ws, ids...)
	dir := inst.Dir()
	sel := []string{"stats", "clear", "--orphaned", "--pattern", "sensor.statscli_chunk_*", "--allow-partial"}

	out, err := runHactlDirErr(t, dir, sel...)
	// 110 per-statistic lines pass the default token cap; the count and the
	// chunking still close the preview.
	if err != nil || !strings.Contains(out, "clearing 110 · keeping 0 · chunks: 3 (at most 50 statistics each), sent one at a time; "+
		"each confirmed gone (up to --wait 10m) before the next") {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	if got := statsMetadataIDs(t, ws, ids); len(got) != len(ids) {
		t.Fatalf("the preview cleared something: %d of %d left", len(got), len(ids))
	}

	out, err = runHactlDirErr(t, dir, append(sel, "--confirm")...)
	if err != nil {
		t.Fatalf("--confirm: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if last := lines[len(lines)-1]; last != "summary: cleared 110 · queued (unconfirmed) 0 · failed 0 · not sent 0 · kept 0" {
		t.Errorf("last line = %q, want the summary of a complete run\n%s", last, out)
	}
	if strings.Contains(out, "resume:") || strings.Contains(out, "stopped:") {
		t.Errorf("a complete run printed a resume or stop line:\n%s", out)
	}
	if got := statsMetadataIDs(t, ws, ids); len(got) != 0 {
		t.Errorf("%d statistics are still in HA's metadata after the confirmed clear", len(got))
	}
}

// TestStatsClearKeepsEnergyOnARealInstance — D-346 against HA's own recorder:
// an orphaned kWh meter with data and one whose sum never moved are listed
// `kept: energy`, a °C one is not; a named clear of the meter refuses the
// whole run, and neither that refusal nor the bulk preview names the flag
// that would get past it; the preview's summary is HA's own month rows; with
// --include-energy the flat one is cleared and the meter is kept. HA's
// metadata, read over raw WebSocket, is the proof.
func TestStatsClearKeepsEnergyOnARealInstance(t *testing.T) {
	inst := getStatsHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	dir := inst.Dir()
	const meter, flat, temp = "sensor.statscli_e_meter", "sensor.statscli_e_flat", "sensor.statscli_e_temp"
	importEnergyOracle(t, ws, []energyOracleSeries{
		{id: meter, unit: "kWh", sum: true, first: 10},
		{id: flat, unit: "kWh", sum: true, flat: true},
		{id: temp, unit: "°C"},
	})
	all := []string{meter, flat, temp}
	assertThere := func(when string, ids ...string) {
		t.Helper()
		got := statsMetadataIDs(t, ws, all)
		for _, id := range ids {
			if _, ok := got[id]; !ok {
				t.Fatalf("%s: %s left HA's statistics metadata", when, id)
			}
		}
	}

	rows := statsLsRows(t, "--orphaned", "--pattern", "sensor.statscli_e_*")
	for id, want := range map[string]any{meter: "energy", flat: "energy", temp: nil} {
		if r, listed := rows[id]; !listed || r["kept"] != want {
			t.Errorf("stats ls --orphaned: %s row %v, want kept %v", id, r, want)
		}
	}

	out, err := runHactlDirErr(t, dir, "stats", "clear", meter, temp, "--allow-partial", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "nothing was cleared") ||
		!strings.Contains(err.Error(), meter+": energy — ") || !strings.Contains(err.Error(), "deleting it is the owner's decision") {
		t.Errorf("named meter: err = %v, want the energy refusal naming it\n%s", err, out)
	}
	if err != nil && strings.Contains(out+err.Error(), "--include-energy") {
		t.Errorf("the refusal names the flag that gets past it: %v\n%s", err, out)
	}
	assertThere("refused (named energy statistic)", all...)

	sel := []string{"stats", "clear", "--orphaned", "--pattern", "sensor.statscli_e_*", "--allow-partial"}
	assertEnergyPreviewIsHAs(t, ws, dir, sel, meter, temp)
	assertThere("dry run", all...)

	out, err = runHactlDirErr(t, dir, append(sel, "--include-energy", "--confirm", "--json")...)
	if err != nil {
		t.Fatalf("--include-energy --confirm: %v\n%s", err, out)
	}
	var res map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &res); jsonErr != nil {
		t.Fatalf("--confirm --json is not one object: %v\n%s", jsonErr, out)
	}
	rd, _ := res["details"].(map[string]any)
	if rd == nil {
		rd = res
	}
	cleared := anyStrings(rd["cleared"])
	for _, id := range []string{flat, temp} {
		if !slices.Contains(cleared, id) {
			t.Errorf("result: cleared %v lacks %s", cleared, id)
		}
	}
	if kept, _ := rd["kept"].(map[string]any); kept[meter] == nil {
		t.Errorf("result: kept %v lacks %s", rd["kept"], meter)
	}

	// HA's own recorder, read back over raw WebSocket — never through hactl.
	got := statsMetadataIDs(t, ws, all)
	for _, id := range []string{flat, temp} {
		if _, there := got[id]; there {
			t.Errorf("%s is still in HA's statistics metadata after the confirmed clear", id)
		}
	}
	if _, there := got[meter]; !there {
		t.Errorf("%s left HA's statistics metadata although it holds data: the energy rule did not hold", meter)
	}
}

// assertEnergyPreviewIsHAs runs the bulk preview: it keeps the meter, clears
// the °C statistic, never names --include-energy, and its summary of the
// meter restates HA's own month rows (leg 1).
func assertEnergyPreviewIsHAs(t *testing.T, ws *rawWS, dir string, sel []string, meter, temp string) {
	t.Helper()
	out, err := runHactlDirErr(t, dir, append(sel, "--json")...)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	if strings.Contains(out, "--include-energy") {
		t.Errorf("the preview names the flag that gets past the energy rule:\n%s", out)
	}
	var plan map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &plan); jsonErr != nil {
		t.Fatalf("preview --json is not one object: %v\n%s", jsonErr, out)
	}
	details, _ := plan["details"].(map[string]any)
	if v, _ := details[meter].(string); !strings.HasPrefix(v, "keep: energy — ") {
		t.Errorf("preview: %s = %q, want keep: energy — …", meter, v)
	}
	if details[temp] != "clear" {
		t.Errorf("preview: %s = %v, want clear", temp, details[temp])
	}
	energy, _ := details["energy"].(map[string]any)
	sum, _ := energy[meter].(map[string]any)
	raw := statsRaw(t, ws, []string{meter}, time.Unix(0, 0), time.Now().Add(time.Hour), "month")[meter]
	haChange := 0.0
	for _, r := range raw {
		c, _ := r["change"].(float64)
		haChange += c
	}
	if sum == nil || sum["months"] != float64(len(raw)) || sum["change"] != haChange || sum["trivial"] != false {
		t.Errorf("preview energy summary of %s = %v, want months %d, change %v, trivial false (HA's month rows)",
			meter, sum, len(raw), haChange)
	}
}
