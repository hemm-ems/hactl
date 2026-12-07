//go:build integration

package integration

// Long-term statistics oracles for `ent hist --long-term` (D-47, SPEC-ent-stats.md).
//
// A freshly booted rig has no long-term statistics: HA compiles them hourly,
// and only for entities with a state_class. recorder/import_statistics writes
// past-dated hourly rows through HA's own recorder (no database surgery, unlike
// the history backfill rig), so the input is authored and known in advance.
//
// The assertions have the two legs TestRecorderBackfill has:
//
//	Leg 1 (rig ⇄ HA) — what HA answers over raw WebSocket, hactl nowhere in
//	  the path. These are the facts the implementation was built on.
//	Leg 2 (hactl ⇄ HA) — hactl's answer compared against leg 1's, never
//	  against values restated here from hactl's own model.

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/hatest"
)

// statsRigHours is how many hourly rows each imported statistic carries.
const statsRigHours = 72

// statsRigIDs are the statistics this file imports. The entity-shaped ones do
// not exist as entities — import_statistics accepts that (oracle-probed), which
// is what lets the "statistic outlives its entity" case exist at all.
const (
	statsMeanID     = "sensor.oracle_stats_temp"
	statsSumID      = "sensor.oracle_stats_meter"
	statsExternalID = "oracle_stats:meter"
)

// statsRigReady records that the rig's statistics are in the shared instance.
var statsRigReady bool

func importStatisticsRig(t *testing.T) time.Time {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Hour)
	if statsRigReady {
		return now
	}
	ws := dialRawWS(t, ha.URL(), ha.Token())

	var meanRows, sumRows []map[string]any
	for h := statsRigHours; h >= 1; h-- {
		start := now.Add(-time.Duration(h) * time.Hour).Format(time.RFC3339)
		v := float64(20 + h%5)
		meanRows = append(meanRows, map[string]any{"start": start, "mean": v, "min": v - 1, "max": v + 1})
		sumRows = append(sumRows, map[string]any{"start": start, "state": float64(1000 + statsRigHours - h), "sum": float64(statsRigHours - h)})
	}
	imports := []map[string]any{
		{"statistic_id": statsMeanID, "source": "recorder", "name": nil, "unit_of_measurement": "°C", "has_mean": true, "has_sum": false},
		{"statistic_id": statsSumID, "source": "recorder", "name": nil, "unit_of_measurement": "kWh", "has_mean": false, "has_sum": true},
		{"statistic_id": statsExternalID, "source": "oracle_stats", "name": "Oracle meter", "unit_of_measurement": "kWh", "has_mean": false, "has_sum": true},
	}
	for _, meta := range imports {
		rows := sumRows
		if meta["has_mean"] == true {
			rows = meanRows
		}
		ws.mustSucceed(t, map[string]any{"type": "recorder/import_statistics", "metadata": meta, "stats": rows})
	}

	// The import is queued on the recorder thread; poll until HA answers rows
	// for every id rather than sleeping for a guessed interval.
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := statsRaw(t, ws, []string{statsMeanID, statsSumID, statsExternalID}, now.Add(-(statsRigHours+1)*time.Hour), now, "hour")
		if len(got[statsMeanID]) == statsRigHours && len(got[statsSumID]) == statsRigHours && len(got[statsExternalID]) == statsRigHours {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("imported statistics did not land within 30s: %d/%d/%d rows",
				len(got[statsMeanID]), len(got[statsSumID]), len(got[statsExternalID]))
		}
		time.Sleep(250 * time.Millisecond)
	}
	statsRigReady = true
	return now
}

// statsRaw asks statistics_during_period over raw WebSocket (leg 1).
func statsRaw(t *testing.T, ws *rawWS, ids []string, start, end time.Time, period string) map[string][]map[string]any {
	t.Helper()
	msg := map[string]any{
		"type": "recorder/statistics_during_period", "statistic_ids": ids, "period": period,
		"start_time": start.UTC().Format(time.RFC3339), "end_time": end.UTC().Format(time.RFC3339),
	}
	env := ws.mustSucceed(t, msg)
	var out map[string][]map[string]any
	if err := json.Unmarshal(env.Result, &out); err != nil {
		t.Fatalf("decoding statistics_during_period: %v\n%s", err, env.Result)
	}
	return out
}

