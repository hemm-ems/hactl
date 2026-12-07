package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
	"github.com/hemm-ems/hactl/internal/policy/request"
)

// ---------------------------------------------------------------------------
// stats ls / stats clear (#200, D-256..D-262) at the unit tier.
//
// One fake instance holds the statistics, HA's validation of them, the entity
// registry, the states and the energy configuration; a clear removes what it
// names from the metadata and the validation, so a confirmed run's read-back
// sees what HA would show it. The wire shapes are the ones the oracles pin
// (internal/integration/statistics_oracle_test.go): validate_statistics is an
// object keyed by statistic id, each value a list of {type, data}, and a
// clear answers a null result — or, after HA's 10 s wait, error "timeout"
// while the job stays queued.
// ---------------------------------------------------------------------------

type statsRig struct {
	t  *testing.T
	ts *cmdTestServer

	mu       sync.Mutex
	meta     map[string]map[string]any
	issues   map[string][]map[string]any
	registry []map[string]any
	states   []map[string]any
	energy   any // a prefs document, or a wsErrorResponse
	grep     map[string]string
	// clearMode decides what a clear request does: "" removes the ids at once
	// and answers null; "timeout" answers HA's timeout and removes them after
	// lateBy; "stuck" answers the timeout and never removes them; "error"
	// answers an error and removes nothing.
	clearMode   string
	lateBy      time.Duration
	clears      [][]string
	statesReads int
	onStates    func(n int, r *statsRig) // runs under mu before the answer
	// months are the month rows statistics_during_period answers per id
	// (D-346); monthAsks records the ids of every such request, monthErr
	// answers each with an error, onMonths runs under mu before the answer.
	months    map[string][]map[string]any
	monthAsks [][]string
	monthErr  bool
	onMonths  func(n int, r *statsRig)
}

