package cmd

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// ---------------------------------------------------------------------------
// #254 / D-346 at the unit tier: `stats clear` keeps energy and cost
// statistics, `--include-energy` clears only the empty or trivial ones, and
// nothing hactl says names that flag as the way past the rule.
//
// The rig's metadata and month rows are in the shapes the oracles pin
// (internal/integration/stats_energy_oracle_test.go).
// ---------------------------------------------------------------------------

const ownersDecision = "deleting it is the owner's decision"

// squeeze collapses runs of spaces, so a check does not depend on how a
// preview aligns its columns.
func squeeze(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return strings.Join(lines, "\n")
}

// TestStatsProtectionCriterion — D-346's criterion, decided from the metadata
// alone: has_sum, an energy or volume unit class (or, without one, an energy
// or volume unit), or a currency unit, also as a price's numerator.
func TestStatsProtectionCriterion(t *testing.T) {
	for _, tc := range []struct {
		unit  *string
		class *string
		sum   bool
		want  []string
	}{
		{new("kWh"), new("energy"), true, []string{"has_sum", "unit kWh (energy)"}},
		{new("°C"), new("temperature"), false, nil},
		{new("W"), new("power"), false, nil},
		{new("kW"), new("power"), false, nil},
		{nil, new("unitless"), false, nil},
		{new("mm"), new("distance"), true, []string{"has_sum"}},
		{new("m³"), new("volume"), false, []string{"unit m³ (volume)"}},
		{new("GJ"), new("energy"), false, []string{"unit GJ (energy)"}},
		{new("kWh"), nil, false, []string{"unit kWh (energy)"}}, // an older HA without unit_class
		{new("L"), nil, false, []string{"unit L (volume)"}},
		{new("EUR"), nil, true, []string{"has_sum", "unit EUR (currency)"}},
		{new("€"), nil, false, []string{"unit € (currency)"}},
		{new("CHF"), nil, false, []string{"unit CHF (currency)"}},
		{new("EUR/kWh"), nil, false, []string{"unit EUR/kWh (currency)"}},
		{new("ct/kWh"), nil, false, []string{"unit ct/kWh (currency)"}},
		{new("$"), nil, false, []string{"unit $ (currency)"}},
	} {
		m := haapi.StatisticMetadata{StatisticID: "sensor.x", StatisticsUnit: tc.unit, DisplayUnit: tc.unit,
			UnitClass: tc.class, HasSum: tc.sum, HasMean: !tc.sum}
		if got := statsProtection(m); !slices.Equal(got, tc.want) {
			unit := "<nil>"
			if tc.unit != nil {
				unit = *tc.unit
			}
			t.Errorf("unit %s sum %v: protection %q, want %q", unit, tc.sum, got, tc.want)
		}
	}
}