// TestOracleStatisticsMetadataNamesOnlyKnownIds — the fork the implementation
// rests on: statistics_during_period answers `{}` for an unknown id AND for a
// known id with no rows in the window, so it cannot distinguish them; the
// metadata call can, because it lists only known ids.
func TestOracleStatisticsMetadataNamesOnlyKnownIds(t *testing.T) {
	now := importStatisticsRig(t)
	ws := dialRawWS(t, ha.URL(), ha.Token())

	if got := statsRaw(t, ws, []string{"sensor.oracle_stats_nope"}, now.Add(-24*time.Hour), now, "hour"); len(got) != 0 {
		t.Errorf("unknown id answered %v, want {}", got)
	}
	if got := statsRaw(t, ws, []string{statsMeanID}, now.Add(-1000*time.Hour), now.Add(-900*time.Hour), "hour"); len(got) != 0 {
		t.Errorf("known id, empty window answered %v, want {} — if HA now answers an empty list "+
			"for a known id, the metadata call is no longer the only way to tell the two apart", got)
	}

	env := ws.mustSucceed(t, map[string]any{
		"type":          "recorder/get_statistics_metadata",
		"statistic_ids": []string{statsMeanID, "sensor.oracle_stats_nope", statsSumID},
	})
	var meta []map[string]any
	if err := json.Unmarshal(env.Result, &meta); err != nil {
		t.Fatalf("decoding metadata: %v", err)
	}
	seen := map[string]map[string]any{}
	for _, m := range meta {
		id, _ := m["statistic_id"].(string)
		if id == "" {
			t.Errorf("metadata row without a statistic_id: %v", m)
		}
		seen[id] = m
	}
	if _, ok := seen["sensor.oracle_stats_nope"]; ok || len(seen) != 2 {
		t.Errorf("metadata answered %v; want exactly the two known ids", meta)
	}
	if m := seen[statsMeanID]; m["has_mean"] != true || m["has_sum"] != false || m["display_unit_of_measurement"] != "°C" {
		t.Errorf("mean metadata = %v", m)
	}
	if m := seen[statsSumID]; m["has_mean"] != false || m["has_sum"] != true {
		t.Errorf("sum metadata = %v", m)
	}
}

// TestOracleStatisticsPeriodsAccepted pins the period vocabulary hactl offers
// (haapi.StatisticPeriods) against what this HA accepts. It runs in both
// matrix lanes, so the previous HA series answers for itself.
func TestOracleStatisticsPeriodsAccepted(t *testing.T) {
	now := importStatisticsRig(t)
	ws := dialRawWS(t, ha.URL(), ha.Token())
	for _, p := range []string{"5minute", "hour", "day", "week", "month", "year"} {
		env := ws.send(t, map[string]any{
			"type": "recorder/statistics_during_period", "statistic_ids": []string{statsMeanID}, "period": p,
			"start_time": now.Add(-24 * time.Hour).Format(time.RFC3339),
		})
		if !env.Success {
			t.Errorf("period %q refused: %s", p, env.Error)
		}
	}
}