func newStatsRig(t *testing.T, withCompanion bool) *statsRig {
	t.Helper()
	r := &statsRig{t: t, meta: map[string]map[string]any{}, issues: map[string][]map[string]any{},
		energy: wsErrorResponse{Code: "not_found", Message: "No prefs"}, grep: map[string]string{},
		months: map[string][]map[string]any{}}
	ws := map[string]any{
		// The month rows of D-346's summary, in the shape the oracle pins
		// (TestOracleMonthChangeCountsTheFirstSumFromZero): an object keyed by
		// id, an id without rows absent.
		"recorder/statistics_during_period": wsAnswer(r.answerMonths),
		"recorder/list_statistic_ids": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			out := make([]map[string]any, 0, len(r.meta))
			for _, id := range sortedKeys(r.meta) {
				out = append(out, r.meta[id])
			}
			return out
		}),
		"recorder/get_statistics_metadata": wsAnswer(func(cmd map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			out := []map[string]any{}
			ids, _ := cmd["statistic_ids"].([]any)
			for _, raw := range ids {
				if m, ok := r.meta[fmt.Sprint(raw)]; ok {
					out = append(out, m)
				}
			}
			return out
		}),
		"recorder/validate_statistics": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			out := map[string]any{}
			for id, list := range r.issues {
				out[id] = list
			}
			return out
		}),
		"recorder/clear_statistics": wsAnswer(func(cmd map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			raw, _ := cmd["statistic_ids"].([]any)
			ids := make([]string, 0, len(raw))
			for _, v := range raw {
				ids = append(ids, fmt.Sprint(v))
			}
			r.clears = append(r.clears, ids)
			timeout := wsErrorResponse{Code: "timeout", Message: "clear_statistics timed out"}
			switch r.clearMode {
			case "timeout":
				time.AfterFunc(r.lateBy, func() { r.drop(ids) })
				return timeout
			case "stuck":
				return timeout
			case "error":
				return wsErrorResponse{Code: "home_assistant_error", Message: "database is locked"}
			}
			r.dropLocked(ids)
			return nil
		}),
		"config/entity_registry/list": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			return append([]map[string]any{}, r.registry...)
		}),
		"energy/get_prefs": wsAnswer(func(map[string]any) any {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.energy
		}),
		"lovelace/dashboards/list": []any{},
		"lovelace/config":          wsErrorResponse{Code: "config_not_found", Message: "No config found."},
	}
	httpHandlers := map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			r.mu.Lock()
			r.statesReads++
			if r.onStates != nil {
				r.onStates(r.statesReads, r)
			}
			out := append([]map[string]any{}, r.states...)
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		},
		"/v1/ref/grep": func(w http.ResponseWriter, req *http.Request) {
			term := req.URL.Query().Get("term")
			r.mu.Lock()
			hits := r.grep[term]
			r.mu.Unlock()
			if hits == "" {
				hits = "[]"
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"term":%q,"regex":true,"hits":%s,"total":0,"truncated":false,"sources":[]}`, term, hits) //nolint:gosec // hits are fixtures this test set, written to its own httptest server
		},
	}
	r.ts = startCmdServer(t, ws, httpHandlers)
	if withCompanion {
		pointAtCompanion(t, r.ts)
	}
	useFakeStatsClock(t, 2*time.Millisecond)
	return r
}

// fakeStatsClock runs the wait on virtual time: Sleep moves the clock on at
// once, after a short real pause (real, so a rig clearing "late" gets there).
type fakeStatsClock struct {
	mu     sync.Mutex
	now    time.Time
	pause  time.Duration
	sleeps []time.Duration
}

func (c *fakeStatsClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeStatsClock) Sleep(_ context.Context, d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.sleeps = append(c.sleeps, d)
	c.mu.Unlock()
	time.Sleep(c.pause)
}

func (c *fakeStatsClock) elapsed(since time.Time) time.Duration { return c.Now().Sub(since) }

// useFakeStatsClock installs a fake clock for the rest of the test.
func useFakeStatsClock(t *testing.T, pause time.Duration) *fakeStatsClock {
	t.Helper()
	c := &fakeStatsClock{now: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC), pause: pause}
	old := statsClearClock
	statsClearClock = c
	t.Cleanup(func() { statsClearClock = old })
	return c
}

func (r *statsRig) drop(ids []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dropLocked(ids)
}

func (r *statsRig) dropLocked(ids []string) {
	for _, id := range ids {
		delete(r.meta, id)
		delete(r.issues, id)
	}
}

// stat adds a °C mean statistic — one D-346 does not protect; issues are HA's
// validation issue types for it.
func (r *statsRig) stat(id, source string, issues ...string) *statsRig {
	return r.statAs(id, source, "°C", false, "temperature", issues...)
}

// statAs adds a statistic with the metadata D-346's criterion reads, in the
// shape TestOracleStatisticIDsCarryUnitClassAndSum pins; unitClass "" is null.
func (r *statsRig) statAs(id, source, unit string, sum bool, unitClass string, issues ...string) *statsRig {
	var class any
	if unitClass != "" {
		class = unitClass
	}
	meanType := 1
	if sum {
		meanType = 0
	}
	r.meta[id] = map[string]any{"statistic_id": id, "source": source, "name": nil,
		"display_unit_of_measurement": unit, "statistics_unit_of_measurement": unit, "unit_class": class,
		"has_mean": !sum, "mean_type": meanType, "has_sum": sum}
	for _, typ := range issues {
		r.issues[id] = append(r.issues[id], map[string]any{"type": typ, "data": map[string]any{"statistic_id": id}})
	}
	return r
}

// gone adds a statistic of a deleted sensor: no_state, nothing owns it.
func (r *statsRig) gone(id string) *statsRig { return r.stat(id, "recorder", statsNoState) }

// goneEnergy adds an orphaned kWh meter whose month changes are changes (one
// month row each); no changes means no rows at all.
func (r *statsRig) goneEnergy(id string, changes ...any) *statsRig {
	r.statAs(id, "recorder", "kWh", true, "energy", statsNoState)
	r.monthRows(id, changes...)
	return r
}

// monthRows sets id's month rows, one per change, from 2026-09 on (UTC month
// starts, as HA's rig answers them).
func (r *statsRig) monthRows(id string, changes ...any) {
	rows := make([]map[string]any, 0, len(changes))
	for i, c := range changes {
		start := time.Date(2026, time.Month(9+i), 1, 0, 0, 0, 0, time.UTC)
		end := start.AddDate(0, 1, 0)
		rows = append(rows, map[string]any{"start": start.UnixMilli(), "end": end.UnixMilli(), "change": c})
	}
	r.months[id] = rows
}

// answerMonths is the rig's recorder/statistics_during_period.
func (r *statsRig) answerMonths(cmd map[string]any) any {
	r.mu.Lock()
	defer r.mu.Unlock()
	raw, _ := cmd["statistic_ids"].([]any)
	ids := make([]string, 0, len(raw))
	for _, v := range raw {
		ids = append(ids, fmt.Sprint(v))
	}
	r.monthAsks = append(r.monthAsks, ids)
	if r.onMonths != nil {
		r.onMonths(len(r.monthAsks), r)
	}
	if r.monthErr {
		return wsErrorResponse{Code: "home_assistant_error", Message: "recorder busy"}
	}
	if cmd["period"] != "month" || fmt.Sprint(cmd["types"]) != "[change]" {
		return wsErrorResponse{Code: "invalid_format", Message: fmt.Sprintf("unexpected period %v types %v", cmd["period"], cmd["types"])}
	}
	out := map[string]any{}
	for _, id := range ids {
		if rows, ok := r.months[id]; ok && len(rows) > 0 {
			out[id] = rows
		}
	}
	return out
}

func (r *statsRig) asks() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.monthAsks)
}

func (r *statsRig) registered(id string, disabledBy any) *statsRig {
	r.registry = append(r.registry, map[string]any{"entity_id": id, "platform": "template",
		"unique_id": "u-" + id, "config_entry_id": nil, "disabled_by": disabledBy})
	return r
}

func (r *statsRig) run(args ...string) (string, error) {
	r.t.Helper()
	return runPolicyCLI(r.t, r.ts.dir, append([]string{"stats"}, args...)...)
}

func (r *statsRig) cleared() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.clears)
}

func (r *statsRig) assertNothingCleared(what string) {
	r.t.Helper()
	if got := r.cleared(); len(got) > 0 {
		r.t.Errorf("%s: sent clear_statistics %v although the run refused", what, got)
	}
}

// gridEnergyPrefs is an energy configuration whose grid source names
// sensor.grid_import.
func gridEnergyPrefs() map[string]any {
	const statID = "sensor.grid_import"
	return map[string]any{
		"energy_sources":     []any{map[string]any{"type": "grid", "stat_energy_from": statID, "stat_cost": nil}},
		"device_consumption": []any{}, "device_consumption_water": []any{},
	}
}

// TestStatsLsListsEveryStatisticWithItsIssues — the plain listing: every
// statistic, its source and unit, the issue types HA's validation reports;
// --issue narrows to one type; --json carries the issues as an array.
func TestStatsLsListsEveryStatisticWithItsIssues(t *testing.T) {
	r := newStatsRig(t, false).
		gone("sensor.old_meter").
		stat("sensor.power", "recorder", "units_changed").
		stat("tibber:price", "tibber")
	out, err := r.run("ls")
	if err != nil {
		t.Fatalf("stats ls: %v\n%s", err, out)
	}
	for _, want := range []string{"sensor.old_meter", "no_state", "sensor.power", "units_changed", "tibber:price", "tibber"} {
		if !strings.Contains(out, want) {
			t.Errorf("listing lacks %q:\n%s", want, out)
		}
	}
	out, err = r.run("ls", "--issue", "units_changed")
	if err != nil || !strings.Contains(out, "sensor.power") || strings.Contains(out, "sensor.old_meter") {
		t.Errorf("--issue units_changed: %v\n%s", err, out)
	}
	out, err = r.run("ls", "--json")
	if err != nil {
		t.Fatalf("--json: %v\n%s", err, out)
	}
	var rows []map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &rows); jsonErr != nil {
		t.Fatalf("--json is not one array: %v\n%s", jsonErr, out)
	}
	for _, row := range rows {
		if _, isList := row["issues"].([]any); !isList {
			t.Errorf("row %v: issues is not an array", row)
		}
	}
	if r.cleared() != nil {
		t.Errorf("a listing sent clear_statistics")
	}
}

// TestStatsLsOrphanedIsWhatNothingOwns — D-258: an orphan is no_state, has no
// registry entry (a disabled sensor is no_state too, and is not one), is the
// recorder's own (never an external statistic), and its status says whether
// something still names it — or that the search could not read everything.
func TestStatsLsOrphanedIsWhatNothingOwns(t *testing.T) {
	r := newStatsRig(t, true).
		gone("sensor.old_meter").
		gone("sensor.grid_import").
		gone("sensor.disabled_one").registered("sensor.disabled_one", "user").
		stat("tibber:price", "tibber").
		stat("sensor.power", "recorder", "units_changed")
	r.energy = gridEnergyPrefs()
	out, err := r.run("ls", "--orphaned")
	if err != nil {
		t.Fatalf("stats ls --orphaned: %v\n%s", err, out)
	}
	for _, want := range []string{
		"sensor.old_meter", "orphaned",
		"sensor.grid_import", "referenced", "energy: energy_sources[0].stat_energy_from",
		"1 no_state statistic(s) belong to registered entities (1 disabled)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("--orphaned lacks %q:\n%s", want, out)
		}
	}
	for _, never := range []string{"tibber:price", "sensor.power", "sensor.disabled_one  "} {
		if strings.Contains(out, never) {
			t.Errorf("--orphaned lists %q:\n%s", never, out)
		}
	}

	// No companion: the config files were not searched, so nothing is proven
	// orphaned.
	r2 := newStatsRig(t, false).gone("sensor.old_meter")
	out, err = r2.run("ls", "--orphaned")
	if err != nil || !strings.Contains(out, "no_state unproven") || strings.Contains(out, "no_state orphaned") {
		t.Errorf("--orphaned without a companion: %v\n%s", err, out)
	}
}

// TestStatsClearNamedIsAllOrNothing — D-259: a named id HA has no statistic
// for, a registered entity's statistic (no override), one with a live state
// and a referenced one (without --force-refs) each refuse the whole run.
func TestStatsClearNamedIsAllOrNothing(t *testing.T) {
	r := newStatsRig(t, true).
		gone("sensor.old_meter").
		gone("sensor.grid_import").
		gone("sensor.kept_entity").registered("sensor.kept_entity", nil).
		stat("sensor.live_one", "recorder")
	r.states = append(r.states, liveState("sensor.live_one", "3"))
	r.energy = gridEnergyPrefs()

	for _, tc := range []struct {
		id, want string
	}{
		{"sensor.nope", "no such statistic"},
		{"sensor.kept_entity", "hactl ent delete sensor.kept_entity"},
		{"sensor.live_one", "live: sensor.live_one has a state"},
		{"sensor.grid_import", "energy: energy_sources[0].stat_energy_from"},
	} {
		for _, extra := range [][]string{nil, {"--confirm"}} {
			args := append([]string{"clear", "sensor.old_meter", tc.id}, extra...)
			out, err := r.run(args...)
			if err == nil || !strings.Contains(err.Error(), "nothing was cleared") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%v: err = %v, want a refusal naming %q\n%s", args, err, tc.want, out)
			}
		}
	}
	r.assertNothingCleared("named refusals")

	// --force-refs lets a referenced statistic go; a registered one never.
	out, err := r.run("clear", "sensor.grid_import", "--force-refs", "--confirm")
	if err != nil || !strings.Contains(out, "cleared sensor.grid_import") {
		t.Errorf("--force-refs: %v\n%s", err, out)
	}
	if _, err = r.run("clear", "sensor.kept_entity", "--force-refs", "--confirm"); err == nil {
		t.Errorf("--force-refs cleared a registered entity's statistics")
	}
}

// TestStatsClearOrphanedKeepsTheRestWithTheirReasons — D-259/D-260: the bulk
// run clears the orphans, lists every other no_state statistic as kept with
// why, never touches other issue types, and refuses more than --max.
func TestStatsClearOrphanedKeepsTheRestWithTheirReasons(t *testing.T) {
	r := newStatsRig(t, true).
		gone("sensor.old_a").
		gone("sensor.old_b").
		gone("sensor.grid_import").
		gone("sensor.disabled_one").registered("sensor.disabled_one", "integration").
		stat("sensor.power", "recorder", "units_changed")
	r.energy = gridEnergyPrefs()

	out, err := r.run("clear", "--orphaned")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	for _, want := range []string{"sensor.old_a", "sensor.old_b", "keep: referenced in 1 place(s)",
		"keep: disabled: sensor.disabled_one", "use --confirm"} {
		if !strings.Contains(out, want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "sensor.power") {
		t.Errorf("preview decides about a units_changed statistic:\n%s", out)
	}
	r.assertNothingCleared("preview")

	if out, err = r.run("clear", "--orphaned", "--max", "1", "--confirm"); err == nil ||
		!strings.Contains(err.Error(), "more than --max 1") {
		t.Errorf("--max 1: %v\n%s", err, out)
	}
	r.assertNothingCleared("--max")

	if out, err = r.run("clear", "--orphaned", "--pattern", "nothing_like_it"); err == nil {
		t.Errorf("an empty selection is not an error:\n%s", out)
	}

	out, err = r.run("clear", "--orphaned", "--confirm")
	if err != nil {
		t.Fatalf("--confirm: %v\n%s", err, out)
	}
	if got := r.cleared(); len(got) != 1 || !slices.Equal(got[0], []string{"sensor.old_a", "sensor.old_b"}) {
		t.Errorf("clear requests %v, want one request for the two orphans", got)
	}
	for _, want := range []string{"cleared sensor.old_a", "cleared sensor.old_b", "kept sensor.grid_import"} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
	r.mu.Lock()
	_, stillThere := r.meta["sensor.grid_import"]
	r.mu.Unlock()
	if !stillThere {
		t.Errorf("the referenced statistic was cleared")
	}
}

// TestStatsClearPartialSearchRefusesUnlessAllowed — without a companion the
// config files are unread: the run refuses unless --allow-partial (D-259).
func TestStatsClearPartialSearchRefusesUnlessAllowed(t *testing.T) {
	r := newStatsRig(t, false).gone("sensor.old_a")
	out, err := r.run("clear", "--orphaned", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "--allow-partial") {
		t.Errorf("partial search: %v\n%s", err, out)
	}
	r.assertNothingCleared("partial search")
	out, err = r.run("clear", "--orphaned", "--confirm", "--allow-partial")
	if err != nil || !strings.Contains(out, "cleared sensor.old_a") {
		t.Errorf("--allow-partial: %v\n%s", err, out)
	}
}

// TestStatsClearTimeoutIsQueuedNotFailed — D-261: HA's `timeout` answer means
// the job is still queued; the run reads the metadata back until it is gone
// and reports the statistic cleared.
func TestStatsClearTimeoutIsQueuedNotFailed(t *testing.T) {
	r := newStatsRig(t, true).gone("sensor.old_a")
	r.clearMode, r.lateBy = "timeout", 100*time.Millisecond
	out, err := r.run("clear", "sensor.old_a", "--confirm")
	if err != nil || !strings.Contains(out, "cleared sensor.old_a") {
		t.Errorf("timeout then gone: %v\n%s", err, out)
	}
}

// TestStatsClearStopsAfterAnUnconfirmedChunk — D-261: a chunk still in the
// metadata after the read-back bound is reported queued, and no later chunk
// is sent while it may still be in HA's queue; the run exits non-zero.
func TestStatsClearStopsAfterAnUnconfirmedChunk(t *testing.T) {
	r := newStatsRig(t, true)
	for i := range statsClearChunk + 7 {
		r.gone(fmt.Sprintf("sensor.old_%03d", i))
	}
	r.clearMode = "stuck"
	out, err := r.run("clear", "--orphaned", "--confirm", "--json")
	if err == nil || !strings.Contains(err.Error(), "not confirmed cleared") {
		t.Errorf("stuck chunk: err = %v\n%s", err, out)
	}
	if got := r.cleared(); len(got) != 1 || len(got[0]) != statsClearChunk {
		t.Fatalf("clear requests %d (first %d ids), want exactly one chunk of %d", len(got), len(got[0]), statsClearChunk)
	}
	res := decodeObject(t, out)
	details, _ := res["details"].(map[string]any)
	if details == nil {
		details = res
	}
	queued, _ := details["queued"].([]any)
	notSent, _ := details["not_sent"].([]any)
	if len(queued) != statsClearChunk || len(notSent) != 7 {
		t.Errorf("queued %d, not_sent %d; want %d and 7\n%s", len(queued), len(notSent), statsClearChunk, out)
	}
}

// TestStatsClearErrorStopsTheRun — D-272: an error answer other than the
// timeout fails that chunk and ends the run (the next chunk would meet the
// same refusal); the rest is not sent, and the exit is non-zero.
func TestStatsClearErrorStopsTheRun(t *testing.T) {
	r := newStatsRig(t, true)
	for i := range statsClearChunk + 7 {
		r.gone(fmt.Sprintf("sensor.old_%03d", i))
	}
	r.clearMode = "error"
	out, err := r.run("clear", "--orphaned", "--confirm")
	if err == nil || !strings.Contains(out, "failed sensor.old_000") || !strings.Contains(out, "database is locked") {
		t.Errorf("error answer: %v\n%s", err, out)
	}
	if got := r.cleared(); len(got) != 1 {
		t.Errorf("sent %d clear requests after an error answer, want 1", len(got))
	}
	if !strings.Contains(out, "summary: cleared 0 · queued (unconfirmed) 0 · failed 50 · not sent 7 · kept 0") ||
		!strings.Contains(out, "stopped: HA answered chunk 1 of 2 with an error") {
		t.Errorf("result lacks the summary or the stop reason:\n%s", out)
	}
}

// TestStatsWaitGonePollsUntilGoneOnAFakeClock — D-272: the wait polls until
// the chunk is gone, at intervals doubling to statsClearPollMax, printing a
// progress line about every 10 s, well past D-261's old 60 s.
func TestStatsWaitGonePollsUntilGoneOnAFakeClock(t *testing.T) {
	clk := useFakeStatsClock(t, 0)
	begin := clk.Now()
	old := flagStatsClearWait
	flagStatsClearWait = statsClearWaitDefault
	t.Cleanup(func() { flagStatsClearWait = old })
	ws := &fakeStatsClearWS{clk: clk, goneAfter: begin.Add(3 * time.Minute), meta: []string{"sensor.a", "sensor.b"}}
	var progress strings.Builder
	left, err := statsWaitGone(context.Background(), ws, []string{"sensor.a", "sensor.b"}, statsWaitProgress{w: &progress, chunk: 2, chunks: 4})
	if left != nil || err != nil {
		t.Fatalf("left %v, err %v; want gone after 3 minutes", left, err)
	}
	if e := clk.elapsed(begin); e < 3*time.Minute || e > 3*time.Minute+statsClearPollMax {
		t.Errorf("waited %s, want about 3m", e)
	}
	for i, d := range clk.sleeps {
		if d > statsClearPollMax || (i > 0 && d < clk.sleeps[i-1]) {
			t.Errorf("sleep %d is %s after %s: want doubling up to %s", i, d, clk.sleeps[max(i-1, 0)], statsClearPollMax)
		}
	}
	if clk.sleeps[0] != statsClearPoll {
		t.Errorf("first interval %s, want %s", clk.sleeps[0], statsClearPoll)
	}
	lines := strings.Split(strings.TrimSpace(progress.String()), "\n")
	if len(lines) < 15 || len(lines) > 19 || !strings.HasPrefix(lines[0], "stats clear: chunk 2 of 4: 2 of 2 still in HA's statistics after 1") ||
		!strings.Contains(lines[0], "(waiting up to 10m)") {
		t.Errorf("%d progress lines, first %q; want one about every 10 s", len(lines), lines[0])
	}
}

// TestStatsClearReadBackFailuresEndTheWait — D-272: a read-back that fails
// three times in a row ends the wait and the run; the chunk is queued, the
// rest not sent, and the reason names the failure.
func TestStatsClearReadBackFailuresEndTheWait(t *testing.T) {
	clk := useFakeStatsClock(t, 0)
	ws := &fakeStatsClearWS{clk: clk, readErr: errors.New("connection reset")}
	ids := make([]string, 0, 60)
	for i := range 60 {
		ids = append(ids, fmt.Sprintf("sensor.x%02d", i))
	}
	out := statsClearChunks(context.Background(), ws, ids, nil)
	if ws.reads != statsClearReadFailures || ws.clears != 1 {
		t.Errorf("%d reads, %d clears; want %d reads and one clear", ws.reads, ws.clears, statsClearReadFailures)
	}
	if len(out.queued) != statsClearChunk || len(out.notSent) != 10 || len(out.cleared) != 0 ||
		!strings.Contains(out.stopped, "failed 3 times in a row: connection reset") {
		t.Errorf("outcome = queued %d, not sent %d, cleared %d, stopped %q", len(out.queued), len(out.notSent), len(out.cleared), out.stopped)
	}
}

// fakeStatsClearWS holds metadata that is gone once the clock passes
// goneAfter (never, when zero), or fails every read with readErr.
type fakeStatsClearWS struct {
	clk       *fakeStatsClock
	goneAfter time.Time
	readErr   error
	meta      []string
	reads     int
	clears    int
}

func (f *fakeStatsClearWS) ClearStatistics(context.Context, []string) error {
	f.clears++
	return nil
}

func (f *fakeStatsClearWS) StatisticsMetadata(_ context.Context, ids []string) ([]haapi.StatisticMetadata, error) {
	f.reads++
	if f.readErr != nil {
		return nil, f.readErr
	}
	if !f.goneAfter.IsZero() && !f.clk.Now().Before(f.goneAfter) {
		return nil, nil
	}
	var out []haapi.StatisticMetadata
	for _, id := range ids {
		if slices.Contains(f.meta, id) {
			out = append(out, haapi.StatisticMetadata{StatisticID: id})
		}
	}
	return out, nil
}

// TestStatsClearWaitExpiryStopsAndCounts — #222's acceptance test: a chunk
// still there after --wait stops the run; the remaining chunks are not sent,
// and the counts, the summary and the resume line say exactly that.
func TestStatsClearWaitExpiryStopsAndCounts(t *testing.T) {
	r := newStatsRig(t, true)
	for i := range 3*statsClearChunk + 20 {
		r.gone(fmt.Sprintf("sensor.old_%03d", i))
	}
	r.gone("sensor.grid_import")
	r.energy = gridEnergyPrefs()
	r.clearMode = "stuck"
	out, err := r.run("clear", "--orphaned", "--pattern", "sensor.*", "--wait", "2m", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "go on with: hactl stats clear --orphaned --pattern 'sensor.*' --wait 2m --confirm") {
		t.Errorf("err = %v, want the resume command in it", err)
	}
	if got := r.cleared(); len(got) != 1 {
		t.Errorf("sent %d chunks, want 1: the first was not confirmed within --wait", len(got))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 ||
		lines[len(lines)-2] != "summary: cleared 0 · queued (unconfirmed) 50 · failed 0 · not sent 120 · kept 1" ||
		lines[len(lines)-1] != "resume: hactl stats clear --orphaned --pattern 'sensor.*' --wait 2m --confirm" {
		t.Errorf("want the summary then the resume line last:\n%s", out)
	}
	if !strings.Contains(out, "stopped: chunk 1 of 4 was still in HA's statistics after --wait 2m; no further chunk was sent") {
		t.Errorf("result lacks the stop reason:\n%s", out)
	}

	out, _ = r.run("clear", "--orphaned", "--pattern", "sensor.*", "--wait", "2m", "--confirm", "--json")
	res := statsDetails(t, out)
	counts, _ := res["counts"].(map[string]any)
	want := map[string]any{"cleared": 0.0, "queued": 50.0, "failed": 0.0, "not_sent": 120.0, "kept": 1.0}
	for k, v := range want {
		if counts[k] != v {
			t.Errorf("counts[%s] = %v, want %v (counts %v)", k, counts[k], v, counts)
		}
	}
	if res["resume"] != "hactl stats clear --orphaned --pattern 'sensor.*' --wait 2m --confirm" {
		t.Errorf("resume = %v", res["resume"])
	}
}

// TestStatsClearResumeNamesWhatIsLeft — D-273: named ids resume with the ids
// not sent or failed, never a queued one; a run with nothing left has no
// resume line, and its summary is still the last line.
func TestStatsClearResumeNamesWhatIsLeft(t *testing.T) {
	out := statsClearOutcome{failed: map[string]string{"sensor.f": "x"}, queued: []string{"sensor.q"}, notSent: []string{"sensor.n1", "sensor.n2"}}
	if got := statsClearResume(out, false); got != "hactl stats clear sensor.n1 sensor.n2 sensor.f --confirm" {
		t.Errorf("named resume = %q", got)
	}
	if got := statsClearResume(statsClearOutcome{queued: []string{"sensor.q"}}, false); got != "" {
		t.Errorf("named, only queued: resume = %q, want none (a queued id may be gone; check it with stats ls)", got)
	}
	if got := statsClearResume(statsClearOutcome{queued: []string{"sensor.q"}}, true); got != "hactl stats clear --orphaned --confirm" {
		t.Errorf("bulk resume = %q", got)
	}

	r := newStatsRig(t, true).gone("sensor.old_a").gone("sensor.old_b")
	text, err := r.run("clear", "--orphaned", "--confirm")
	if err != nil {
		t.Fatalf("clear: %v\n%s", err, text)
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if lines[len(lines)-1] != "summary: cleared 2 · queued (unconfirmed) 0 · failed 0 · not sent 0 · kept 0" || strings.Contains(text, "resume:") {
		t.Errorf("a complete run: want the summary last and no resume line:\n%s", text)
	}
}

// TestStatsClearSummarySurvivesTheTokenCap — D-273: a run of hundreds of
// statistics is cut by the default 500-token cap, and its closing lines (the
// preview's count and chunking, the result's summary) still follow the cut.
func TestStatsClearSummarySurvivesTheTokenCap(t *testing.T) {
	r := newStatsRig(t, true)
	for i := range 3*statsClearChunk + 1 {
		r.gone(fmt.Sprintf("sensor.old_%03d", i))
	}
	run := func(args ...string) string {
		var buf strings.Builder
		_ = RunWithOutput(append([]string{"hactl", "stats", "clear", "--orphaned", "--dir", r.ts.dir, "--timeout", "3s"}, args...), &buf)
		return buf.String()
	}
	out := run()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !strings.Contains(out, "output capped at 500 tok") ||
		!strings.HasPrefix(lines[len(lines)-1], "clearing 151 · keeping 0 · chunks: 4 (at most 50 statistics each)") {
		t.Errorf("capped preview: want the count and chunking after the cut:\n%s", out)
	}
	out = run("--confirm")
	lines = strings.Split(strings.TrimSpace(out), "\n")
	if !strings.Contains(out, "output capped at 500 tok") ||
		lines[len(lines)-1] != "summary: cleared 151 · queued (unconfirmed) 0 · failed 0 · not sent 0 · kept 0" {
		t.Errorf("capped result: want the summary after the cut:\n%s", out)
	}
}

// TestStatsClearPreviewStatesTheChunking — D-273: the dry run says how the
// confirmed run will send what it clears.
func TestStatsClearPreviewStatesTheChunking(t *testing.T) {
	r := newStatsRig(t, true)
	for i := range 3*statsClearChunk + 1 {
		r.gone(fmt.Sprintf("sensor.old_%03d", i))
	}
	out, err := r.run("clear", "--orphaned")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	if !strings.Contains(out, "4 (at most 50 statistics each), sent one at a time; each confirmed gone (up to --wait 10m) before the next") {
		t.Errorf("preview lacks the chunking:\n%s", out)
	}
	out, _ = r.run("clear", "--orphaned", "--wait", "30m", "--json")
	if plan := statsDetails(t, out); !strings.HasPrefix(fmt.Sprint(plan["chunks"]), "4 (at most 50") || !strings.Contains(fmt.Sprint(plan["chunks"]), "--wait 30m") {
		t.Errorf("JSON plan chunks = %v", plan["chunks"])
	}
	if _, err := r.run("clear", "--orphaned", "--wait", "0s"); err == nil || !strings.Contains(err.Error(), "must be positive") {
		t.Errorf("--wait 0s: err = %v, want refused", err)
	}
	r.assertNothingCleared("previews")
}

// TestStatsClearReadsAgainBeforeItClears — D-249's rule: a statistic whose
// entity came back between the check and the clear is kept, not cleared.
func TestStatsClearReadsAgainBeforeItClears(t *testing.T) {
	r := newStatsRig(t, true).gone("sensor.old_a").gone("sensor.back_again")
	r.onStates = func(n int, r *statsRig) {
		if n == 2 {
			r.states = append(r.states, liveState("sensor.back_again", "1"))
		}
	}
	out, err := r.run("clear", "--orphaned", "--confirm")
	if err != nil {
		t.Fatalf("--confirm: %v\n%s", err, out)
	}
	if !strings.Contains(out, "kept sensor.back_again: changed since the check") || !strings.Contains(out, "cleared sensor.old_a") {
		t.Errorf("re-read: %s", out)
	}
	if got := r.cleared(); len(got) != 1 || !slices.Equal(got[0], []string{"sensor.old_a"}) {
		t.Errorf("clear requests %v", got)
	}
}

// TestStatsClearRefusedByItsPlan — D-262: the plan is `delete
// entity:<id>/stats` per statistic, asked for named ids before the command's
// own refusals; an external statistic has no address and is refused under
// every profile (D-257), while without a profile it can be cleared by name.
func TestStatsClearRefusedByItsPlan(t *testing.T) {
	r := newStatsRig(t, true).gone("sensor.old_meter").stat("tibber:price", "tibber")
	writePolicyFile(t, r.ts.dir, agentPolicy("    deny:\n      \"entity:sensor.old_*/stats\": [delete]\n"))
	const want = `delete entity:sensor.old_meter/stats — deny "entity:sensor.old_*/stats" [delete] (line 6)`
	out, err := r.run("clear", "sensor.old_meter")
	assertRefused(t, "preview", out, err, want)
	out, err = r.run("clear", "sensor.old_meter", "--confirm")
	assertRefused(t, "--confirm", out, err, want)
	// Asked before the command's own verdicts: an id with no statistic is
	// refused by the policy, not reported missing.
	out, err = r.run("clear", "sensor.old_nothing")
	assertRefused(t, "missing id", out, err, `delete entity:sensor.old_nothing/stats`)
	out, err = r.run("clear", "--orphaned", "--confirm", "--allow-partial")
	assertRefused(t, "--orphaned", out, err, want)
	r.assertNothingCleared("policy")

	writePolicyFile(t, r.ts.dir, policyAllowEverything)
	out, err = r.run("clear", "sensor.old_meter")
	if err != nil || !strings.Contains(out, "1 checked, allowed (profile agent)") {
		t.Errorf("allowed preview: %v\n%s", err, out)
	}
	out, err = r.run("clear", "tibber:price", "--confirm")
	assertRefused(t, "external under a profile", out, err, "delete statistic:tibber:price — fail-closed: no address")
	r.assertNothingCleared("external under a profile")

	if rmErr := os.Remove(filepath.Join(r.ts.dir, policy.FileName)); rmErr != nil {
		t.Fatal(rmErr)
	}
	if out, err = r.run("clear", "tibber:price", "--confirm"); err != nil || !strings.Contains(out, "cleared tibber:price") {
		t.Errorf("external without a profile: %v\n%s", err, out)
	}
}

// TestStatsClearPlanIsWhatTheRequestLayerMaps — the plan and the request
// layer read one clear the same way: the same checks, and a refusal exactly
// when the other refuses (an external statistic).
func TestStatsClearPlanIsWhatTheRequestLayerMaps(t *testing.T) {
	for _, ids := range [][]string{{"sensor.a"}, {"sensor.a", "sensor.b"}, {"sensor.a", "tibber:price"}, {"x:y"}} {
		plan := statsClearPlan(ids)
		raw := make([]any, len(ids))
		for i, id := range ids {
			raw[i] = id
		}
		res := reqmap.Classify(request.Request{Transport: request.WS, Type: "recorder/clear_statistics",
			Params: map[string]any{"statistic_ids": raw}}, &reqmap.Facts{})
		var got []string
		for _, c := range plan.checks {
			got = append(got, c.String())
		}
		switch {
		case res.Refused():
			if len(plan.failClosed) == 0 {
				t.Errorf("%v: the request layer refuses (%s), the plan allows %v", ids, res.Rule, got)
			}
		case len(plan.failClosed) > 0:
			t.Errorf("%v: the plan refuses %v, the request layer maps %v", ids, plan.failClosed, res.Strings())
		case !slices.Equal(got, res.Strings()):
			t.Errorf("%v: plan %v, request layer %v", ids, got, res.Strings())
		}
	}
}

// TestWalkEnergyStringsFindsEveryKey — the energy half of the search matches
// a statistic under any key, nested or in a list, with a stable path.
func TestWalkEnergyStringsFindsEveryKey(t *testing.T) {
	doc := map[string]any{
		"energy_sources": []any{
			map[string]any{"type": "battery", "stat_energy_from": "sensor.b_out", "stat_energy_to": "sensor.b_in"},
			map[string]any{"type": "grid", "flow_from": []any{map[string]any{"stat_energy_from": "sensor.g"}}},
		},
		"device_consumption": []any{map[string]any{"stat_consumption": "sensor.d", "included_in_stat": "sensor.g"}},
		"some_future_key":    "sensor.f",
	}
	var got []string
	walkEnergyStrings(doc, "", func(path, value string) {
		if strings.HasPrefix(value, "sensor.") {
			got = append(got, path+"="+value)
		}
	})
	want := []string{
		"device_consumption[0].included_in_stat=sensor.g",
		"device_consumption[0].stat_consumption=sensor.d",
		"energy_sources[0].stat_energy_from=sensor.b_out",
		"energy_sources[0].stat_energy_to=sensor.b_in",
		"energy_sources[1].flow_from[0].stat_energy_from=sensor.g",
		"some_future_key=sensor.f",
	}
	if !slices.Equal(got, want) {
		t.Errorf("walk\n got %v\nwant %v", got, want)
	}
}

// TestStatsClearSelectionRefusesWhatItCannotSelect — what the caller
// supplies is judged before any plan is shown (D-259).
func TestStatsClearSelectionRefusesWhatItCannotSelect(t *testing.T) {
	r := newStatsRig(t, true).gone("sensor.old_a")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "name the statistics to clear"},
		{[]string{"sensor.old_a", "--orphaned"}, "not both"},
		{[]string{"--pattern", "sensor.*"}, "add --orphaned"},
		{[]string{"sensor.old_a", "--max", "-1"}, "--max -1"},
		{[]string{"--orphaned", "--pattern", "light.*"}, "nothing to clear"},
	} {
		out, err := r.run(append([]string{"clear"}, tc.args...)...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q\n%s", tc.args, err, tc.want, out)
		}
		if strings.Contains(out, "dry-run:") {
			t.Errorf("%v: printed a plan:\n%s", tc.args, out)
		}
	}
	r.assertNothingCleared("selection")
}

