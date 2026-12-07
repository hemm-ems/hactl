//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/cmd"
	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// ---------------------------------------------------------------------------
// `stats merge` against a real recorder (#255, D-348..D-355). Every series is
// synthetic, and every proof is read over raw WebSocket, never through hactl.
// ---------------------------------------------------------------------------

// mergeSums renders an id's hours as "-7:0.5 -6:1.5", hours counted from base.
func mergeSums(t *testing.T, ws *rawWS, id string, base time.Time) string {
	t.Helper()
	var parts []string
	for _, r := range mergeRows(t, ws, id, base.Add(-100*time.Hour), base.Add(3*time.Hour), "hour") {
		v := r.sum
		if v == nil {
			v = r.mean
		}
		if v == nil {
			parts = append(parts, fmt.Sprintf("%d:null", int(r.start.Sub(base).Hours())))
			continue
		}
		parts = append(parts, fmt.Sprintf("%d:%.10g", int(r.start.Sub(base).Hours()), math.Round(*v*1e9)/1e9))
	}
	return strings.Join(parts, " ")
}

// mergePeriodChange is what HA's own statistic card computes for the span.
func mergePeriodChange(t *testing.T, ws *rawWS, id string, start, end time.Time) float64 {
	t.Helper()
	env := ws.mustSucceed(t, map[string]any{"type": "recorder/statistic_during_period", "statistic_id": id,
		"types": []string{"change"}, "fixed_period": map[string]any{
			"start_time": start.Format(time.RFC3339), "end_time": end.Format(time.RFC3339)}})
	var period map[string]float64
	if err := json.Unmarshal(env.Result, &period); err != nil {
		t.Fatalf("decoding statistic_during_period: %v\n%s", err, env.Result)
	}
	return period["change"]
}

// mergeDetails decodes one JSON answer and checks the experimental key on it.
func mergeDetails(t *testing.T, out string) map[string]any {
	t.Helper()
	var res map[string]any
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("--json is not one object: %v\n%s", err, out)
	}
	if res["experimental"] != true {
		t.Errorf("--json lacks \"experimental\": true:\n%s", out)
	}
	details, _ := res["details"].(map[string]any)
	return details
}

// mergeLastResets lists the hourly rows that carry a last_reset, read in the
// unit they are stored in.
func mergeLastResets(t *testing.T, ws *rawWS, id, stored string, base time.Time) string {
	t.Helper()
	env := ws.mustSucceed(t, map[string]any{"type": "recorder/statistics_during_period", "statistic_ids": []string{id},
		"period": "hour", "start_time": base.Add(-48 * time.Hour).Format(time.RFC3339),
		"types": []string{"last_reset", "sum"}, "units": map[string]string{"energy": stored}})
	var rows map[string][]struct {
		Start     int64  `json:"start"`
		LastReset *int64 `json:"last_reset"`
	}
	if err := json.Unmarshal(env.Result, &rows); err != nil {
		t.Fatalf("last_reset of %s: %v\n%s", id, err, env.Result)
	}
	var out []string
	for _, r := range rows[id] {
		if r.LastReset != nil {
			out = append(out, fmt.Sprintf("%d:%s", int(time.UnixMilli(r.Start).Sub(base).Hours()),
				time.UnixMilli(*r.LastReset).UTC().Format(time.RFC3339)))
		}
	}
	return strings.Join(out, " ")
}