// TestStatsClearKeepsEnergyByDefault — D-346: a named energy statistic refuses
// the whole run, with its summary; --orphaned keeps it and clears the rest;
// --force-refs and --allow-partial do not reach it.
func TestStatsClearKeepsEnergyByDefault(t *testing.T) {
	r := newStatsRig(t, true).
		gone("sensor.old_temp").
		goneEnergy("sensor.old_meter", 43.0, 124.0, 122.0).
		goneEnergy("sensor.old_empty")

	meterReason := "sensor.old_meter: energy — has_sum, unit kWh (energy); 3 month(s) with rows, 2026-09 … 2026-11, " +
		"change 289 kWh; " + ownersDecision
	for _, extra := range [][]string{nil, {"--confirm"}, {"--force-refs", "--allow-partial", "--confirm"}} {
		args := append([]string{"clear", "sensor.old_temp", "sensor.old_meter", "sensor.old_empty"}, extra...)
		out, err := r.run(args...)
		if err == nil || !strings.Contains(err.Error(), "nothing was cleared") || !strings.Contains(err.Error(), meterReason) ||
			!strings.Contains(err.Error(), "sensor.old_empty: energy — has_sum, unit kWh (energy); no rows; "+ownersDecision) {
			t.Errorf("%v: err = %v, want the energy refusal of both\n%s", args, err, out)
		}
	}
	r.assertNothingCleared("named energy statistics")

	out, err := r.run("clear", "--orphaned")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	for _, want := range []string{"sensor.old_temp: clear", "keep: energy — has_sum, unit kWh (energy); 3 month(s) with rows",
		"keep: energy — has_sum, unit kWh (energy); no rows; " + ownersDecision, "clearing: 1", "keeping: 2"} {
		if !strings.Contains(squeeze(out), want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}

	out, err = r.run("clear", "--orphaned", "--json")
	if err != nil {
		t.Fatalf("preview --json: %v\n%s", err, out)
	}
	details, _ := decodeObject(t, out)["details"].(map[string]any)
	energy, _ := details["energy"].(map[string]any)
	meter, _ := energy["sensor.old_meter"].(map[string]any)
	if meter == nil || meter["months"] != float64(3) || meter["first_month"] != "2026-09" || meter["last_month"] != "2026-11" ||
		meter["change"] != float64(289) || meter["trivial"] != false || meter["unit"] != "kWh" {
		t.Errorf("energy summary of sensor.old_meter = %v", meter)
	}
	if empty, _ := energy["sensor.old_empty"].(map[string]any); empty == nil || empty["months"] != float64(0) || empty["trivial"] != true {
		t.Errorf("energy summary of sensor.old_empty = %v, want months 0, trivial true", empty)
	}
	if _, listed := energy["sensor.old_temp"]; listed {
		t.Errorf("a °C statistic has an energy summary: %v", energy)
	}

	out, err = r.run("clear", "--orphaned", "--force-refs", "--allow-partial", "--confirm")
	if err != nil {
		t.Fatalf("--confirm: %v\n%s", err, out)
	}
	if got := r.cleared(); len(got) != 1 || !slices.Equal(got[0], []string{"sensor.old_temp"}) {
		t.Errorf("clear requests %v, want the °C statistic alone", got)
	}
	for _, want := range []string{"cleared sensor.old_temp", "kept sensor.old_meter: energy — ", "kept sensor.old_empty: energy — ",
		"summary: cleared 1 · queued (unconfirmed) 0 · failed 0 · not sent 0 · kept 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
}

// TestStatsClearIncludeEnergyClearsOnlyTrivial — D-346: with --include-energy
// a protected statistic is cleared only with no rows or a change of exactly 0
// in every month; one with a change, a null change in a sum's month, a mean
// with rows, or rows that could not be read is kept, named or bulk. The
// confirmed run reads the summaries again and keeps one that moved since.
func TestStatsClearIncludeEnergyClearsOnlyTrivial(t *testing.T) {
	build := func() *statsRig {
		r := newStatsRig(t, true).
			goneEnergy("sensor.e_meter", 43.0, 124.0).
			goneEnergy("sensor.e_flat", 0.0, 0.0, 0.0).
			goneEnergy("sensor.e_empty").
			goneEnergy("sensor.e_nullmonth", nil, 0.0).
			statAs("sensor.e_kwh_mean", "recorder", "kWh", false, "energy", statsNoState).
			statAs("sensor.e_price_mean", "recorder", "EUR/kWh", false, "", statsNoState)
		r.monthRows("sensor.e_kwh_mean", nil, nil)
		return r
	}
	notTrivial := "not empty or trivial, so it is kept even with --include-energy; " + ownersDecision
	trivial := []string{"sensor.e_empty", "sensor.e_flat", "sensor.e_price_mean"}
	kept := []string{"sensor.e_kwh_mean", "sensor.e_meter", "sensor.e_nullmonth"}

	r := build()
	out, err := r.run("clear", "--orphaned", "--include-energy")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	for _, id := range trivial {
		if !strings.Contains(out, id+":") || !strings.Contains(out, "clear: energy, trivial — ") {
			t.Errorf("preview does not clear %s as trivial:\n%s", id, out)
		}
	}
	for _, want := range []string{"sensor.e_flat:", "3 month(s) with rows, 2026-09 … 2026-11, change 0 kWh",
		"keep: energy — has_sum, unit kWh (energy); 2 month(s) with rows, 2026-09 … 2026-10, change 167 kWh; " + notTrivial,
		"keep: energy — unit kWh (energy); 2 month(s) with rows, 2026-09 … 2026-10, no sum; " + notTrivial,
		"clearing: 3", "keeping: 3"} {
		if !strings.Contains(squeeze(out), want) {
			t.Errorf("preview lacks %q:\n%s", want, out)
		}
	}
	r.assertNothingCleared("preview")

	out, err = r.run("clear", "--orphaned", "--include-energy", "--confirm")
	if err != nil {
		t.Fatalf("--confirm: %v\n%s", err, out)
	}
	if got := r.cleared(); len(got) != 1 || !slices.Equal(got[0], trivial) {
		t.Errorf("clear requests %v, want one request for %v", got, trivial)
	}
	for _, id := range kept {
		if !strings.Contains(out, "kept "+id+": energy — ") {
			t.Errorf("result does not keep %s:\n%s", id, out)
		}
	}

	// Named: one non-trivial protected id refuses the run even with the flag;
	// a trivial one alone is cleared.
	r = build()
	out, err = r.run("clear", "sensor.e_flat", "sensor.e_meter", "--include-energy", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "sensor.e_meter: energy — ") || !strings.Contains(err.Error(), notTrivial) {
		t.Errorf("named non-trivial with --include-energy: err = %v\n%s", err, out)
	}
	r.assertNothingCleared("named non-trivial")
	if out, err = r.run("clear", "sensor.e_flat", "--include-energy", "--confirm"); err != nil || !strings.Contains(out, "cleared sensor.e_flat") {
		t.Errorf("named trivial with --include-energy: %v\n%s", err, out)
	}

	// Rows that could not be read are not trivial.
	r = build()
	r.monthErr = true
	out, err = r.run("clear", "--orphaned", "--include-energy", "--confirm")
	if err != nil || !strings.Contains(out, "kept sensor.e_flat: energy — has_sum, unit kWh (energy); its rows could not be read") {
		t.Errorf("unread rows: %v\n%s", err, out)
	}
	r.assertNothingCleared("unread rows")

	// The confirmed run reads the summaries again right before the clear: a
	// series that moved since the plan is kept.
	r = build()
	r.onMonths = func(n int, r *statsRig) {
		if n == 2 {
			r.months["sensor.e_flat"] = []map[string]any{r.months["sensor.e_flat"][0],
				{"start": r.months["sensor.e_flat"][1]["start"], "end": r.months["sensor.e_flat"][1]["end"], "change": 5.0}}
		}
	}
	out, err = r.run("clear", "--orphaned", "--include-energy", "--confirm")
	if err != nil || !strings.Contains(out, "kept sensor.e_flat: changed since the check: energy — ") {
		t.Errorf("moved since the plan: %v\n%s", err, out)
	}
	if got := r.cleared(); len(got) != 1 || slices.Contains(got[0], "sensor.e_flat") {
		t.Errorf("clear requests %v, want sensor.e_flat kept", got)
	}
}

// TestStatsClearEnergyNeverNamesTheFlag — D-346: hactl is used mostly by
// agents, so no refusal, preview, result or listing names --include-energy as
// the way past the rule (as a policy refusal never suggests --confirm).
func TestStatsClearEnergyNeverNamesTheFlag(t *testing.T) {
	r := newStatsRig(t, true).gone("sensor.old_temp").goneEnergy("sensor.old_meter", 12.0)
	for _, args := range [][]string{
		{"ls", "--orphaned"}, {"ls", "--orphaned", "--json"},
		{"clear", "sensor.old_meter"}, {"clear", "sensor.old_meter", "--confirm"}, {"clear", "sensor.old_meter", "--json"},
		{"clear", "--orphaned"}, {"clear", "--orphaned", "--json"},
		{"clear", "--orphaned", "--confirm"}, {"clear", "--orphaned", "--confirm", "--json"},
	} {
		out, err := r.run(args...)
		text := out
		if err != nil {
			text += err.Error()
		}
		if strings.Contains(text, "include-energy") {
			t.Errorf("%v names the flag:\n%s", args, text)
		}
		if strings.Contains(args[0], "clear") && !strings.Contains(text, ownersDecision) {
			t.Errorf("%v does not say whose decision it is:\n%s", args, text)
		}
	}
}

// TestStatsClearEnergySummaryIsBatched — D-346's cost guard: the summary is
// one statistics_during_period request per 50 protected statistics, about
// those alone — never a °C statistic, never a registered entity's — and the
// listing reads no rows at all.
func TestStatsClearEnergySummaryIsBatched(t *testing.T) {
	r := newStatsRig(t, true)
	for i := range 2*statsSummaryChunk + 20 {
		r.goneEnergy(fmt.Sprintf("sensor.e_%03d", i), 1.0)
	}
	for i := range 5 {
		r.gone(fmt.Sprintf("sensor.t_%03d", i))
	}
	r.goneEnergy("sensor.e_owned", 1.0).registered("sensor.e_owned", nil)

	if out, err := r.run("ls", "--orphaned"); err != nil {
		t.Fatalf("stats ls --orphaned: %v\n%s", err, out)
	}
	if got := r.asks(); len(got) != 0 {
		t.Errorf("stats ls --orphaned read rows: %d request(s)", len(got))
	}

	if out, err := r.run("clear", "--orphaned"); err != nil {
		t.Fatalf("preview: %v\n%s", err, out)
	}
	asks := r.asks()
	sizes := make([]int, 0, len(asks))
	for _, ids := range asks {
		sizes = append(sizes, len(ids))
		for _, id := range ids {
			if !strings.HasPrefix(id, "sensor.e_") || id == "sensor.e_owned" {
				t.Errorf("the summary asked about %s, which is not a protected statistic the run decides about", id)
			}
		}
	}
	if !slices.Equal(sizes, []int{statsSummaryChunk, statsSummaryChunk, 20}) {
		t.Errorf("summary requests of %v statistics, want %d, %d and 20", sizes, statsSummaryChunk, statsSummaryChunk)
	}
}

// TestStatsLsOrphanedMarksEnergyKept — D-346: `stats ls --orphaned` marks an
// energy or cost statistic `kept: energy` in text and --json, and a note
// counts them without naming a way past the rule.
func TestStatsLsOrphanedMarksEnergyKept(t *testing.T) {
	r := newStatsRig(t, true).gone("sensor.old_temp").goneEnergy("sensor.old_meter", 12.0).
		statAs("sensor.old_cost", "recorder", "EUR", true, "", statsNoState)
	out, err := r.run("ls", "--orphaned")
	if err != nil {
		t.Fatalf("stats ls --orphaned: %v\n%s", err, out)
	}
	for _, want := range []string{"kept", "energy",
		"2 orphaned statistic(s) are energy or cost statistics (kept: energy): stats clear keeps them; " +
			"deleting one is the owner's decision"} {
		if !strings.Contains(out, want) {
			t.Errorf("listing lacks %q:\n%s", want, out)
		}
	}
	out, err = r.run("ls", "--orphaned", "--json")
	if err != nil {
		t.Fatalf("--json: %v\n%s", err, out)
	}
	var rows []map[string]any
	if jsonErr := json.Unmarshal([]byte(out), &rows); jsonErr != nil {
		t.Fatalf("--json is not one array: %v\n%s", jsonErr, out)
	}
	got := map[string]any{}
	for _, row := range rows {
		got[fmt.Sprint(row["statistic_id"])] = row["kept"]
	}
	want := map[string]any{"sensor.old_temp": nil, "sensor.old_meter": "energy", "sensor.old_cost": "energy"}
	for id, w := range want {
		if v, listed := got[id]; !listed || v != w {
			t.Errorf("--json: %s kept = %v (listed %v), want %v", id, v, listed, w)
		}
	}
}