// TestOracleStatisticsRowsMatchHA — leg 2: hactl's `ent hist --long-term --json`
// carries exactly the rows HA answers, for a mean, a sum and an external
// statistic.
func TestOracleStatisticsRowsMatchHA(t *testing.T) {
	importStatisticsRig(t)
	ws := dialRawWS(t, ha.URL(), ha.Token())

	for _, tc := range []struct {
		id     string
		since  string
		window time.Duration
		period string
		fields []string
	}{
		{statsMeanID, "80h", 80 * time.Hour, "hour", []string{"mean", "min", "max"}},
		{statsSumID, "5d", 120 * time.Hour, "day", []string{"state", "sum", "change"}},
		{statsExternalID, "5d", 120 * time.Hour, "day", []string{"state", "sum", "change"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			rows := runHactlJSON[[]map[string]any](t, "ent", "hist", tc.id, "--long-term", "--since", tc.since, "--period", tc.period)
			// Ask HA for the same window hactl asked for. hactl's window ends at
			// its own "now"; the rows are hour-aligned and the newest imported
			// row ends at the rig's truncated hour, so ending at time.Now()
			// selects the same rows.
			want := statsRaw(t, ws, []string{tc.id}, time.Now().Add(-tc.window), time.Now(), tc.period)[tc.id]

			if len(want) == 0 {
				t.Fatalf("HA has no rows for %s — the rig did not land", tc.id)
			}
			if len(rows) != len(want) {
				t.Fatalf("hactl returned %d rows, HA %d", len(rows), len(want))
			}
			for i := range want {
				for _, f := range tc.fields {
					if fmt.Sprint(rows[i][f]) != fmt.Sprint(want[i][f]) {
						t.Errorf("row %d %s: hactl %v, HA %v", i, f, rows[i][f], want[i][f])
					}
				}
				startMS, _ := want[i]["start"].(float64)
				got, err := time.Parse(time.RFC3339Nano, fmt.Sprint(rows[i]["start"]))
				if err != nil || !got.Equal(time.UnixMilli(int64(startMS))) {
					t.Errorf("row %d start: hactl %v, HA %v ms", i, rows[i]["start"], startMS)
				}
			}
		})
	}
}

// TestStatisticsTextAndErrors drives the text rendering and the three
// "no statistic" answers through the real entry point.
func TestStatisticsTextAndErrors(t *testing.T) {
	importStatisticsRig(t)

	out := runHactl(t, "ent", "hist", statsSumID, "--long-term", "--since", "5d")
	for _, want := range []string{"long-term statistics (sum), period day", "(kWh)", "change", "state"} {
		if !strings.Contains(out, want) {
			t.Errorf("text output missing %q:\n%s", want, out)
		}
	}

	// sun.sun is real and has no state_class, so HA keeps no statistics.
	_, err := runHactlErr(t, "ent", "hist", "sun.sun", "--long-term")
	if err == nil || !strings.Contains(err.Error(), "has no long-term statistics") {
		t.Errorf("sun.sun --long-term: err = %v", err)
	}
	_, err = runHactlErr(t, "ent", "hist", "sensor.oracle_stats_nope", "--long-term")
	if err == nil || !strings.Contains(err.Error(), `no entity matches "sensor.oracle_stats_nope"`) {
		t.Errorf("unknown entity --long-term: err = %v", err)
	}
	_, err = runHactlErr(t, "ent", "hist", statsExternalID)
	if err == nil || !strings.Contains(err.Error(), "--long-term") {
		t.Errorf("external id without --long-term: err = %v", err)
	}
}

// historyRaw reads /api/history/period for one entity, hactl nowhere in the
// path, returning the first row's last_changed (zero when empty).
func historyRaw(t *testing.T, entityID string, start time.Time) time.Time {
	t.Helper()
	path := "/api/history/period/" + url.PathEscape(start.UTC().Format(time.RFC3339)) +
		"?filter_entity_id=" + url.QueryEscape(entityID) +
		"&end_time=" + url.QueryEscape(time.Now().UTC().Format(time.RFC3339))
	code, body := ddRequest(t, ha, "GET", path, nil)
	if code != 200 {
		t.Fatalf("history: HTTP %d %s", code, body)
	}
	var rows [][]struct {
		LastChanged string `json:"last_changed"`
	}
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatalf("decoding history: %v\n%s", err, body)
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return time.Time{}
	}
	ts, err := time.Parse(time.RFC3339Nano, rows[0][0].LastChanged)
	if err != nil {
		t.Fatalf("parsing last_changed %q: %v", rows[0][0].LastChanged, err)
	}
	return ts
}