// TestOrphanedMeansWhatStatsLsLists — the flagcontract for --orphaned: the
// statistics `stats clear --orphaned` would clear are exactly the ones
// `stats ls --orphaned` lists as orphaned, and every one it lists the clear
// decides about.
func TestOrphanedMeansWhatStatsLsLists(t *testing.T) {
	r := newStatsRig(t, true).
		gone("sensor.old_a").gone("sensor.old_b").gone("sensor.grid_import").
		gone("sensor.disabled_one").registered("sensor.disabled_one", "user").
		stat("sensor.power", "recorder", "units_changed").stat("tibber:price", "tibber")
	r.energy = gridEnergyPrefs()

	out, err := r.run("ls", "--orphaned", "--json")
	if err != nil {
		t.Fatalf("ls: %v\n%s", err, out)
	}
	var rows []map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &rows); jsonErr != nil {
		t.Fatalf("ls --json: %v\n%s", jsonErr, out)
	}
	listed := make([]string, 0, len(rows))
	var orphaned []string
	for _, row := range rows {
		id, _ := row["statistic_id"].(string)
		listed = append(listed, id)
		if row["status"] == "orphaned" {
			orphaned = append(orphaned, id)
		}
	}

	out, err = r.run("clear", "--orphaned", "--json")
	if err != nil {
		t.Fatalf("clear preview: %v\n%s", err, out)
	}
	details := statsDetails(t, out)
	var clears []string
	for _, id := range listed {
		verdict, decided := details[id].(string)
		if !decided {
			t.Errorf("ls --orphaned lists %s, the clear does not decide about it\n%s", id, out)
		}
		if verdict == "clear" {
			clears = append(clears, id)
		}
	}
	if !equalSets(clears, orphaned) || len(orphaned) != 2 {
		t.Errorf("clear --orphaned clears %v, ls --orphaned lists %v as orphaned", clears, orphaned)
	}
}

