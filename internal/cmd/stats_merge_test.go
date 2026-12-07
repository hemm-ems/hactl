package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/statsmerge"
)

// ---------------------------------------------------------------------------
// The merge rig: one fake Home Assistant that holds hourly and 5-minute rows
// and works off import, adjust and clear as the recorder does, so a test can
// compare what a run left behind instead of what it printed. The wire shapes
// and effects are the ones TestOracleStatsMerge and TestOracleStatsMergeWire
// pin.
// ---------------------------------------------------------------------------

type mergeStatRow struct {
	at                          time.Time
	sum, state, mean, low, high *float64
	reset                       time.Time // zero: the meter reports none
}

type mergeRig struct {
	t     *testing.T
	ts    *cmdTestServer
	clock *fakeStatsClock

	mu     sync.Mutex
	skew   time.Duration // Home Assistant's clock minus this machine's
	meta   map[string]map[string]any
	live   map[string]bool // listed by the metadata without rows, as a recorded sensor is
	hourly map[string][]mergeStatRow
	five   map[string][]mergeStatRow
	energy any
	writes []string // every write in order: "import sensor.x 3", "adjust sensor.x +10 @11", "clear sensor.x"
	sent   []map[string]any
	fail   map[string]int // write type → its how-manieth request errors, from 1
	counts map[string]int
	// onClear and onAdjust run under mu after that write.
	onClear, onAdjust func()
}

// mergeT0 is the rig's current hour; the clock starts 30 minutes into it.
var mergeT0 = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

func mergeHour(n int) time.Time { return mergeT0.Add(time.Duration(n) * time.Hour) }

func newMergeRig(t *testing.T) *mergeRig {
	t.Helper()
	r := &mergeRig{t: t, meta: map[string]map[string]any{}, live: map[string]bool{},
		hourly: map[string][]mergeStatRow{}, five: map[string][]mergeStatRow{}, fail: map[string]int{}, counts: map[string]int{},
		energy: wsErrorResponse{Code: "not_found", Message: "No prefs"}}
	r.clock = useFakeStatsClock(t, 0)
	r.clock.now = mergeT0.Add(30 * time.Minute)
	locked := func(f func(map[string]any) any) wsAnswer {
		return func(cmd map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			return f(cmd)
		}
	}
	write := func(f func(map[string]any) any) wsAnswer {
		return locked(func(cmd map[string]any) any {
			typ := fmt.Sprint(cmd["type"])
			r.counts[typ]++
			if r.fail[typ] == r.counts[typ] {
				return wsErrorResponse{Code: "home_assistant_error", Message: "database is locked"}
			}
			r.sent = append(r.sent, cmd)
			return f(cmd)
		})
	}
	ws := map[string]any{
		"recorder/get_statistics_metadata": locked(func(cmd map[string]any) any {
			out := []map[string]any{}
			ids, _ := cmd["statistic_ids"].([]any)
			for _, id := range ids {
				if m, ok := r.meta[fmt.Sprint(id)]; ok {
					out = append(out, m)
				}
			}
			return out
		}),
		"recorder/statistics_during_period": locked(r.during),
		"recorder/import_statistics":        write(r.imported),
		"recorder/adjust_sum_statistics":    write(r.adjusted),
		"recorder/clear_statistics":         write(r.cleared),
		"energy/get_prefs":                  locked(func(map[string]any) any { return r.energy }),
	}
	r.ts = startCmdServer(t, ws, map[string]http.HandlerFunc{
		"/api/": func(w http.ResponseWriter, _ *http.Request) {
			r.mu.Lock()
			at := r.clock.Now().Add(r.skew)
			r.mu.Unlock()
			w.Header().Set("Date", at.UTC().Format(http.TimeFormat))
			_, _ = fmt.Fprint(w, `{"message":"API running."}`)
		},
	})
	return r
}

var mergeUnitScale = map[string]float64{"Wh": 0.001, "kWh": 1}

