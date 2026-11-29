package cmd

import (
	"encoding/json"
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

	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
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
}

func newStatsRig(t *testing.T, withCompanion bool) *statsRig {
	t.Helper()
	r := &statsRig{t: t, meta: map[string]map[string]any{}, issues: map[string][]map[string]any{},
		energy: wsErrorResponse{Code: "not_found", Message: "No prefs"}, grep: map[string]string{}}
	ws := map[string]any{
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
	oldBack, oldPoll := statsClearReadback, statsClearPoll
	statsClearReadback, statsClearPoll = 400*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { statsClearReadback, statsClearPoll = oldBack, oldPoll })
	return r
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

// stat adds a statistic; issues are HA's validation issue types for it.
func (r *statsRig) stat(id, source string, issues ...string) *statsRig {
	unit := "kWh"
	r.meta[id] = map[string]any{"statistic_id": id, "source": source, "name": nil,
		"display_unit_of_measurement": unit, "has_mean": false, "has_sum": true}
	for _, typ := range issues {
		r.issues[id] = append(r.issues[id], map[string]any{"type": typ, "data": map[string]any{"statistic_id": id}})
	}
	return r
}

// gone adds a statistic of a deleted sensor: no_state, nothing owns it.
func (r *statsRig) gone(id string) *statsRig { return r.stat(id, "recorder", statsNoState) }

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

// TestStatsClearErrorFailsTheChunkOnly — an error answer other than the
// timeout fails that chunk; the result says so and the exit is non-zero.
func TestStatsClearErrorFailsTheChunkOnly(t *testing.T) {
	r := newStatsRig(t, true).gone("sensor.old_a")
	r.clearMode = "error"
	out, err := r.run("clear", "sensor.old_a", "--confirm")
	if err == nil || !strings.Contains(out, "failed sensor.old_a") || !strings.Contains(out, "database is locked") {
		t.Errorf("error answer: %v\n%s", err, out)
	}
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
		res := reqmap.Classify(reqmap.Request{Transport: reqmap.WS, Type: "recorder/clear_statistics",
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
	for _, key := range []string{"cleared", "queued", "failed", "not_sent", "kept", "undo"} {
		if _, ok := res[key]; !ok {
			t.Errorf("result lacks %q: %v", key, res)
		}
	}
	if cleared, _ := res["cleared"].([]any); len(cleared) != 1 || cleared[0] != "sensor.old_a" {
		t.Errorf("cleared = %v", res["cleared"])
	}
}