// statsDetails is the details object of a --json preview or result.
func statsDetails(t *testing.T, out string) map[string]any {
	t.Helper()
	res := decodeObject(t, out)
	if d, ok := res["details"].(map[string]any); ok {
		return d
	}
	return res
}

// TestMaxRefusesARunLargerThanItInsteadOfCuttingIt — the flagcontract for
// --max: in every command that offers it, a run that would act on more than N
// is refused whole, nothing written; a bound it fits runs.
func TestMaxRefusesARunLargerThanItInsteadOfCuttingIt(t *testing.T) {
	var offering []string
	walkCommandTree(rootCmd, func(c *cobra.Command) {
		if c.Flags().Lookup("max") != nil {
			offering = append(offering, c.CommandPath())
		}
	})
	slices.Sort(offering)
	if want := []string{"hactl ent delete", "hactl stats clear"}; !slices.Equal(offering, want) {
		t.Fatalf("--max is offered by %v, want %v — a new command offering it proves its meaning here", offering, want)
	}
	t.Run("stats clear", func(t *testing.T) {
		r := newStatsRig(t, true).gone("sensor.old_a").gone("sensor.old_b")
		if out, err := r.run("clear", "--orphaned", "--max", "1", "--confirm"); err == nil ||
			!strings.Contains(err.Error(), "more than --max 1") {
			t.Errorf("--max 1: %v\n%s", err, out)
		}
		r.assertNothingCleared("--max 1")
		if out, err := r.run("clear", "--orphaned", "--max", "2", "--confirm"); err != nil {
			t.Errorf("--max 2: %v\n%s", err, out)
		}
	})
	t.Run("ent delete", func(t *testing.T) {
		r := newEntDeleteRig(t, true).ghost("automation.a", "automation", "").ghost("automation.b", "automation", "")
		if out, err := r.run("--restored", "--domain", "automation", "--max", "1", "--confirm"); err == nil ||
			!strings.Contains(err.Error(), "more than --max 1") {
			t.Errorf("--max 1: %v\n%s", err, out)
		}
		r.assertNothingRemoved("--max 1")
		if out, err := r.run("--restored", "--domain", "automation", "--max", "2", "--confirm"); err != nil {
			t.Errorf("--max 2: %v\n%s", err, out)
		}
	})
}