// waitForHistory polls until HA's history reaches back to (or before)
// earliest — right after boot the recorder's oldest_ts is unset and every
// window starting before boot answers [] (oracle-probed; a single read races
// the recorder's first commit).
func waitForHistory(t *testing.T, entityID string, from time.Time) time.Time {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if first := historyRaw(t, entityID, from); !first.IsZero() {
			return first
		}
		if time.Now().After(deadline) {
			t.Fatalf("no history for %s from %s within 30s", entityID, from)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// TestOracleHistoryFirstRowMarksCoverage — the premise of the `ent hist`
// coverage note: a window starting before the oldest recorded state answers a
// first row AFTER the window start (the real oldest row), and a window
// starting inside the recorded range answers a first row clamped to the
// window start. If HA ever pads the start of a window it has no data for,
// the note fires never; if it stops clamping, the note fires always.
func TestOracleHistoryFirstRowMarksCoverage(t *testing.T) {
	before := time.Now().Add(-90 * 24 * time.Hour)
	first := waitForHistory(t, "sun.sun", before)
	if !first.After(before) {
		t.Errorf("window from 90 days before boot answered a first row at %s — HA padded a window it has no data for", first)
	}

	time.Sleep(2 * time.Second)
	inside := time.Now().Add(-time.Second)
	if !inside.After(first) {
		t.Fatalf("rig: %s is not inside the recorded range starting %s", inside, first)
	}
	clamped := historyRaw(t, "sun.sun", inside)
	if clamped.After(inside) {
		t.Errorf("window starting inside the recorded range answered a first row at %s, after the window start %s — "+
			"HA stopped clamping, so `ent hist` would note missing coverage on every window", clamped, inside)
	}
}

// TestStatisticsCoverageNoteEndToEnd — an entity whose history starts at
// rig boot while its long-term statistics reach three days back: `ent hist`
// without --long-term says so and names the command; `ent show` names the
// statistic; a window the history covers says nothing.
func TestStatisticsCoverageNoteEndToEnd(t *testing.T) {
	const id = "sensor.oracle_stats_live"
	if code, body := ddRequest(t, ha, "POST", "/api/states/"+id, map[string]any{
		"state": "21.5", "attributes": map[string]any{"unit_of_measurement": "°C"},
	}); code != 200 && code != 201 {
		t.Fatalf("creating %s: HTTP %d %s", id, code, body)
	}

	now := time.Now().UTC().Truncate(time.Hour)
	ws := dialRawWS(t, ha.URL(), ha.Token())
	var rows []map[string]any
	for h := statsRigHours; h >= 2; h-- {
		v := float64(20 + h%3)
		rows = append(rows, map[string]any{"start": now.Add(-time.Duration(h) * time.Hour).Format(time.RFC3339), "mean": v, "min": v, "max": v})
	}
	ws.mustSucceed(t, map[string]any{
		"type":     "recorder/import_statistics",
		"metadata": map[string]any{"statistic_id": id, "source": "recorder", "name": nil, "unit_of_measurement": "°C", "has_mean": true, "has_sum": false},
		"stats":    rows,
	})
	deadline := time.Now().Add(30 * time.Second)
	for len(statsRaw(t, ws, []string{id}, now.Add(-(statsRigHours+1)*time.Hour), now, "hour")[id]) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("imported statistics did not land within 30s")
		}
		time.Sleep(250 * time.Millisecond)
	}
	historyStart := waitForHistory(t, id, time.Now().Add(-5*24*time.Hour))

	out := runHactl(t, "ent", "hist", id, "--since", "5d")
	for _, want := range []string{"note: recorder history starts", "long-term statistics start ",
		"hactl ent hist " + id + " --since 5d --long-term"} {
		if !strings.Contains(out, want) {
			t.Errorf("ent hist --since 5d missing %q:\n%s", want, out)
		}
	}

	// A window inside the recorded history is covered: no note.
	time.Sleep(time.Until(historyStart.Add(3 * time.Second)))
	if out := runHactl(t, "ent", "hist", id, "--since", "1s"); strings.Contains(out, "note:") {
		t.Errorf("a covered window produced a note:\n%s", out)
	}

	show := runHactl(t, "ent", "show", id)
	if !strings.Contains(show, "statistics:   mean °C") {
		t.Errorf("ent show does not name the statistic:\n%s", show)
	}
	if show := runHactl(t, "ent", "show", "sun.sun"); !strings.Contains(show, "statistics:   none") {
		t.Errorf("ent show sun.sun:\n%s", show)
	}
}