func (r *mergeRig) during(cmd map[string]any) any {
	ids, _ := cmd["statistic_ids"].([]any)
	id := fmt.Sprint(ids[0])
	src := r.hourly[id]
	span := time.Hour
	if cmd["period"] == "5minute" {
		src, span = r.five[id], 5*time.Minute
	}
	from, _ := time.Parse(time.RFC3339, fmt.Sprint(cmd["start_time"]))
	to, hasEnd := time.Time{}, false
	if s, ok := cmd["end_time"].(string); ok {
		to, _ = time.Parse(time.RFC3339, s)
		hasEnd = true
	}
	factor := 1.0
	if units, ok := cmd["units"].(map[string]any); ok && r.meta[id] != nil {
		if want, ok := units[fmt.Sprint(r.meta[id]["unit_class"])].(string); ok && mergeUnitScale[want] != 0 {
			factor = mergeUnitScale[fmt.Sprint(r.meta[id]["statistics_unit_of_measurement"])] / mergeUnitScale[want]
		}
	}
	out := []map[string]any{}
	for _, row := range src {
		if row.at.Before(from) || (hasEnd && !row.at.Before(to)) {
			continue
		}
		m := map[string]any{"start": row.at.UnixMilli(), "end": row.at.Add(span).UnixMilli()}
		for k, v := range map[string]*float64{"sum": row.sum, "state": row.state, "mean": row.mean, "min": row.low, "max": row.high} {
			m[k] = nil
			if v != nil {
				m[k] = *v * factor
			}
		}
		if !row.reset.IsZero() {
			m["last_reset"] = float64(row.reset.UnixMilli()) * factor // as HA 2026.10 does
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return map[string]any{}
	}
	return map[string]any{id: out}
}

func (r *mergeRig) imported(cmd map[string]any) any {
	meta, _ := cmd["metadata"].(map[string]any)
	id := fmt.Sprint(meta["statistic_id"])
	rows, _ := cmd["stats"].([]any)
	r.writes = append(r.writes, fmt.Sprintf("import %s %d", id, len(rows)))
	if r.meta[id] == nil {
		r.meta[id] = mergeMeta(id, fmt.Sprint(meta["unit_of_measurement"]), meta["has_sum"] == true)
	}
	for _, raw := range rows {
		in, _ := raw.(map[string]any)
		at, _ := time.Parse(time.RFC3339, fmt.Sprint(in["start"]))
		val := func(k string) *float64 {
			if v, ok := in[k].(float64); ok {
				return &v
			}
			return nil
		}
		row := mergeStatRow{at: at.UTC(), sum: val("sum"), state: val("state"), mean: val("mean"), low: val("min"), high: val("max")}
		if s, ok := in["last_reset"].(string); ok {
			row.reset, _ = time.Parse(time.RFC3339, s)
		}
		r.hourly[id] = slices.DeleteFunc(r.hourly[id], func(o mergeStatRow) bool { return o.at.Equal(row.at) })
		r.hourly[id] = append(r.hourly[id], row)
	}
	slices.SortFunc(r.hourly[id], func(a, b mergeStatRow) int { return a.at.Compare(b.at) })
	return nil
}

func (r *mergeRig) adjusted(cmd map[string]any) any {
	id := fmt.Sprint(cmd["statistic_id"])
	from, _ := time.Parse(time.RFC3339, fmt.Sprint(cmd["start_time"]))
	by, _ := cmd["adjustment"].(float64)
	r.writes = append(r.writes, fmt.Sprintf("adjust %s %+g @%d", id, by, int(from.Sub(mergeT0).Hours())))
	for _, table := range [][]mergeStatRow{r.hourly[id], r.five[id]} {
		for i := range table {
			if !table[i].at.Before(from) && table[i].sum != nil {
				table[i].sum = new(*table[i].sum + by)
			}
		}
	}
	if r.onAdjust != nil {
		r.onAdjust()
	}
	return nil
}

func (r *mergeRig) cleared(cmd map[string]any) any {
	ids, _ := cmd["statistic_ids"].([]any)
	for _, raw := range ids {
		id := fmt.Sprint(raw)
		r.writes = append(r.writes, "clear "+id)
		delete(r.hourly, id)
		delete(r.five, id)
		if !r.live[id] {
			delete(r.meta, id)
		}
	}
	if r.onClear != nil {
		r.onClear()
	}
	return nil
}

func mergeMeta(id, unit string, sum bool) map[string]any {
	class := map[string]any{"kWh": "energy", "Wh": "energy", "°C": "temperature", "m³": "volume"}[unit]
	meanType := 1
	if sum {
		meanType = 0
	}
	return map[string]any{"statistic_id": id, "source": "recorder", "name": nil, "display_unit_of_measurement": unit,
		"statistics_unit_of_measurement": unit, "unit_class": class, "has_mean": !sum, "mean_type": meanType, "has_sum": sum}
}

// sums adds hourly rows of a meter from hour n on, state equal to the sum.
func (r *mergeRig) sums(id, unit string, n int, sums ...float64) *mergeRig {
	r.meta[id] = mergeMeta(id, unit, true)
	for i, v := range sums {
		r.hourly[id] = append(r.hourly[id], mergeStatRow{at: mergeHour(n + i), sum: new(v), state: new(v)})
	}
	return r
}

func (r *mergeRig) means(id, unit string, n int, means ...float64) *mergeRig {
	r.meta[id] = mergeMeta(id, unit, false)
	for i, v := range means {
		r.hourly[id] = append(r.hourly[id], mergeStatRow{at: mergeHour(n + i), mean: new(v), low: new(v - 1), high: new(v + 1)})
	}
	return r
}

// openSums adds 5-minute rows of the current hour.
func (r *mergeRig) openSums(id string, pairs ...[2]float64) *mergeRig {
	r.live[id] = true
	for i, p := range pairs {
		r.five[id] = append(r.five[id], mergeStatRow{at: mergeT0.Add(time.Duration(i) * 5 * time.Minute), sum: new(p[0]), state: new(p[1])})
	}
	return r
}

// swap is the plain case: the old meter ran for hours -10…-7, the new one
// since -7, so they share hour -7. Own totals 13 and 3.5.
func (r *mergeRig) swap() *mergeRig {
	return r.sums("sensor.old_meter", "kWh", -10, 10, 11, 12, 13).sums("sensor.new_meter", "kWh", -7, 0.5, 1.5, 2.5, 3.5)
}

func (r *mergeRig) run(args ...string) (string, error) {
	r.t.Helper()
	return runPolicyCLI(r.t, r.ts.dir, append([]string{"stats", "merge"}, args...)...)
}

func (r *mergeRig) wrote() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.writes)
}

