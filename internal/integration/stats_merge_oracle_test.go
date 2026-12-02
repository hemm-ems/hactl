//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/hatest"
)

// ---------------------------------------------------------------------------
// Oracles for #255 (`stats merge <old> <new>`), written before any of it is
// built. Leg 1 only: what HA answers over raw WebSocket, hactl nowhere in the
// path. Every series is small and synthetic.
//
// The family runs on its own instance. It renames registry entities and saves
// an energy configuration, and an energy configuration cannot be taken back to
// "never set up" — sharing statsHA would rewrite the prefs the `stats` CLI
// tests read.
// ---------------------------------------------------------------------------

// mergeRow is one hourly row read back from HA. A nil pointer is a JSON null
// or an absent key.
type mergeRow struct {
	start                         time.Time
	sum, state, mean, lo, hi, chg *float64
}

func mergeFloat(v any) *float64 {
	f, ok := v.(float64)
	if !ok {
		return nil
	}
	return &f
}

// mergeRows reads statistics_during_period for one id (leg 1). period is
// "hour" or "5minute".
func mergeRows(t *testing.T, ws *rawWS, id string, start, end time.Time, period string) []mergeRow {
	t.Helper()
	env := ws.mustSucceed(t, map[string]any{
		"type": "recorder/statistics_during_period", "statistic_ids": []string{id}, "period": period,
		"start_time": start.UTC().Format(time.RFC3339), "end_time": end.UTC().Format(time.RFC3339),
		"types": []string{"sum", "state", "mean", "min", "max", "change"},
	})
	var out map[string][]map[string]any
	if err := json.Unmarshal(env.Result, &out); err != nil {
		t.Fatalf("decoding statistics_during_period: %v\n%s", err, env.Result)
	}
	rows := make([]mergeRow, 0, len(out[id]))
	for _, r := range out[id] {
		ms, _ := r["start"].(float64)
		rows = append(rows, mergeRow{
			start: time.UnixMilli(int64(ms)).UTC(),
			sum:   mergeFloat(r["sum"]), state: mergeFloat(r["state"]),
			mean: mergeFloat(r["mean"]), lo: mergeFloat(r["min"]), hi: mergeFloat(r["max"]),
			chg: mergeFloat(r["change"]),
		})
	}
	return rows
}