// TestOracleStatsMergeWire — the wire facts `stats merge` is built on beyond
// TestOracleStatsMerge: HA's clock is readable from a Date header; a read
// converts sum and state within the class when the request names the unit; the
// metadata carries mean_type and unit_class; an import without rows changes
// nothing; last_reset comes back as imported when the read names the stored
// unit. In a read HA converts it may not: 2026.10 puts the reset's epoch through
// the unit's factor too, 2026.11 does not.
func TestOracleStatsMergeWire(t *testing.T) {
	inst := getMergeHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	base := time.Now().UTC().Truncate(time.Hour)
	const id = "sensor.merge_wire"
	reset := base.Add(-30 * time.Hour).Format(time.RFC3339)
	mustMergeImport(t, ws, id, "Wh", true, map[string]any{
		"start": base.Add(-5 * time.Hour).Format(time.RFC3339), "sum": 1500.0, "state": 2500.0, "last_reset": reset})
	mergeWait(t, ws, id, base.Add(-6*time.Hour), base, func(r []mergeRow) bool { return len(r) == 1 })

	env := ws.mustSucceed(t, map[string]any{"type": "recorder/statistics_during_period", "statistic_ids": []string{id},
		"period": "hour", "start_time": base.Add(-6 * time.Hour).Format(time.RFC3339),
		"types": []string{"sum", "state", "last_reset"}, "units": map[string]string{"energy": "kWh"}})
	var rows map[string][]map[string]any
	if err := json.Unmarshal(env.Result, &rows); err != nil || len(rows[id]) != 1 {
		t.Fatalf("rows in kWh: %v\n%s", err, env.Result)
	}
	if r := rows[id][0]; r["sum"] != 1.5 || r["state"] != 2.5 {
		t.Errorf("units: {energy: kWh} answers sum %v state %v, want 1.5 and 2.5", r["sum"], r["state"])
	}
	if got := mergeLastResets(t, ws, id, "Wh", base); got != "-5:"+reset {
		t.Errorf("last_reset of a read in the stored unit = %s, want %s as epoch milliseconds", got, reset)
	}

	before := mergeMeta(t, ws, id)
	if before["mean_type"] != 0.0 || before["unit_class"] != "energy" {
		t.Errorf("metadata lacks mean_type 0 / unit_class energy: %v", before)
	}
	ws.mustSucceed(t, map[string]any{"type": "recorder/import_statistics", "stats": []any{}, "metadata": map[string]any{
		"statistic_id": id, "source": "recorder", "name": before["name"], "has_sum": true, "mean_type": 0,
		"unit_of_measurement": before["statistics_unit_of_measurement"], "unit_class": before["unit_class"]}})
	mergeBarrier(t, ws)
	if after := mergeMeta(t, ws, id); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("an import without rows changed the metadata:\n%v\n%v", before, after)
	}
	if got := mergeSums(t, ws, id, base); got != "-5:1500" {
		t.Errorf("an import without rows changed the rows: %s", got)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, inst.URL()+"/api/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+inst.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	date, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		t.Fatalf("GET /api/ carries no Date header: %v", err)
	}
	tpl := mergePost(t, inst.URL(), inst.Token(), "/api/template", map[string]any{"template": "{{ as_timestamp(utcnow()) | int }}"})
	var now int64
	if _, err := fmt.Sscan(tpl, &now); err != nil {
		t.Fatalf("utcnow(): %v %q", err, tpl)
	}
	if d := time.Unix(now, 0).Sub(date); d < -2*time.Second || d > 10*time.Second {
		t.Errorf("the Date header %s and HA's utcnow %s differ by %s", date, time.Unix(now, 0).UTC(), d)
	}
}

// mergePost posts JSON to HA and returns the answer's body.
func mergePost(t *testing.T, url, token, path string, body any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("POST %s: %s\n%s", path, resp.Status, out)
	}
	return string(out)
}