// TestOracleStatisticIDsAreCaseSensitiveWhereStatesAreNot — the premise of
// `ent hist --long-term` lowercasing its id: HA's state API answers an uppercase
// entity id with the lowercase entity, while the statistics API treats the
// uppercase id as unknown. Live, `SENSOR.X --long-term` found the entity and then
// denied it had statistics.
func TestOracleStatisticIDsAreCaseSensitiveWhereStatesAreNot(t *testing.T) {
	importStatisticsRig(t)
	if code, body := ddRequest(t, ha, "GET", "/api/states/SUN.SUN", nil); code != 200 || !strings.Contains(body, `"entity_id":"sun.sun"`) {
		t.Errorf("GET /api/states/SUN.SUN: HTTP %d %s — if the state API became case-sensitive, "+
			"errNoStatistic's entity lookup no longer agrees with the lowercased statistics lookup", code, body)
	}
	ws := dialRawWS(t, ha.URL(), ha.Token())
	env := ws.mustSucceed(t, map[string]any{
		"type": "recorder/get_statistics_metadata", "statistic_ids": []string{strings.ToUpper(statsMeanID)},
	})
	if string(env.Result) != "[]" {
		t.Errorf("uppercase statistic id answered %s — the statistics API now folds case; "+
			"the lowercasing in runEntHistStats is harmless but no longer needed", env.Result)
	}

	out := runHactl(t, "ent", "hist", strings.ToUpper(statsMeanID), "--long-term", "--since", "80h")
	if !strings.Contains(out, statsMeanID+": long-term statistics") {
		t.Errorf("uppercase id through hactl:\n%s", out)
	}
}