// mergeWait polls mergeRows until done holds, so an import that HA queues on
// the recorder thread is read back after it landed, not after a guessed sleep.
func mergeWait(t *testing.T, ws *rawWS, id string, start, end time.Time, done func([]mergeRow) bool) []mergeRow {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		rows := mergeRows(t, ws, id, start, end, "hour")
		if done(rows) {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: the expected rows did not land within 30s: %s", id, mergeFmt(rows))
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func mergeFmt(rows []mergeRow) string {
	p := func(f *float64) string {
		if f == nil {
			return "null"
		}
		return strconv.FormatFloat(*f, 'g', -1, 64)
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "[%s sum=%s state=%s mean=%s min=%s max=%s change=%s] ", r.start.Format("15:04"),
			p(r.sum), p(r.state), p(r.mean), p(r.lo), p(r.hi), p(r.chg))
	}
	return b.String()
}

func mergeEq(f *float64, want float64) bool { return f != nil && math.Abs(*f-want) < 1e-9 }

// mergeSumRow and mergeMeanRow build an import row for hour h.
func mergeSumRow(h time.Time, sum, state float64) map[string]any {
	return map[string]any{"start": h.UTC().Format(time.RFC3339), "sum": sum, "state": state}
}

func mergeMeanRow(h time.Time, mean float64) map[string]any {
	return map[string]any{"start": h.UTC().Format(time.RFC3339), "mean": mean, "min": mean - 1, "max": mean + 1}
}

// mergeImport imports rows for id. A `domain:name` id is an external
// statistic of source `domain`.
func mergeImport(t *testing.T, ws *rawWS, id, unit string, sum bool, rows ...map[string]any) rawWSEnvelope {
	t.Helper()
	source, name := "recorder", any(nil)
	if i := strings.Index(id, ":"); i > 0 {
		source, name = id[:i], id
	}
	meanType := 0
	if !sum {
		meanType = 1
	}
	return ws.send(t, map[string]any{"type": "recorder/import_statistics", "stats": rows, "metadata": map[string]any{
		"statistic_id": id, "source": source, "name": name, "unit_of_measurement": unit,
		"has_sum": sum, "mean_type": meanType,
	}})
}

func mustMergeImport(t *testing.T, ws *rawWS, id, unit string, sum bool, rows ...map[string]any) {
	t.Helper()
	if env := mergeImport(t, ws, id, unit, sum, rows...); !env.Success {
		t.Fatalf("import_statistics %s: %s", id, env.Error)
	}
}

// mergeSeries imports kWh sums first, first+1, … for hours[0], hours[1], …
func mergeSeries(t *testing.T, ws *rawWS, id string, first float64, hours ...time.Time) {
	t.Helper()
	rows := make([]map[string]any, 0, len(hours))
	for i, h := range hours {
		rows = append(rows, mergeSumRow(h, first+float64(i), 100+first+float64(i)))
	}
	mustMergeImport(t, ws, id, "kWh", true, rows...)
	last := hours[len(hours)-1]
	mergeWait(t, ws, id, hours[0], last.Add(time.Hour), func(r []mergeRow) bool { return len(r) == len(hours) })
}

func mergeMeta(t *testing.T, ws *rawWS, id string) map[string]any {
	t.Helper()
	return statsMetadataIDs(t, ws, []string{id})[id]
}

// mergeRenameEntity renames a registry entity and fails the test if HA refuses.
func mergeRenameEntity(t *testing.T, ws *rawWS, from, to string) {
	t.Helper()
	ws.mustSucceed(t, map[string]any{"type": "config/entity_registry/update", "entity_id": from, "new_entity_id": to})
}

// mergeSunSensors is every disabled sun sensor of the fixture: registry
// entities with a statistics-shaped id and no state of their own, so a
// rename moves a statistic without a live compile writing into it.
func mergeSunSensors(t *testing.T, ws *rawWS) []string {
	t.Helper()
	env := ws.mustSucceed(t, map[string]any{"type": "config/entity_registry/list"})
	var reg []map[string]any
	if err := json.Unmarshal(env.Result, &reg); err != nil {
		t.Fatalf("decoding entity registry: %v", err)
	}
	var out []string
	for _, e := range reg {
		id, _ := e["entity_id"].(string)
		if e["platform"] == "sun" && e["disabled_by"] != nil && strings.HasPrefix(id, "sensor.") {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// mergeBarrier waits until the recorder has worked off everything queued
// before it: it imports a row for a fresh id and waits for that row. The
// recorder queue is FIFO, so a statistics rename the registry listener queued
// earlier is done once the barrier row reads back.
var mergeBarriers int

func mergeBarrier(t *testing.T, ws *rawWS) {
	t.Helper()
	time.Sleep(500 * time.Millisecond) // let the registry listener queue its task
	mergeBarriers++
	id := fmt.Sprintf("sensor.merge_barrier_%d", mergeBarriers)
	h := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	mustMergeImport(t, ws, id, "kWh", true, mergeSumRow(h, 0, 0))
	mergeWait(t, ws, id, h, h.Add(time.Hour), func(r []mergeRow) bool { return len(r) == 1 })
}

// mergeOracle is the family's instance: one WebSocket and the hour grid every
// series is laid on (hr(-1) is the last full hour before the run started).
type mergeOracle struct {
	ws *rawWS
	hr func(int) time.Time
}

var (
	mergeHA     *hatest.Instance
	mergeHAOnce sync.Once
)

// getMergeHA is the family's instance, shared with the CLI tests of the
// command (stats_merge_cli_test.go).
func getMergeHA(t *testing.T) *hatest.Instance {
	t.Helper()
	mergeHAOnce.Do(func() {
		mergeHA = hatest.StartShared(t, hatest.WithFixture("statscompile"))
		waitForRunning(t, mergeHA)
	})
	if mergeHA == nil {
		t.Fatal("stats merge HA instance unavailable")
	}
	return mergeHA
}

func TestOracleStatsMerge(t *testing.T) {
	inst := getMergeHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	now := time.Now().UTC().Truncate(time.Hour)
	hr := func(n int) time.Time { return now.Add(time.Duration(n) * time.Hour) }
	o := mergeOracle{ws: ws, hr: hr}
	t.Run("NoImportAction", func(t *testing.T) { mergeNoImportAction(t, o) })
	t.Run("ImportReplacesRowsAndRecomputesNothing", func(t *testing.T) { mergeImportReplacesRowsAndRecomputesNothing(t, o) })
	t.Run("ImportPartialMeanNullsMinMax", func(t *testing.T) { mergeImportPartialMeanNullsMinMax(t, o) })
	t.Run("ImportReplacesMetadataUnit", func(t *testing.T) { mergeImportReplacesMetadataUnit(t, o) })
	t.Run("AdjustSumShiftsFromTheHour", func(t *testing.T) { mergeAdjustSumShiftsFromTheHour(t, o) })
	t.Run("ChangeUnitIsSilentOnExternal", func(t *testing.T) { mergeChangeUnitIsSilentOnExternal(t, o) })
	t.Run("RenameMovesStatisticOnlyOntoAFreeId", func(t *testing.T) { mergeRenameMovesStatisticOnlyOntoAFreeId(t, o) })
	t.Run("RebaseNewVersusNaiveImport", func(t *testing.T) { mergeRebaseNewVersusNaiveImport(t, o) })
	t.Run("ExportReimportIsIdentical", func(t *testing.T) { mergeExportReimportIsIdentical(t, o) })
	t.Run("RangeClearKeepsTheStatistic", func(t *testing.T) { mergeRangeClearKeepsTheStatistic(t, o) })
}

// There is no service to import with: the recorder's actions do not
// include import_statistics, so a merge goes over WebSocket only.
func mergeNoImportAction(t *testing.T, o mergeOracle) {
	t.Helper()
	ws := o.ws
	env := ws.mustSucceed(t, map[string]any{"type": "get_services"})
	var services map[string]map[string]any
	if err := json.Unmarshal(env.Result, &services); err != nil {
		t.Fatalf("decoding get_services: %v", err)
	}
	if _, ok := services["recorder"]; !ok {
		t.Fatalf("no recorder services at all: %v", services)
	}
	if _, ok := services["recorder"]["import_statistics"]; ok {
		t.Errorf("recorder.import_statistics now exists as an action — the WS-only premise of the spec changed")
	}
}

// An import over existing hours replaces the row whole: a key the new row
// leaves out becomes null. Hours after it keep their sums — HA recomputes
// nothing downstream — and no 5-minute rows appear. Same for an external id.
func mergeImportReplacesRowsAndRecomputesNothing(t *testing.T, o mergeOracle) {
	t.Helper()
	ws, hr := o.ws, o.hr
	for _, id := range []string{"sensor.merge_overwrite", "merge_oracle:overwrite"} {
		rows := make([]map[string]any, 0, 4)
		for i, h := range []int{-10, -9, -7, -6} { // -8 is a hole
			rows = append(rows, mergeSumRow(hr(h), float64(i), 100+float64(i)))
		}
		mustMergeImport(t, ws, id, "kWh", true, rows...)
		mergeWait(t, ws, id, hr(-10), hr(-5), func(r []mergeRow) bool { return len(r) == 4 })

		mustMergeImport(t, ws, id, "kWh", true,
			map[string]any{"start": hr(-9).Format(time.RFC3339), "sum": 50.0}, // no state
			mergeSumRow(hr(-8), 60, 160))
		got := mergeWait(t, ws, id, hr(-10), hr(-5), func(r []mergeRow) bool { return len(r) == 5 && mergeEq(r[1].sum, 50) })
		if got[1].state != nil {
			t.Errorf("%s: a row imported without state kept state %v — want null (row replaced whole)", id, *got[1].state)
		}
		if !mergeEq(got[2].sum, 60) {
			t.Errorf("%s: the hole was not filled: %s", id, mergeFmt(got))
		}
		if !mergeEq(got[3].sum, 2) || !mergeEq(got[4].sum, 3) {
			t.Errorf("%s: later hours changed (want sums 2, 3 untouched — no recompute): %s", id, mergeFmt(got))
		}
		if !mergeEq(got[3].chg, -58) {
			t.Errorf("%s: the hour after the filled hole should change by 2-60 = -58: %s", id, mergeFmt(got))
		}
		if short := mergeRows(t, ws, id, hr(-11), hr(0), "5minute"); len(short) != 0 {
			t.Errorf("%s: import wrote 5-minute rows: %s", id, mergeFmt(short))
		}
	}
}

// A mean row that leaves out min and max nulls them on the existing hour.
func mergeImportPartialMeanNullsMinMax(t *testing.T, o mergeOracle) {
	t.Helper()
	ws, hr := o.ws, o.hr
	const id = "sensor.merge_mean"
	mustMergeImport(t, ws, id, "°C", false, mergeMeanRow(hr(-3), 20), mergeMeanRow(hr(-2), 21))
	mergeWait(t, ws, id, hr(-3), hr(-1), func(r []mergeRow) bool { return len(r) == 2 })
	mustMergeImport(t, ws, id, "°C", false, map[string]any{"start": hr(-3).Format(time.RFC3339), "mean": 30.0})
	got := mergeWait(t, ws, id, hr(-3), hr(-1), func(r []mergeRow) bool { return len(r) == 2 && mergeEq(r[0].mean, 30) })
	if got[0].lo != nil || got[0].hi != nil {
		t.Errorf("min/max survived a mean-only overwrite: %s", mergeFmt(got))
	}
}

// The metadata is replaced by every import: a Wh import into a kWh
// statistic turns its unit to Wh without converting a single stored row.
func mergeImportReplacesMetadataUnit(t *testing.T, o mergeOracle) {
	t.Helper()
	ws, hr := o.ws, o.hr
	const id = "sensor.merge_unit"
	mergeSeries(t, ws, id, 1, hr(-4), hr(-3))
	mustMergeImport(t, ws, id, "Wh", true, mergeSumRow(hr(-2), 3000, 3000))
	got := mergeWait(t, ws, id, hr(-4), hr(-1), func(r []mergeRow) bool { return len(r) == 3 })
	if u := mergeMeta(t, ws, id)["statistics_unit_of_measurement"]; u != "Wh" {
		t.Errorf("unit after a Wh import = %v, want Wh", u)
	}
	if !mergeEq(got[0].sum, 1) || !mergeEq(got[1].sum, 2) {
		t.Errorf("rows were converted (want 1, 2 unchanged): %s", mergeFmt(got))
	}
}

// adjust_sum_statistics adds to every sum from the hour start_time falls
// in (a :30 start includes that hour), converts within the unit class, and
// works on an external id. A unit outside the class is refused; an unknown
// id is refused.
func mergeAdjustSumShiftsFromTheHour(t *testing.T, o mergeOracle) {
	t.Helper()
	ws, hr := o.ws, o.hr
	for _, id := range []string{"sensor.merge_adjust", "merge_oracle:adjust"} {
		mergeSeries(t, ws, id, 0, hr(-6), hr(-5), hr(-4), hr(-3))
		ws.mustSucceed(t, map[string]any{"type": "recorder/adjust_sum_statistics", "statistic_id": id,
			"start_time": hr(-5).Add(30 * time.Minute).Format(time.RFC3339), "adjustment": 2500.0,
			"adjustment_unit_of_measurement": "Wh"})
		got := mergeWait(t, ws, id, hr(-6), hr(-2), func(r []mergeRow) bool { return len(r) == 4 && mergeEq(r[1].sum, 3.5) })
		if !mergeEq(got[0].sum, 0) || !mergeEq(got[2].sum, 4.5) || !mergeEq(got[3].sum, 5.5) {
			t.Errorf("%s: want sums 0, 3.5, 4.5, 5.5: %s", id, mergeFmt(got))
		}
		if !mergeEq(got[2].state, 102) {
			t.Errorf("%s: adjust touched state: %s", id, mergeFmt(got))
		}
	}
	for _, c := range []struct{ id, unit, code string }{
		{"sensor.merge_adjust", "EUR", "invalid_units"},
		{"sensor.merge_never_imported", "kWh", "unknown_statistic_id"},
	} {
		env := ws.send(t, map[string]any{"type": "recorder/adjust_sum_statistics", "statistic_id": c.id,
			"start_time": hr(-5).Format(time.RFC3339), "adjustment": 1.0, "adjustment_unit_of_measurement": c.unit})
		if env.Success || env.errCode(t) != c.code {
			t.Errorf("adjust %s in %s: success=%v error=%s, want %s", c.id, c.unit, env.Success, env.Error, c.code)
		}
	}
}

// change_statistics_unit converts a recorder statistic's rows and unit,
// and answers success while doing nothing at all for an external one —
// success is no evidence that anything changed.
func mergeChangeUnitIsSilentOnExternal(t *testing.T, o mergeOracle) {
	t.Helper()
	ws, hr := o.ws, o.hr
	const ext, rec = "merge_oracle:chunit", "sensor.merge_chunit"
	mergeSeries(t, ws, ext, 1, hr(-3), hr(-2))
	mergeSeries(t, ws, rec, 1, hr(-3), hr(-2))
	for _, id := range []string{ext, rec} { // the recorder queue is FIFO: rec landing means ext was handled
		ws.mustSucceed(t, map[string]any{"type": "recorder/change_statistics_unit", "statistic_id": id,
			"old_unit_of_measurement": "kWh", "new_unit_of_measurement": "Wh"})
	}
	mergeWait(t, ws, rec, hr(-3), hr(-1), func(r []mergeRow) bool { return len(r) == 2 && mergeEq(r[0].sum, 1000) })
	if u := mergeMeta(t, ws, rec)["statistics_unit_of_measurement"]; u != "Wh" {
		t.Errorf("%s: unit %v after change_statistics_unit, want Wh", rec, u)
	}
	got := mergeRows(t, ws, ext, hr(-3), hr(-1), "hour")
	if u := mergeMeta(t, ws, ext)["statistics_unit_of_measurement"]; u != "kWh" || len(got) != 2 || !mergeEq(got[0].sum, 1) {
		t.Errorf("%s: unit %v rows %s — want the external statistic untouched (kWh, first sum 1)", ext, u, mergeFmt(got))
	}
}

// A statistic follows an entity rename only onto a free id. Onto an id
// that already has a statistic, the entity rename succeeds, the
// statistics rename is refused in the log only, and both statistics stay.
// The Energy dashboard keeps naming the old id either way.
func mergeRenameMovesStatisticOnlyOntoAFreeId(t *testing.T, o mergeOracle) {
	t.Helper()
	ws, hr := o.ws, o.hr
	suns := mergeSunSensors(t, ws)
	if len(suns) == 0 {
		t.Fatal("the fixture has no disabled sun sensor")
	}
	src := suns[0]
	free, taken := "sensor.merge_rename_free", "sensor.merge_rename_taken"
	mergeSeries(t, ws, src, 1, hr(-6), hr(-5))
	mergeSeries(t, ws, taken, 50, hr(-3), hr(-2))
	ws.mustSucceed(t, map[string]any{"type": "energy/save_prefs",
		"device_consumption": []any{map[string]any{"stat_consumption": src}}})

	mergeRenameEntity(t, ws, src, free)
	t.Cleanup(func() {
		_ = ws.send(t, map[string]any{"type": "config/entity_registry/update", "entity_id": free, "new_entity_id": src})
	})
	waitStatsMetadata(t, ws, []string{free}, true)
	waitStatsMetadata(t, ws, []string{src}, false)
	if got := mergeRows(t, ws, free, hr(-6), hr(-4), "hour"); len(got) != 2 || !mergeEq(got[0].sum, 1) {
		t.Errorf("rows did not follow the rename: %s", mergeFmt(got))
	}
	env := ws.mustSucceed(t, map[string]any{"type": "energy/get_prefs"})
	if !strings.Contains(string(env.Result), `"`+src+`"`) || strings.Contains(string(env.Result), free) {
		t.Errorf("energy prefs followed the rename (want the old id kept): %s", env.Result)
	}

	mergeRenameEntity(t, ws, free, taken+"_x") // free id again: follows
	waitStatsMetadata(t, ws, []string{taken + "_x"}, true)
	ws.mustSucceed(t, map[string]any{"type": "config/entity_registry/update", "entity_id": taken + "_x", "new_entity_id": taken})
	t.Cleanup(func() {
		_ = ws.send(t, map[string]any{"type": "config/entity_registry/update", "entity_id": taken, "new_entity_id": src})
	})
	// Both statistics stay: the old one under the old id, the taken one untouched.
	mergeBarrier(t, ws)
	meta := statsMetadataIDs(t, ws, []string{taken + "_x", taken})
	if len(meta) != 2 {
		t.Errorf("after a rename onto a taken statistic id, want both statistics kept, got %v", meta)
	}
	if got := mergeRows(t, ws, taken, hr(-6), hr(-1), "hour"); len(got) != 2 || !mergeEq(got[0].sum, 50) {
		t.Errorf("the taken statistic changed: %s", mergeFmt(got))
	}
}

// The merge strategy the spec recommends — shift the new series up by the
// old one's running total at the handover, then import the old hours —
// keeps every hourly change non-negative and the period total equal to
// both series' own consumption. Importing the old hours alone leaves one
// large negative change at the handover and a total that lost the old
// series.
func mergeRebaseNewVersusNaiveImport(t *testing.T, o mergeOracle) {
	t.Helper()
	ws, hr := o.ws, o.hr
	oldRows := []map[string]any{mergeSumRow(hr(-8), 10, 110), mergeSumRow(hr(-7), 11, 111), mergeSumRow(hr(-6), 12, 112)}
	for _, c := range []struct {
		id     string
		rebase bool
	}{{"sensor.merge_rebase", true}, {"sensor.merge_naive", false}} {
		// the successor: one handover hour shared with the old series, then on
		mustMergeImport(t, ws, c.id, "kWh", true, mergeSumRow(hr(-6), 0.5, 0.5), mergeSumRow(hr(-5), 1.5, 1.5), mergeSumRow(hr(-4), 2.5, 2.5))
		mergeWait(t, ws, c.id, hr(-6), hr(-3), func(r []mergeRow) bool { return len(r) == 3 })
		if c.rebase {
			ws.mustSucceed(t, map[string]any{"type": "recorder/adjust_sum_statistics", "statistic_id": c.id,
				"start_time": hr(-6).Format(time.RFC3339), "adjustment": 12.0, "adjustment_unit_of_measurement": "kWh"})
		}
		mustMergeImport(t, ws, c.id, "kWh", true, oldRows[:2]...)
		got := mergeWait(t, ws, c.id, hr(-8), hr(-3), func(r []mergeRow) bool { return len(r) == 5 })
		env := ws.mustSucceed(t, map[string]any{"type": "recorder/statistic_during_period", "statistic_id": c.id,
			"types": []string{"change"}, "fixed_period": map[string]any{
				"start_time": hr(-12).Format(time.RFC3339), "end_time": hr(0).Format(time.RFC3339)}})
		var period map[string]float64
		if err := json.Unmarshal(env.Result, &period); err != nil {
			t.Fatalf("decoding statistic_during_period: %v\n%s", err, env.Result)
		}
		negative := slices.ContainsFunc(got, func(r mergeRow) bool { return r.chg != nil && *r.chg < 0 })
		if c.rebase {
			if !mergeEq(got[2].sum, 12.5) || !mergeEq(got[4].sum, 14.5) {
				t.Errorf("rebase: want sums 10 11 12.5 13.5 14.5: %s", mergeFmt(got))
			}
			if negative {
				t.Errorf("rebase: a negative hourly change: %s", mergeFmt(got))
			}
			if math.Abs(period["change"]-14.5) > 1e-9 {
				t.Errorf("rebase: period change = %v, want 14.5 (the first sum counts from zero)", period["change"])
			}
		} else {
			if !negative || !mergeEq(got[2].chg, 0.5-11) {
				t.Errorf("naive: want the handover hour to change by 0.5-11: %s", mergeFmt(got))
			}
			if math.Abs(period["change"]-2.5) > 1e-9 {
				t.Errorf("naive: period change = %v, want 2.5 (the old series is lost)", period["change"])
			}
		}
	}
}

// What a merge reads it can write back: rows read with
// statistics_during_period and imported under another id read back equal,
// sum and mean statistics alike. That is what a JSON backup restores.
func mergeExportReimportIsIdentical(t *testing.T, o mergeOracle) {
	t.Helper()
	ws, hr := o.ws, o.hr
	for _, c := range []struct {
		id, unit string
		sum      bool
	}{{"sensor.merge_export_sum", "kWh", true}, {"sensor.merge_export_mean", "°C", false}} {
		var rows []map[string]any
		for i := range 6 {
			if c.sum {
				rows = append(rows, mergeSumRow(hr(-7+i), 0.1*float64(i*i), 7.25+float64(i)))
			} else {
				rows = append(rows, mergeMeanRow(hr(-7+i), 18.3+0.7*float64(i)))
			}
		}
		mustMergeImport(t, ws, c.id, c.unit, c.sum, rows...)
		src := mergeWait(t, ws, c.id, hr(-7), hr(-1), func(r []mergeRow) bool { return len(r) == 6 })
		var back []map[string]any
		for _, r := range src {
			row := map[string]any{"start": r.start.Format(time.RFC3339)}
			for k, v := range map[string]*float64{"sum": r.sum, "state": r.state, "mean": r.mean, "min": r.lo, "max": r.hi} {
				if v != nil {
					row[k] = *v
				}
			}
			back = append(back, row)
		}
		mustMergeImport(t, ws, c.id+"_copy", c.unit, c.sum, back...)
		again := mergeWait(t, ws, c.id+"_copy", hr(-7), hr(-1), func(r []mergeRow) bool { return len(r) == 6 })
		if mergeFmt(src) != mergeFmt(again) {
			t.Errorf("%s: re-import differs:\n%s\n%s", c.id, mergeFmt(src), mergeFmt(again))
		}
	}
}

// clear_statistics with a time range (new in 2026.11) deletes the rows of
// the range and keeps the statistic itself.
func mergeRangeClearKeepsTheStatistic(t *testing.T, o mergeOracle) {
	t.Helper()
	ws, hr := o.ws, o.hr
	env := ws.mustSucceed(t, map[string]any{"type": "get_config"})
	var cfg struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(env.Result, &cfg)
	var major, minor int
	_, _ = fmt.Sscanf(cfg.Version, "%d.%d", &major, &minor)
	if major < 2026 || (major == 2026 && minor < 11) {
		t.Skipf("HA %s predates clear_statistics with a time range (2026.11)", cfg.Version)
	}
	const id = "sensor.merge_range_clear"
	mergeSeries(t, ws, id, 0, hr(-5), hr(-4), hr(-3), hr(-2))
	ws.mustSucceed(t, map[string]any{"type": "recorder/clear_statistics", "statistic_ids": []string{id},
		"start_time": hr(-4).Format(time.RFC3339), "end_time": hr(-2).Format(time.RFC3339)})
	got := mergeWait(t, ws, id, hr(-6), hr(0), func(r []mergeRow) bool { return len(r) == 2 })
	if !got[0].start.Equal(hr(-5)) || !got[1].start.Equal(hr(-2)) {
		t.Errorf("want only the -5h and -2h rows left: %s", mergeFmt(got))
	}
	if mergeMeta(t, ws, id) == nil {
		t.Errorf("a range clear removed the statistic's metadata")
	}
	bad := ws.send(t, map[string]any{"type": "recorder/clear_statistics", "statistic_ids": []string{id},
		"start_time": hr(-4).Format(time.RFC3339)})
	if bad.Success {
		t.Errorf("a range clear with start_time alone was accepted")
	}
}