// TestStatsMergeCLI — writeback row: a Wh meter's hours are joined under its
// kWh successor. The preview changes nothing; the confirmed run leaves what HA
// itself totals as old + new, converts the old hours, keeps the target's
// metadata, the old series and the Energy configuration; --undo puts back every
// row. Both say they are experimental.
func TestStatsMergeCLI(t *testing.T) {
	inst := getMergeHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	dir := inst.Dir()
	base := time.Now().UTC().Truncate(time.Hour)
	hr := func(n int) time.Time { return base.Add(time.Duration(n) * time.Hour) }
	const oldID, newID = "sensor.mergecli_old", "sensor.mergecli_new"
	reset := hr(-30).Format(time.RFC3339)
	withReset := mergeSumRow(hr(-9), 11000, 111000)
	withReset["last_reset"] = reset
	mustMergeImport(t, ws, oldID, "Wh", true, mergeSumRow(hr(-10), 10000, 110000), withReset,
		mergeSumRow(hr(-8), 12000, 112000), mergeSumRow(hr(-7), 13000, 113000))
	mustMergeImport(t, ws, newID, "kWh", true, mergeSumRow(hr(-7), 0.5, 0.5), mergeSumRow(hr(-6), 1.5, 1.5),
		mergeSumRow(hr(-5), 2.5, 2.5), mergeSumRow(hr(-4), 3.5, 3.5))
	waitStatsMetadata(t, ws, []string{oldID, newID}, true)
	ws.mustSucceed(t, map[string]any{"type": "energy/save_prefs",
		"device_consumption": []any{map[string]any{"stat_consumption": oldID}}})
	const before = "-7:0.5 -6:1.5 -5:2.5 -4:3.5"
	const merged = "-10:10 -9:11 -8:12 -7:13.5 -6:14.5 -5:15.5 -4:16.5"
	const oldRows = "-10:10000 -9:11000 -8:12000 -7:13000"
	mergeWait(t, ws, newID, hr(-11), hr(0), func(r []mergeRow) bool { return len(r) == 4 })
	metaBefore := fmt.Sprint(mergeMeta(t, ws, newID))
	energyBefore := string(ws.mustSucceed(t, map[string]any{"type": "energy/get_prefs"}).Result)

	out, errOut, err := runHactlStderr(t, dir, "stats", "merge", oldID, newID)
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	flat := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{"total: old 13 + new 3.5 = 16.5 kWh", "fill: 3 hours", "shift_new: +13 kWh from",
		"the Energy dashboard names " + oldID, "energy/save_prefs"} {
		if !strings.Contains(flat, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(errOut, "experimental: hactl stats merge") {
		t.Errorf("the preview's stderr lacks the experimental note:\n%s", errOut)
	}
	if got := mergeSums(t, ws, newID, base); got != before {
		t.Fatalf("the preview changed the target: %s", got)
	}

	out, errOut, err = runHactlStderr(t, dir, "stats", "merge", oldID, newID, "--confirm", "--json")
	if err != nil {
		t.Fatalf("--confirm: %v\n%s", err, out)
	}
	if !strings.Contains(errOut, "experimental: hactl stats merge") {
		t.Errorf("the confirmed run's stderr lacks the experimental note:\n%s", errOut)
	}
	backup, _ := mergeDetails(t, out)["backup"].(string)
	if filepath.Dir(backup) != filepath.Join(dir, "backups", "stats") {
		t.Fatalf("backup %q is not under the instance's backups/stats", backup)
	}
	if got := mergeSums(t, ws, newID, base); got != merged {
		t.Errorf("merged\n got %s\nwant %s", got, merged)
	}
	if got := mergePeriodChange(t, ws, newID, hr(-20), hr(0)); math.Abs(got-16.5) > 1e-6 {
		t.Errorf("HA totals the merged series to %v, want 13 + 3.5", got)
	}
	rows := mergeRows(t, ws, newID, hr(-11), hr(0), "hour")
	if len(rows) != 7 || !mergeEq(rows[0].state, 110) || !mergeEq(rows[3].state, 0.5) {
		t.Errorf("states: want the old hours' own in kWh and the target's untouched: %s", mergeFmt(rows))
	}
	// the meter's reset is a time, whatever the unit the hour was converted to
	if got := mergeLastResets(t, ws, newID, "kWh", base); got != "-9:"+reset {
		t.Errorf("last_reset after the merge = %q, want -9:%s", got, reset)
	}
	if !mergeEq(rows[3].chg, 1.5) {
		t.Errorf("the handover hour changes by %s, want the old series' 1 + the new one's 0.5", mergeFmt(rows[3:4]))
	}
	if got := fmt.Sprint(mergeMeta(t, ws, newID)); got != metaBefore {
		t.Errorf("the target's metadata changed:\n%s\n%s", metaBefore, got)
	}
	if got := mergeSums(t, ws, oldID, base); got != oldRows {
		t.Errorf("the old series changed: %s", got)
	}
	if got := string(ws.mustSucceed(t, map[string]any{"type": "energy/get_prefs"}).Result); got != energyBefore {
		t.Errorf("the Energy configuration changed:\n%s\n%s", energyBefore, got)
	}

	// Again: nothing is left to fill, and nothing is counted twice.
	if out, err = runHactlDirErr(t, dir, "stats", "merge", oldID, newID, "--confirm"); err == nil || !strings.Contains(err.Error(), "nothing to fill") {
		t.Errorf("a second merge: %v\n%s", err, out)
	}

	out, err = runHactlDirErr(t, dir, "stats", "merge", "--undo", backup)
	if err != nil || !strings.Contains(out, "5-minute rows are lost") {
		t.Fatalf("undo preview: %v\n%s", err, out)
	}
	if got := mergeSums(t, ws, newID, base); got != merged {
		t.Fatalf("the undo's preview changed the target: %s", got)
	}
	out, err = runHactlDirErr(t, dir, "stats", "merge", "--undo", backup, "--confirm", "--json")
	if err != nil {
		t.Fatalf("undo: %v\n%s", err, out)
	}
	mergeDetails(t, out)
	if got := mergeSums(t, ws, newID, base); got != before {
		t.Errorf("restored\n got %s\nwant %s", got, before)
	}
	rows = mergeRows(t, ws, newID, hr(-11), hr(0), "hour")
	if len(rows) != 4 || !mergeEq(rows[0].state, 0.5) || !mergeEq(rows[3].state, 3.5) {
		t.Errorf("states after the undo: %s", mergeFmt(rows))
	}
	if got := fmt.Sprint(mergeMeta(t, ws, newID)); got != metaBefore {
		t.Errorf("the undo changed the metadata:\n%s\n%s", metaBefore, got)
	}
}

// TestStatsMergeCLIMeans — a °F mean series continues in °C: its hours are
// copied with mean, min and max converted, and nothing is shifted.
func TestStatsMergeCLIMeans(t *testing.T) {
	inst := getMergeHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	base := time.Now().UTC().Truncate(time.Hour)
	const oldID, newID = "sensor.mergecli_mean_old", "sensor.mergecli_mean_new"
	mustMergeImport(t, ws, oldID, "°F", false, map[string]any{"start": base.Add(-6 * time.Hour).Format(time.RFC3339),
		"mean": 68.0, "min": 59.0, "max": 77.0})
	mustMergeImport(t, ws, newID, "°C", false, mergeMeanRow(base.Add(-4*time.Hour), 22))
	waitStatsMetadata(t, ws, []string{oldID, newID}, true)
	if out, err := runHactlDirErr(t, inst.Dir(), "stats", "merge", oldID, newID, "--confirm"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	rows := mergeRows(t, ws, newID, base.Add(-10*time.Hour), base, "hour")
	if len(rows) != 2 || !mergeEq(rows[0].mean, 20) || !mergeEq(rows[0].lo, 15) || !mergeEq(rows[0].hi, 25) || !mergeEq(rows[1].mean, 22) {
		t.Errorf("want 20/15/25 °C before the target's own 22: %s", mergeFmt(rows))
	}
}

// TestStatsMergeCLIRefusals — D-349..D-351 on a real recorder: each pair that
// must not be merged is refused in the preview and under --confirm, with its
// reason, and neither series changes.
func TestStatsMergeCLIRefusals(t *testing.T) {
	inst := getMergeHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	dir := inst.Dir()
	base := time.Now().UTC().Truncate(time.Hour)
	hr := func(n int) time.Time { return base.Add(time.Duration(n) * time.Hour) }
	sums := func(from int, vs ...float64) []map[string]any {
		out := make([]map[string]any, 0, len(vs))
		for i, v := range vs {
			out = append(out, mergeSumRow(hr(from+i), v, v))
		}
		return out
	}
	const p = "sensor.mergeref_"
	for id, s := range map[string]struct {
		unit string
		sum  bool
		rows []map[string]any
	}{
		p + "target":     {"kWh", true, sums(-5, 1, 2, 3)},
		p + "gas":        {"m³", true, sums(-9, 1, 2, 3)},
		p + "mean":       {"kWh", false, []map[string]any{mergeMeanRow(hr(-9), 20)}},
		p + "inside":     {"kWh", true, sums(-4, 7, 8)},
		p + "parallel":   {"kWh", true, sums(-7, 10, 11, 12, 13, 14)},
		p + "early":      {"kWh", true, sums(-9, 100, 101, 102)},
		p + "pendulum":   {"kWh", true, []map[string]any{mergeSumRow(hr(-9), 50, 50), mergeSumRow(hr(-8), 51, 51), mergeSumRow(hr(-2), 40, 40)}},
		p + "current":    {"kWh", true, sums(-2, 1, 2, 3)},
		"mergeref:meter": {"kWh", true, sums(-9, 1, 2, 3)},
	} {
		mustMergeImport(t, ws, id, s.unit, s.sum, s.rows...)
		n := len(s.rows)
		mergeWait(t, ws, id, hr(-12), hr(2), func(r []mergeRow) bool { return len(r) == n })
	}
	for _, c := range []struct{ name, oldID, newID, want string }{
		{"external old", "mergeref:meter", p + "target", "mergeref:meter is an external statistic — the integration that owns it imports"},
		{"external new", p + "early", "mergeref:meter", "mergeref:meter is an external statistic — the integration that owns it imports"},
		{"unit class", p + "gas", p + "target", "Home Assistant has no conversion between them"},
		{"sum and mean", p + "mean", p + "target", "they cannot be one statistic"},
		{"nothing to fill", p + "inside", p + "target", "nothing to fill"},
		{"parallel", p + "parallel", p + "target", "the two series ran in parallel"},
		{"decrease at the splice", p + "pendulum", p + "target", "is no clean restart"},
		{"current hour", p + "current", p + "target", "hactl never writes into it"},
		{"same id", p + "target", p + "target", "named as both"},
		{"unknown id", p + "never", p + "target", `no statistic matches "` + p + `never"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantOld, wantNew := mergeSums(t, ws, c.oldID, base), mergeSums(t, ws, c.newID, base)
			for _, extra := range [][]string{nil, {"--confirm"}} {
				out, err := runHactlDirErr(t, dir, append([]string{"stats", "merge", c.oldID, c.newID}, extra...)...)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("%v: err = %v, want %q\n%s", extra, err, c.want, out)
				}
			}
			mergeBarrier(t, ws)
			if gotOld, gotNew := mergeSums(t, ws, c.oldID, base), mergeSums(t, ws, c.newID, base); gotOld != wantOld || gotNew != wantNew {
				t.Errorf("a refused merge changed something:\nold %s → %s\nnew %s → %s", wantOld, gotOld, wantNew, gotNew)
			}
		})
	}
}

// TestStatsMergeLiveUndo — D-348, D-353 on a sensor HA records: after the merge
// its next compile goes on from the merged total; after the undo, whose clear
// makes HA count from zero, it goes on from the restored one. The compiles are
// HA's own, run by the fixture's `stats_compile.compile` for periods of the
// next hour, so nothing the clock compiles meanwhile is in the way.
func TestStatsMergeLiveUndo(t *testing.T) {
	inst := getMergeHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	dir := inst.Dir()
	base := time.Now().UTC().Truncate(time.Hour)
	const oldID, newID = "sensor.mergelive_old", "sensor.mergelive_new"
	mergeSeries(t, ws, oldID, 10, base.Add(-8*time.Hour), base.Add(-7*time.Hour), base.Add(-6*time.Hour)) // 10 11 12
	mergeSeries(t, ws, newID, 0.5, base.Add(-5*time.Hour), base.Add(-4*time.Hour))                        // 0.5 1.5

	period := func(n int) time.Time { return base.Add(time.Hour + time.Duration(n)*5*time.Minute) }
	openSum := func(n int) *float64 {
		t.Helper()
		rows := mergeRows(t, ws, newID, period(n), period(n+1), "5minute")
		if len(rows) == 0 {
			return nil
		}
		return rows[0].sum
	}
	waitOpen := func(n int, want float64, what string) {
		t.Helper()
		var got *float64
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
			if got = openSum(n); mergeEq(got, want) {
				return
			}
		}
		if got == nil {
			t.Fatalf("%s: no 5-minute row %d, want sum %v", what, n, want)
		}
		t.Fatalf("%s: 5-minute row %d has sum %v, want %v", what, n, *got, want)
	}
	compile := func(n int, meter float64) {
		t.Helper()
		mergePost(t, inst.URL(), inst.Token(), "/api/states/"+newID, map[string]any{"state": fmt.Sprint(meter), "attributes": map[string]any{
			"unit_of_measurement": "kWh", "device_class": "energy", "state_class": "total_increasing"}})
		time.Sleep(2 * time.Second) // the state is committed within a second
		mergePost(t, inst.URL(), inst.Token(), "/api/services/stats_compile/compile", map[string]any{"start": period(n).Format(time.RFC3339)})
	}

	// The sensor is live and stands at its own running total.
	compile(0, 100)
	waitOpen(0, 0, "the first compile")
	ws.mustSucceed(t, map[string]any{"type": "recorder/adjust_sum_statistics", "statistic_id": newID,
		"start_time": period(0).Format(time.RFC3339), "adjustment": 1.5, "adjustment_unit_of_measurement": "kWh"})
	waitOpen(0, 1.5, "the sensor's own total")

	out, err := runHactlDirErr(t, dir, "stats", "merge", oldID, newID, "--confirm", "--json")
	if err != nil {
		t.Fatalf("merge: %v\n%s", err, out)
	}
	backup, _ := mergeDetails(t, out)["backup"].(string)
	waitOpen(0, 13.5, "the open hour after the merge")
	compile(1, 101)
	waitOpen(1, 14.5, "the first compile after the merge")

	out, err = runHactlDirErr(t, dir, "stats", "merge", "--undo", backup)
	if err != nil || !strings.Contains(out, "puts the running total back") {
		t.Fatalf("undo preview: %v\n%s", err, out)
	}
	type answer struct {
		out string
		err error
	}
	done := make(chan answer, 1)
	t.Setenv("HACTL_DIR", dir)
	go func() {
		var buf, errBuf bytes.Buffer
		runErr := cmd.RunWithOutputContext(mcpserver.WithStderr(context.Background(), &errBuf),
			[]string{"hactl", "stats", "merge", "--undo", backup, "--confirm", "--json"}, &buf)
		done <- answer{buf.String(), runErr}
	}()
	for deadline := time.Now().Add(30 * time.Second); openSum(1) != nil; time.Sleep(250 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the undo did not clear the statistic within 30s")
		}
	}
	compile(2, 102)
	var res answer
	select {
	case res = <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("the undo did not finish within 90s of the compile after its clear")
	}
	if res.err != nil {
		t.Fatalf("undo: %v\n%s", res.err, res.out)
	}
	// 14.5 − 12 before the clear, + 1 the meter rose by until the compile.
	if got := mergeDetails(t, res.out)["running_total"]; got != 3.5 {
		t.Errorf("running_total = %v, want 3.5\n%s", got, res.out)
	}
	waitOpen(2, 3.5, "the open hour after the undo")
	if got := mergeSums(t, ws, newID, base); got != "-5:0.5 -4:1.5" {
		t.Errorf("restored hours: %s", got)
	}
	compile(3, 103)
	waitOpen(3, 4.5, "the first compile after the undo")
}