// hours renders the hourly rows of id: "-10:10 -9:11 …" (sum, or the mean).
func (r *mergeRig) hours(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return renderMergeRows(r.hourly[id])
}

func renderMergeRows(rows []mergeStatRow) string {
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		v := row.sum
		if v == nil {
			v = row.mean
		}
		parts = append(parts, fmt.Sprintf("%g:%g", row.at.Sub(mergeT0).Hours(), math.Round(*v*1e6)/1e6))
	}
	return strings.Join(parts, " ")
}

func (r *mergeRig) assertNothingWritten(what string) {
	r.t.Helper()
	if got := r.wrote(); len(got) > 0 {
		r.t.Errorf("%s wrote %v", what, got)
	}
	if files, _ := filepath.Glob(filepath.Join(r.ts.dir, "backups", "stats", "*")); len(files) > 0 {
		r.t.Errorf("%s wrote backups %v", what, files)
	}
}

const (
	swapBefore = "-7:0.5 -6:1.5 -5:2.5 -4:3.5"
	swapAfter  = "-10:10 -9:11 -8:12 -7:13.5 -6:14.5 -5:15.5 -4:16.5"
)

// TestStatsMergePreviewChangesNothing — the dry run names the totals, the
// hours, the shift and what stays alone, and sends nothing.
func TestStatsMergePreviewChangesNothing(t *testing.T) {
	r := newMergeRig(t).swap()
	r.energy = map[string]any{"energy_sources": []any{map[string]any{"type": "grid",
		"flow_from": []any{map[string]any{"stat_energy_from": "sensor.old_meter"}}}}, "device_consumption": []any{}}
	out, err := r.run("sensor.old_meter", "sensor.new_meter")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"total: old 13 + new 3.5 = 16.5 kWh", "fill: 3 hours", "shift_new: +13 kWh from", "handover_hour:",
		"energy: the Energy dashboard names sensor.old_meter", "energy/save_prefs", "hactl stats clear sensor.old_meter",
		"use --confirm"} {
		if !strings.Contains(oneSpace(out), want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	r.assertNothingWritten("the preview")
}

// TestStatsMergeWritesInOrder — D-352: an import without rows first, then the
// shift, then the old-only hours, every import with the target's own metadata;
// the backup is on disk, the result says what was read back, the old series is
// untouched and the 5-minute rows of a live target move along.
func TestStatsMergeWritesInOrder(t *testing.T) {
	r := newMergeRig(t).swap().openSums("sensor.new_meter", [2]float64{3.6, 3.6})
	r.meta["sensor.new_meter"]["name"] = "New meter"
	out, err := r.run("sensor.old_meter", "sensor.new_meter", "--confirm", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got, want := strings.Join(r.wrote(), "; "),
		"import sensor.new_meter 0; adjust sensor.new_meter +13 @-7; import sensor.new_meter 3"; got != want {
		t.Errorf("writes\n got %s\nwant %s", got, want)
	}
	if got := r.hours("sensor.new_meter"); got != swapAfter {
		t.Errorf("merged\n got %s\nwant %s", got, swapAfter)
	}
	if got := r.hours("sensor.old_meter"); got != "-10:10 -9:11 -8:12 -7:13" {
		t.Errorf("the old series changed: %s", got)
	}
	if got := renderMergeRows(r.five["sensor.new_meter"]); got != "0:16.6" {
		t.Errorf("5-minute rows = %s, want the open hour at 16.6", got)
	}
	for _, cmd := range r.sent {
		meta, ok := cmd["metadata"].(map[string]any)
		if !ok {
			continue
		}
		if meta["name"] != "New meter" || meta["unit_class"] != "energy" || meta["mean_type"] != 0.0 ||
			meta["unit_of_measurement"] != "kWh" || meta["has_sum"] != true || meta["source"] != "recorder" {
			t.Errorf("an import carries %v, want the target's own metadata", meta)
		}
	}
	res, _ := decodeObject(t, out)["details"].(map[string]any)
	total, _ := res["total"].(map[string]any)
	if total["old"] != 13.0 || total["new"] != 3.6 || total["merged"] != 16.6 || res["read_back_hours"] != 7.0 {
		t.Errorf("result = %v", res)
	}
	backup, _ := res["backup"].(string)
	if filepath.Dir(backup) != filepath.Join(r.ts.dir, "backups", "stats") || !strings.HasSuffix(backup, "_merge_sensor.new_meter.json") {
		t.Errorf("backup path %q", backup)
	}
	st, err := os.Stat(backup)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("backup: %v %v", st, err)
	}
	b, err := readStatsBackup(backup)
	if err != nil || b.Old == nil || len(b.Old.Rows) != 4 || len(b.Target.Rows) != 4 || len(b.Fill) != 3 || len(b.Shifts) != 1 {
		t.Errorf("backup = %+v, %v; want both series and the plan", b, err)
	}
	if b != nil && *b.Target.Rows[0].Sum != 0.5 {
		t.Errorf("the backup holds the target as merged, not as it was: %v", *b.Target.Rows[0].Sum)
	}
}

// TestStatsMergeConvertsToTheTargetsUnit — D-351: HA converts the old series;
// the backup keeps it in its own unit.
func TestStatsMergeConvertsToTheTargetsUnit(t *testing.T) {
	r := newMergeRig(t).sums("sensor.old_meter", "Wh", -10, 10000, 11000, 12000).sums("sensor.new_meter", "kWh", -6, 0.5, 1.5)
	out, err := r.run("sensor.old_meter", "sensor.new_meter", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got, want := r.hours("sensor.new_meter"), "-10:10 -9:11 -8:12 -6:12.5 -5:13.5"; got != want {
		t.Errorf("merged\n got %s\nwant %s", got, want)
	}
	files, _ := filepath.Glob(filepath.Join(r.ts.dir, "backups", "stats", "*"))
	if len(files) != 1 {
		t.Fatalf("backups %v", files)
	}
	if b, err := readStatsBackup(files[0]); err != nil || *b.Old.Rows[0].Sum != 10000 {
		t.Errorf("the backup's old series is not in its own unit: %v", err)
	}
}

// TestStatsMergeCopiesMeans — a mean has nothing to shift.
func TestStatsMergeCopiesMeans(t *testing.T) {
	r := newMergeRig(t).means("sensor.old_temp", "°C", -6, 20, 21).means("sensor.new_temp", "°C", -4, 22)
	out, err := r.run("sensor.old_temp", "sensor.new_temp", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := strings.Join(r.wrote(), "; "); got != "import sensor.new_temp 0; import sensor.new_temp 2" {
		t.Errorf("writes %s", got)
	}
	if got := r.hours("sensor.new_temp"); got != "-6:20 -5:21 -4:22" || *r.hourly["sensor.new_temp"][0].low != 19 {
		t.Errorf("merged %s", got)
	}
}

// TestStatsMergeSendsChunks — at most 10,000 rows per request.
func TestStatsMergeSendsChunks(t *testing.T) {
	r := newMergeRig(t)
	old := make([]float64, statsMergeChunk+1)
	for i := range old {
		old[i] = float64(i)
	}
	r.sums("sensor.old_meter", "kWh", -len(old)-5, old...).sums("sensor.new_meter", "kWh", -5, 1)
	if out, err := r.run("sensor.old_meter", "sensor.new_meter", "--confirm"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got, want := strings.Join(r.wrote(), "; "), "import sensor.new_meter 0; adjust sensor.new_meter +10000 @-5; "+
		"import sensor.new_meter 10000; import sensor.new_meter 1"; got != want {
		t.Errorf("writes\n got %s\nwant %s", got, want)
	}
}

// TestStatsMergeStopsBeforeTheFirstShift — D-352: what HA refuses, it refuses
// before a sum has moved.
func TestStatsMergeStopsBeforeTheFirstShift(t *testing.T) {
	r := newMergeRig(t).swap()
	r.fail["recorder/import_statistics"] = 1
	out, err := r.run("sensor.old_meter", "sensor.new_meter", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if got := r.wrote(); len(got) != 0 || r.hours("sensor.new_meter") != swapBefore {
		t.Errorf("writes %v, target %s", got, r.hours("sensor.new_meter"))
	}
}

// TestStatsMergeNamesTheUndoAfterAHalfWrite — D-352, D-353: after the shift an
// error names the undo, warns against merging again, and that undo works.
func TestStatsMergeNamesTheUndoAfterAHalfWrite(t *testing.T) {
	r := newMergeRig(t).swap()
	r.fail["recorder/import_statistics"] = 2
	_, err := r.run("sensor.old_meter", "sensor.new_meter", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "do not merge again") {
		t.Fatalf("err = %v", err)
	}
	_, after, found := strings.Cut(err.Error(), "hactl stats merge --undo ")
	if !found {
		t.Fatalf("the error names no undo: %v", err)
	}
	backup, _, _ := strings.Cut(after, "`")
	if got := r.hours("sensor.new_meter"); got == swapBefore {
		t.Fatal("the shift never happened; this rig tests nothing")
	}
	if out, uerr := r.run("--undo", backup, "--confirm"); uerr != nil {
		t.Fatalf("undo: %v\n%s", uerr, out)
	}
	if got := r.hours("sensor.new_meter"); got != swapBefore {
		t.Errorf("after the undo %s, want %s", got, swapBefore)
	}
}

// TestStatsMergeReadsBackDifferences — a write HA accepted and did not carry
// out is an error, not a success.
func TestStatsMergeReadsBackDifferences(t *testing.T) {
	r := newMergeRig(t).swap()
	r.onAdjust = func() { r.hourly["sensor.new_meter"][2].sum = new(99.0) }
	_, err := r.run("sensor.old_meter", "sensor.new_meter", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "different from the plan in 1 of 7 hours") || !strings.Contains(err.Error(), "--undo") {
		t.Errorf("err = %v, want the read-back difference and the undo", err)
	}
}

// TestStatsMergeRefusals — D-351, D-349: every refusal holds in the preview
// and under --confirm, says why, and writes nothing.
func TestStatsMergeRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		seed func(*mergeRig)
		args []string
		want string
	}{
		"the same id twice": {args: []string{"sensor.new_meter", "sensor.new_meter"}, want: "both the old and the new"},
		"no old statistic":  {args: []string{"sensor.nothing", "sensor.new_meter"}, want: `no statistic matches "sensor.nothing"`},
		"no new statistic":  {args: []string{"sensor.old_meter", "sensor.nothing"}, want: `no statistic matches "sensor.nothing"`},
		"an external old":   {args: []string{"vendor:old", "sensor.new_meter"}, want: "vendor:old is an external statistic — the integration that owns it"},
		"an external new":   {args: []string{"sensor.old_meter", "vendor:new"}, want: "vendor:new is an external statistic"},
		"a sum and a mean": {seed: func(r *mergeRig) { r.means("sensor.temp", "°C", -20, 1) },
			args: []string{"sensor.temp", "sensor.new_meter"}, want: "sensor.temp is a mean and sensor.new_meter is a sum"},
		"two kinds of mean": {seed: func(r *mergeRig) {
			r.means("sensor.a", "°", -20, 1).means("sensor.b", "°", -10, 1)
			r.meta["sensor.a"]["mean_type"] = 2
		}, args: []string{"sensor.a", "sensor.b"}, want: "sensor.a is a circular mean and sensor.b is a mean"},
		"another unit class": {seed: func(r *mergeRig) { r.sums("sensor.water", "m³", -20, 1, 2) },
			args: []string{"sensor.water", "sensor.new_meter"}, want: "has no conversion between them"},
		"two currencies": {seed: func(r *mergeRig) { r.sums("sensor.c1", "EUR", -20, 1, 2).sums("sensor.c2", "CHF", -10, 1) },
			args: []string{"sensor.c1", "sensor.c2"}, want: "in EUR and sensor.c2 in CHF"},
		"parallel series": {seed: func(r *mergeRig) { r.sums("sensor.twin", "kWh", -12, 1, 2, 3, 4, 5, 6, 7) },
			args: []string{"sensor.twin", "sensor.new_meter"}, want: "ran in parallel"},
		"nothing to fill": {seed: func(r *mergeRig) { r.sums("sensor.short", "kWh", -6, 1) },
			args: []string{"sensor.short", "sensor.new_meter"}, want: "nothing to fill"},
		"a drop at the splice": {seed: func(r *mergeRig) {
			r.sums("sensor.odd_new", "kWh", -20, 50, 51, 52).sums("sensor.odd_new", "kWh", -10, 30, 31)
			r.sums("sensor.odd_old", "kWh", -15, 5, 6)
		}, args: []string{"sensor.odd_old", "sensor.odd_new"}, want: "drops from 52 kWh to 30 kWh"},
	} {
		r := newMergeRig(t).swap()
		if c.seed != nil {
			c.seed(r)
		}
		for _, extra := range [][]string{nil, {"--confirm"}} {
			out, err := r.run(append(slices.Clone(c.args), extra...)...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s %v: err = %v, want %q\n%s", name, extra, err, c.want, out)
			}
		}
		r.assertNothingWritten(name)
	}
}

// TestStatsMergeRefusesTheHourThatJustEnded — D-350: no hour from HA's current
// hour on is written, nor the one before it until ten minutes past; at that
// minute the same command passes.
func TestStatsMergeRefusesTheHourThatJustEnded(t *testing.T) {
	r := newMergeRig(t).sums("sensor.old_meter", "kWh", -3, 1, 2, 3).sums("sensor.new_meter", "kWh", -10, 1)
	r.clock.now = mergeT0.Add(9*time.Minute + 59*time.Second)
	for _, extra := range [][]string{nil, {"--confirm"}} {
		_, err := r.run(append([]string{"sensor.old_meter", "sensor.new_meter"}, extra...)...)
		if err == nil || !strings.Contains(err.Error(), "may still be writing") || !strings.Contains(err.Error(), "Run it again from") {
			t.Fatalf("%v: err = %v, want the hour refused", extra, err)
		}
	}
	r.assertNothingWritten("ten minutes early")
	r.clock.now = mergeT0.Add(10 * time.Minute)
	if out, err := r.run("sensor.old_meter", "sensor.new_meter", "--confirm"); err != nil {
		t.Errorf("at ten past: %v\n%s", err, out)
	}
}

// TestStatsMergeCutoffTrustsTheEarlierClock — D-350: whichever clock runs
// ahead, the earlier one decides.
func TestStatsMergeCutoffTrustsTheEarlierClock(t *testing.T) {
	for name, skew := range map[string]time.Duration{"Home Assistant behind": -time.Hour, "Home Assistant ahead": time.Hour} {
		r := newMergeRig(t).sums("sensor.old_meter", "kWh", -3, 1, 2, 3).sums("sensor.new_meter", "kWh", -10, 1)
		r.skew = skew
		if skew > 0 {
			r.clock.now = r.clock.now.Add(-time.Hour)
		}
		_, err := r.run("sensor.old_meter", "sensor.new_meter", "--confirm")
		if err == nil || !strings.Contains(err.Error(), "may still be writing") {
			t.Errorf("%s: err = %v, want hour -1 refused", name, err)
		}
		r.assertNothingWritten(name)
	}
	for at, want := range map[time.Duration]int{0: -1, 9 * time.Minute: -1, 10 * time.Minute: 0, 59 * time.Minute: 0} {
		if got := statsMergeCutoff(mergeT0.Add(at)); !got.Equal(mergeHour(want)) {
			t.Errorf("cutoff at +%s = %s, want hour %d", at, got, want)
		}
	}
}

// TestStatsMergeRefusedByItsPlan — D-354: the merge asks edit on the new id,
// the undo edit and delete, before any refusal of their own; the merge also
// asks read on the old id, whose rows it copies.
func TestStatsMergeRefusedByItsPlan(t *testing.T) {
	r := newMergeRig(t).swap()
	merge := []string{"sensor.old_meter", "sensor.new_meter"}
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"entity:sensor.new_*/stats\": [edit]\n"))
	const edit = `edit entity:sensor.new_meter/stats — deny "entity:sensor.new_*/stats" [edit] (line 6)`
	for _, args := range [][]string{merge, append(slices.Clone(merge), "--confirm"), {"sensor.nothing", "sensor.new_meter"}} {
		out, err := r.run(args...)
		assertRefused(t, strings.Join(args, " "), out, err, edit)
	}
	writePolicyFile(t, r.ts.dir, policyAllowEverything)
	out, err := r.run("sensor.old_meter", "vendor:new")
	assertRefused(t, "an external id", out, err, "edit statistic:vendor:new — fail-closed: no address")
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"entity:sensor.old_*/stats\": [read]\n"))
	out, err = r.run(merge...)
	assertRefused(t, "a hidden old series", out, err, "read entity:sensor.old_meter/stats")
	r.assertNothingWritten("policy")

	// A profile that may edit but not delete merges and cannot undo.
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"entity:*/stats\": [delete]\n"))
	if out, err = r.run(append(slices.Clone(merge), "--confirm")...); err != nil {
		t.Fatalf("merge under edit: %v\n%s", err, out)
	}
	files, _ := filepath.Glob(filepath.Join(r.ts.dir, "backups", "stats", "*"))
	for _, extra := range [][]string{nil, {"--confirm"}} {
		out, err = r.run(append([]string{"--undo", files[0]}, extra...)...)
		assertRefused(t, "undo", out, err, "delete entity:sensor.new_meter/stats")
	}
	if got := r.hours("sensor.new_meter"); got != swapAfter {
		t.Errorf("a refused undo changed the statistic: %s", got)
	}
}