// TestStatsClearJSONPlanAndResult — both halves under --json are one object
// each: the plan with every decided statistic, the result with the cleared,
// queued, failed, not_sent and kept members always present.
func TestStatsClearJSONPlanAndResult(t *testing.T) {
	r := newStatsRig(t, true).gone("sensor.old_a").gone("sensor.grid_import")
	r.energy = gridEnergyPrefs()
	out, err := r.run("clear", "--orphaned", "--json")
	if err != nil {
		t.Fatalf("plan: %v\n%s", err, out)
	}
	plan := statsDetails(t, out)
	if plan["sensor.old_a"] != "clear" || !strings.HasPrefix(fmt.Sprint(plan["sensor.grid_import"]), "keep: referenced") {
		t.Errorf("plan details: %v", plan)
	}
	out, err = r.run("clear", "--orphaned", "--json", "--confirm")
	if err != nil {
		t.Fatalf("result: %v\n%s", err, out)
	}
	res := statsDetails(t, out)
	for _, key := range []string{"cleared", "queued", "failed", "not_sent", "kept", "counts", "undo"} {
		if _, ok := res[key]; !ok {
			t.Errorf("result lacks %q: %v", key, res)
		}
	}
	if cleared, _ := res["cleared"].([]any); len(cleared) != 1 || cleared[0] != "sensor.old_a" {
		t.Errorf("cleared = %v", res["cleared"])
	}
}