// TestStatisticsEmptyWindowNamesTheNewestRow — the rig's statistics end at
// the last full hour before the import, so a window of the last minute is
// empty and the answer names where the rows end. Also pins that
// statistics_during_period accepts a start at the Unix epoch, which
// newestStatistic sends.
func TestStatisticsEmptyWindowNamesTheNewestRow(t *testing.T) {
	importStatisticsRig(t)
	out := runHactl(t, "ent", "hist", statsMeanID, "--long-term", "--since", "1m")
	for _, want := range []string{"no long-term statistics in the last 1m", "note: the newest row ends",
		"hactl ent hist " + statsMeanID + " --long-term --since 1d"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}

	// An id without an entity and without history points at its statistics.
	_, err := runHactlErr(t, "ent", "hist", statsMeanID, "--since", "1h")
	if err == nil || !strings.Contains(err.Error(), "it has long-term statistics") {
		t.Errorf("plain ent hist on a statistic-only id: err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// `stats ls` / `stats clear` oracles (#200, D-256…).
//
// These run on their own instance, statsHA: the family clears statistics and
// configures the Energy dashboard, and an energy configuration cannot be taken
// back to "never set up" (energy/save_prefs has no delete). Sharing `ha` would
// leave every later test on an instance with an energy dashboard.
// ---------------------------------------------------------------------------

var (
	statsHA     *hatest.Instance
	statsHAOnce sync.Once
)

func getStatsHA(t *testing.T) *hatest.Instance {
	t.Helper()
	statsHAOnce.Do(func() {
		statsHA = hatest.StartShared(t, hatest.WithFixture("basic"))
		waitForRunning(t, statsHA)
	})
	if statsHA == nil {
		t.Fatal("stats HA instance unavailable")
	}
	return statsHA
}

// importStats imports hourly kWh sum rows for each id through HA's own
// recorder and waits until the metadata names every one. A `domain:name` id is
// imported as an external statistic of source `domain`. A kWh sum is an energy
// statistic, which `stats clear` keeps (D-346): a statistic a test means to
// clear is imported with importMeanStats.
func importStats(t *testing.T, ws *rawWS, ids ...string) {
	t.Helper()
	importStatsAs(t, ws, "kWh", true, ids...)
}

// importMeanStats imports hourly °C mean rows for each id — a statistic no
// protection of D-346 applies to.
func importMeanStats(t *testing.T, ws *rawWS, ids ...string) {
	t.Helper()
	importStatsAs(t, ws, "°C", false, ids...)
}

func importStatsAs(t *testing.T, ws *rawWS, unit string, sum bool, ids ...string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Hour)
	var rows []map[string]any
	for h := 6; h >= 1; h-- {
		start := now.Add(-time.Duration(h) * time.Hour).Format(time.RFC3339)
		if sum {
			rows = append(rows, map[string]any{"start": start, "state": float64(100 - h), "sum": float64(6 - h)})
		} else {
			v := float64(20 + h)
			rows = append(rows, map[string]any{"start": start, "mean": v, "min": v - 1, "max": v + 1})
		}
	}
	for _, id := range ids {
		source := "recorder"
		var name any
		if i := strings.Index(id, ":"); i > 0 {
			source, name = id[:i], id
		}
		ws.mustSucceed(t, map[string]any{"type": "recorder/import_statistics", "stats": rows, "metadata": map[string]any{
			"statistic_id": id, "source": source, "name": name, "unit_of_measurement": unit,
			"has_mean": !sum, "has_sum": sum,
		}})
	}
	waitStatsMetadata(t, ws, ids, true)
}

// statsMetadataIDs is the ids get_statistics_metadata answers for ids (leg 1).
func statsMetadataIDs(t *testing.T, ws *rawWS, ids []string) map[string]map[string]any {
	t.Helper()
	env := ws.mustSucceed(t, map[string]any{"type": "recorder/get_statistics_metadata", "statistic_ids": ids})
	var meta []map[string]any
	if err := json.Unmarshal(env.Result, &meta); err != nil {
		t.Fatalf("decoding metadata: %v\n%s", err, env.Result)
	}
	out := map[string]map[string]any{}
	for _, m := range meta {
		id, _ := m["statistic_id"].(string)
		out[id] = m
	}
	return out
}

// waitStatsMetadata polls until every id is (present) or none is (!present).
func waitStatsMetadata(t *testing.T, ws *rawWS, ids []string, present bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := statsMetadataIDs(t, ws, ids)
		ok := true
		for _, id := range ids {
			if _, has := got[id]; has != present {
				ok = false
			}
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("metadata for %v did not become present=%v within 30s: %v", ids, present, got)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// validateStatsRaw asks recorder/validate_statistics over raw WebSocket.
func validateStatsRaw(t *testing.T, ws *rawWS) map[string][]map[string]any {
	t.Helper()
	env := ws.mustSucceed(t, map[string]any{"type": "recorder/validate_statistics"})
	var out map[string][]map[string]any
	if err := json.Unmarshal(env.Result, &out); err != nil {
		t.Fatalf("validate_statistics is not an object of issue lists: %v\n%s", err, env.Result)
	}
	return out
}

// disabledSunSensor is a sensor the basic fixture registers disabled: the sun
// integration's solar elevation/azimuth sensors are disabled by default, carry
// a state_class, and so are the natural "registered, no state" statistic.
func disabledSunSensor(t *testing.T, ws *rawWS) string {
	t.Helper()
	env := ws.mustSucceed(t, map[string]any{"type": "config/entity_registry/list"})
	var reg []map[string]any
	if err := json.Unmarshal(env.Result, &reg); err != nil {
		t.Fatalf("decoding entity registry: %v", err)
	}
	for _, e := range reg {
		id, _ := e["entity_id"].(string)
		if e["platform"] == "sun" && e["disabled_by"] != nil && strings.HasPrefix(id, "sensor.") {
			return id
		}
	}
	t.Fatalf("the basic fixture has no disabled sun sensor in its entity registry")
	return ""
}

// TestOracleValidateStatisticsShape pins the wire shape `stats ls` decodes
// (the blocking marker of #200): an object keyed by statistic id, each value
// a list of {type, data}; an imported `sensor.*` statistic without a state is
// `no_state` with data.statistic_id; an external statistic is never named.
func TestOracleValidateStatisticsShape(t *testing.T) {
	inst := getStatsHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	const gone, ext = "sensor.stats_oracle_gone", "stats_oracle:ext"
	importStats(t, ws, gone, ext)

	got := validateStatsRaw(t, ws)
	t.Logf("validate_statistics answered %d id(s)", len(got))
	issues := got[gone]
	if len(issues) != 1 || issues[0]["type"] != "no_state" {
		t.Fatalf("%s: issues %v, want exactly one no_state", gone, issues)
	}
	data, _ := issues[0]["data"].(map[string]any)
	if data["statistic_id"] != gone {
		t.Errorf("no_state data = %v, want {statistic_id: %s}", issues[0]["data"], gone)
	}
	if _, named := got[ext]; named {
		t.Errorf("an external statistic is named by validate_statistics: %v", got[ext])
	}
	for id, list := range got {
		for _, is := range list {
			if typ, _ := is["type"].(string); typ == "" {
				t.Errorf("%s: an issue without a non-empty string type: %v", id, is)
			}
		}
	}
}

// TestOracleValidateStatisticsDisabledSensorIsNoState pins the disabled trap:
// a registered sensor HA writes no state for (disabled) reads as `no_state`
// exactly like a gone one, so validate alone cannot tell them apart and the
// registry has to.
func TestOracleValidateStatisticsDisabledSensorIsNoState(t *testing.T) {
	inst := getStatsHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	disabled := disabledSunSensor(t, ws)
	importStats(t, ws, disabled)

	issues := validateStatsRaw(t, ws)[disabled]
	if len(issues) != 1 || issues[0]["type"] != "no_state" {
		t.Fatalf("disabled registered %s: issues %v, want exactly one no_state", disabled, issues)
	}
}

// TestOracleClearStatisticsResultAndAbsence pins what `stats clear` reads
// back: clear_statistics answers success with a null result once queued, and
// the id then leaves get_statistics_metadata, statistics_during_period and
// validate_statistics. A clear of an id HA has no metadata for is accepted
// the same way — success says nothing about whether anything was there.
func TestOracleClearStatisticsResultAndAbsence(t *testing.T) {
	inst := getStatsHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	const id = "sensor.stats_oracle_clear"
	importStats(t, ws, id)

	env := ws.send(t, map[string]any{"type": "recorder/clear_statistics", "statistic_ids": []string{id}})
	if !env.Success {
		t.Fatalf("clear_statistics failed: %s", env.Error)
	}
	if r := strings.TrimSpace(string(env.Result)); r != "null" {
		t.Errorf("clear_statistics result = %s, want null", r)
	}
	waitStatsMetadata(t, ws, []string{id}, false)
	now := time.Now()
	if rows := statsRaw(t, ws, []string{id}, now.Add(-24*time.Hour), now, "hour"); len(rows) != 0 {
		t.Errorf("rows survive the clear: %v", rows)
	}
	if issues, named := validateStatsRaw(t, ws)[id]; named {
		t.Errorf("validate still names the cleared id: %v", issues)
	}

	unknown := ws.send(t, map[string]any{"type": "recorder/clear_statistics", "statistic_ids": []string{"sensor.stats_oracle_never"}})
	if !unknown.Success {
		t.Errorf("clear of an unknown id: %s (want success — HA does not look before it queues)", unknown.Error)
	}
}