// oneSpace collapses the padding a result puts between a key and its value.
func oneSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

func resultDetail(t *testing.T, out, key string) string {
	t.Helper()
	details, _ := decodeObject(t, out)["details"].(map[string]any)
	v, _ := details[key].(string)
	return v
}

// mergedRig is a rig after a confirmed merge of swap, with its backup.
func mergedRig(t *testing.T, seed func(*mergeRig)) (*mergeRig, string) {
	t.Helper()
	r := newMergeRig(t).swap()
	if seed != nil {
		seed(r)
	}
	out, err := r.run("sensor.old_meter", "sensor.new_meter", "--confirm", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	backup := resultDetail(t, out, "backup")
	r.mu.Lock()
	r.writes = nil
	r.mu.Unlock()
	return r, backup
}

// TestStatsMergeUndoRoundTrip — D-353: the preview changes nothing and says
// what is lost; the confirmed run saves, checks, clears, imports; the result
// can itself be undone, and a second undo has nothing to do.
func TestStatsMergeUndoRoundTrip(t *testing.T) {
	r, backup := mergedRig(t, nil)
	out, err := r.run("--undo", backup)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"restores: sensor.new_meter — 4 hours", "removes: 3 hours the merge filled",
		"5-minute rows are lost", "use --confirm"} {
		if !strings.Contains(oneSpace(out), want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if got := r.wrote(); len(got) != 0 || r.hours("sensor.new_meter") != swapAfter {
		t.Fatalf("the preview wrote %v", got)
	}
	out, err = r.run("--undo", backup, "--confirm", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got, want := strings.Join(r.wrote(), "; "),
		"import sensor.new_meter 0; clear sensor.new_meter; import sensor.new_meter 4"; got != want {
		t.Errorf("writes\n got %s\nwant %s", got, want)
	}
	if got := r.hours("sensor.new_meter"); got != swapBefore {
		t.Errorf("restored\n got %s\nwant %s", got, swapBefore)
	}
	second := resultDetail(t, out, "backup")
	if second == "" || second == backup || !strings.Contains(second, "_undo_") {
		t.Errorf("the undo's own backup is %q", second)
	}
	if out, err = r.run("--undo", backup, "--confirm"); err != nil || !strings.Contains(out, "nothing to undo") {
		t.Errorf("a second undo: %v\n%s", err, out)
	}
	if out, err = r.run("--undo", second, "--confirm"); err != nil || r.hours("sensor.new_meter") != swapAfter {
		t.Errorf("undoing the undo: %v, %s\n%s", err, r.hours("sensor.new_meter"), out)
	}
}

// TestStatsMergeUndoKeepsWhatWasRecordedSince — hours compiled after the merge
// survive, on the restored running total, and a live sensor is put back on it:
// after a clear HA counts its sum from zero.
func TestStatsMergeUndoKeepsWhatWasRecordedSince(t *testing.T) {
	r, backup := mergedRig(t, func(r *mergeRig) { r.live["sensor.new_meter"] = true })
	r.mu.Lock()
	r.hourly["sensor.new_meter"] = append(r.hourly["sensor.new_meter"], mergeStatRow{at: mergeHour(-3), sum: new(17.5), state: new(4.5)})
	r.five["sensor.new_meter"] = []mergeStatRow{{at: mergeT0.Add(20 * time.Minute), sum: new(18.0), state: new(5.0)}}
	r.onClear = func() {
		// the next compile: the meter went on to 5.4, the sum starts at 0.1
		r.five["sensor.new_meter"] = []mergeStatRow{{at: mergeT0.Add(25 * time.Minute), sum: new(0.1), state: new(5.4)}}
	}
	r.mu.Unlock()
	out, err := r.run("--undo", backup)
	if err != nil || !strings.Contains(oneSpace(out), "keeps: 1 hour") || !strings.Contains(out, "compiled since, their sums moved by -13 kWh") ||
		!strings.Contains(out, "live:") {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	if out, err = r.run("--undo", backup, "--confirm"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got, want := r.hours("sensor.new_meter"), swapBefore+" -3:4.5"; got != want {
		t.Errorf("restored\n got %s\nwant %s", got, want)
	}
	// 18 − 13 = 5 before the clear, + 0.4 the meter rose by meanwhile
	if got := *r.five["sensor.new_meter"][0].sum; math.Abs(got-5.4) > 1e-9 {
		t.Errorf("running total %v, want 5.4", got)
	}
	if !strings.Contains(oneSpace(out), "running total: 5.4 kWh") {
		t.Errorf("result:\n%s", out)
	}
}

// TestStatsMergeUndoSaysWhatToAddWhenTheSensorStaysSilent — no 5-minute row
// comes after the clear: the undo stands and names the amount.
func TestStatsMergeUndoSaysWhatToAddWhenTheSensorStaysSilent(t *testing.T) {
	r, backup := mergedRig(t, func(r *mergeRig) { r.live["sensor.new_meter"] = true })
	r.five["sensor.new_meter"] = []mergeStatRow{{at: mergeT0.Add(20 * time.Minute), sum: new(17.0), state: new(4.0)}}
	out, err := r.run("--undo", backup, "--confirm", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if warnings := fmt.Sprint(decodeObject(t, out)["warnings"]); !strings.Contains(warnings, "Add 4 kWh to its sum") {
		t.Errorf("warnings %s, want the amount", warnings)
	}
	if got := r.hours("sensor.new_meter"); got != swapBefore {
		t.Errorf("restored %s", got)
	}
}

// TestStatsMergeUndoFinishesAfterAnInterruption — an undo that stopped between
// its clear and its import names its own backup, and that one restores the
// statistic as it was before the undo.
func TestStatsMergeUndoFinishesAfterAnInterruption(t *testing.T) {
	r, backup := mergedRig(t, nil)
	r.fail["recorder/import_statistics"] = r.counts["recorder/import_statistics"] + 2
	_, err := r.run("--undo", backup, "--confirm")
	if err == nil || r.hours("sensor.new_meter") != "" {
		t.Fatalf("err = %v, rows %s", err, r.hours("sensor.new_meter"))
	}
	_, after, found := strings.Cut(err.Error(), "hactl stats merge --undo ")
	own, _, _ := strings.Cut(after, "`")
	if !found || own == backup {
		t.Fatalf("the error does not name the undo's own backup: %v", err)
	}
	if out, rerr := r.run("--undo", own, "--confirm"); rerr != nil || r.hours("sensor.new_meter") != swapAfter {
		t.Errorf("finishing: %v, %s\n%s", rerr, r.hours("sensor.new_meter"), out)
	}
}

// TestStatsMergeUndoRefusesWhatIsNoBackup — the value judged in the preview
// and under --confirm alike, before anything is sent.
func TestStatsMergeUndoRefusesWhatIsNoBackup(t *testing.T) {
	r := newMergeRig(t).swap()
	other := filepath.Join(t.TempDir(), "other.json")
	if err := os.WriteFile(other, []byte(`{"views":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "external.json")
	raw, err := json.Marshal(statsBackup{Format: statsBackupFormat})
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte(`"statistic_id":""`), []byte(`"statistic_id":"vendor:meter"`), 1)
	if err := os.WriteFile(external, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--undo", other}, "is no backup of `stats merge`"},
		{[]string{"--undo", filepath.Join(r.ts.dir, "missing.json")}, "reading the backup"},
		{[]string{"--undo", ""}, "--undo takes the backup"},
		{[]string{"--undo", external}, "vendor:meter is an external statistic"},
		{[]string{"sensor.new_meter", "--undo", other}, "--undo takes the backup alone"},
		{[]string{"sensor.new_meter"}, "takes two statistic ids"},
		{nil, "takes two statistic ids"},
	} {
		for _, extra := range [][]string{nil, {"--confirm"}} {
			out, err := r.run(append(slices.Clone(c.args), extra...)...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v %v: err = %v, want %q\n%s", c.args, extra, err, c.want, out)
			}
		}
	}
	r.assertNothingWritten("no backup")
}

// A reset time is no reading: what HA makes of it in a converted read must not
// reach the target, and the own read's hours decide.
func TestStatsMergeKeepsLastResetAcrossUnits(t *testing.T) {
	r := newMergeRig(t).sums("sensor.old_meter", "Wh", -10, 10000, 11000, 12000).sums("sensor.new_meter", "kWh", -6, 0.5, 1.5)
	reset := mergeHour(-30)
	r.hourly["sensor.old_meter"][1].reset = reset
	if out, _, err := runReads(t, r.ts.dir, "stats", "merge", "sensor.old_meter", "sensor.new_meter", "--confirm"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got := r.hourly["sensor.new_meter"]
	if len(got) != 5 || !got[0].reset.IsZero() || !got[1].reset.Equal(reset) || !got[2].reset.IsZero() {
		t.Errorf("last_reset after the merge: %+v, want %s on the second hour alone", got, reset)
	}
	own := []statsmerge.Row{{Start: mergeHour(-2), LastReset: &reset}}
	if rows := withOwnLastReset([]statsmerge.Row{{Start: mergeHour(-2)}, {Start: mergeHour(-1)}}, own); len(rows) != 1 || rows[0].LastReset != &reset {
		t.Errorf("rows = %+v, want the hour both reads hold", rows)
	}
}
