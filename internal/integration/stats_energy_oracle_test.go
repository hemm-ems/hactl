//go:build integration

package integration

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Oracles for #254 / D-346: which statistics `stats clear` keeps as energy or
// cost statistics, and the summary it reads to say whether one holds anything.
//
// Leg 1 only — what HA answers over raw WebSocket, hactl nowhere in the path.
// These are the facts statsProtection and statsEnergySummary are built on.
// ---------------------------------------------------------------------------

// energyOracleSeries is one imported statistic: its unit, whether it is a sum
// statistic, and (for a sum) the first sum and whether it stays there.
type energyOracleSeries struct {
	id, unit string
	sum      bool
	first    float64
	flat     bool
}

// importEnergyOracle imports each series with a row every 6 hours over the
// last 70 days — across at least two month boundaries — and waits until HA's
// month rows hold every row.
func importEnergyOracle(t *testing.T, ws *rawWS, series []energyOracleSeries) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Hour)
	ids := make([]string, 0, len(series))
	for _, s := range series {
		ids = append(ids, s.id)
		var rows []map[string]any
		n := 0
		for h := 70 * 24; h >= 1; h -= 6 {
			start := now.Add(-time.Duration(h) * time.Hour).Format(time.RFC3339)
			if s.sum {
				v := s.first + float64(n)
				if s.flat {
					v = s.first
				}
				rows = append(rows, map[string]any{"start": start, "state": 1000 + v, "sum": v})
			} else {
				rows = append(rows, map[string]any{"start": start, "mean": 20.0, "min": 19.0, "max": 21.0})
			}
			n++
		}
		ws.mustSucceed(t, map[string]any{"type": "recorder/import_statistics", "stats": rows, "metadata": map[string]any{
			"statistic_id": s.id, "source": "recorder", "name": nil, "unit_of_measurement": s.unit,
			"has_mean": !s.sum, "has_sum": s.sum,
		}})
	}
	waitStatsMetadata(t, ws, ids, true)
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := statsRaw(t, ws, ids, now.Add(-71*24*time.Hour), now, "hour")
		landed := 0
		for _, id := range ids {
			if len(got[id]) == 70*4 {
				landed++
			}
		}
		if landed == len(ids) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("imported statistics did not land within 30s: %d of %d complete", landed, len(ids))
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// TestOracleStatisticIDsCarryUnitClassAndSum pins what D-346's criterion
// reads: list_statistic_ids names has_sum, the statistics unit as it was
// given (EUR and € both occur), and a unit_class — energy for kWh and GJ,
// volume for m³ and L, null for a currency and for a price, something else
// for a non-energy unit.
func TestOracleStatisticIDsCarryUnitClassAndSum(t *testing.T) {
	inst := getStatsHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	series := []energyOracleSeries{
		{id: "sensor.energy_oracle_kwh", unit: "kWh", sum: true},
		{id: "sensor.energy_oracle_gj", unit: "GJ", sum: true},
		{id: "sensor.energy_oracle_m3", unit: "m³", sum: true},
		{id: "sensor.energy_oracle_l", unit: "L", sum: true},
		{id: "sensor.energy_oracle_eur", unit: "EUR", sum: true},
		{id: "sensor.energy_oracle_eursign", unit: "€", sum: true},
		{id: "sensor.energy_oracle_mm", unit: "mm", sum: true},
		{id: "sensor.energy_oracle_price", unit: "EUR/kWh"},
		{id: "sensor.energy_oracle_temp", unit: "°C"},
		{id: "sensor.energy_oracle_kwhmean", unit: "kWh"},
	}
	importEnergyOracle(t, ws, series)

	env := ws.mustSucceed(t, map[string]any{"type": "recorder/list_statistic_ids"})
	var list []map[string]any
	if err := json.Unmarshal(env.Result, &list); err != nil {
		t.Fatalf("decoding list_statistic_ids: %v\n%s", err, env.Result)
	}
	byID := map[string]map[string]any{}
	for _, m := range list {
		id, _ := m["statistic_id"].(string)
		byID[id] = m
	}
	want := map[string]any{ // unit_class; nil means JSON null
		"sensor.energy_oracle_kwh": "energy", "sensor.energy_oracle_gj": "energy",
		"sensor.energy_oracle_m3": "volume", "sensor.energy_oracle_l": "volume",
		"sensor.energy_oracle_eur": nil, "sensor.energy_oracle_eursign": nil,
		"sensor.energy_oracle_mm": "distance", "sensor.energy_oracle_price": nil,
		"sensor.energy_oracle_temp": "temperature", "sensor.energy_oracle_kwhmean": "energy",
	}
	for _, s := range series {
		m := byID[s.id]
		if m == nil {
			t.Errorf("%s: not in list_statistic_ids", s.id)
			continue
		}
		b, _ := json.Marshal(m)
		t.Logf("%s", b)
		for _, key := range []string{"has_sum", "has_mean", "mean_type", "statistics_unit_of_measurement",
			"display_unit_of_measurement", "unit_class"} {
			if _, has := m[key]; !has {
				t.Errorf("%s: list_statistic_ids row has no %q: %s", s.id, key, b)
			}
		}
		if m["has_sum"] != s.sum {
			t.Errorf("%s: has_sum = %v, want %v", s.id, m["has_sum"], s.sum)
		}
		if m["statistics_unit_of_measurement"] != s.unit {
			t.Errorf("%s: statistics_unit_of_measurement = %v, want %q as imported", s.id, m["statistics_unit_of_measurement"], s.unit)
		}
		if m["unit_class"] != want[s.id] {
			t.Errorf("%s: unit_class = %v, want %v", s.id, m["unit_class"], want[s.id])
		}
	}
}

// assertMonthRowShape: every id has at least 3 month rows over 70 days, each
// carrying start, end and change alone.
func assertMonthRowShape(t *testing.T, byID map[string][]map[string]any, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if n := len(byID[id]); n < 3 {
			t.Fatalf("%s: %d month rows over 70 days, want at least 3 (one request, every id)", id, n)
		}
		for _, r := range byID[id] {
			for key := range r {
				if !slices.Contains([]string{"start", "end", "change"}, key) {
					t.Errorf("%s: types [change] answered key %q: %v", id, key, r)
				}
			}
		}
	}
}

// TestOracleMonthChangeCountsTheFirstSumFromZero pins the summary D-346 reads:
// statistics_during_period answers month rows for many ids in one request,
// each row starting at a month's start; `change` counts the first row's sum
// from 0, so a series flat at 0 has 0 in every month, one flat at 50 has 50 in
// its first month, an increasing one's changes add up to its last sum; a mean
// statistic's rows carry change null; an id without rows is absent.
func TestOracleMonthChangeCountsTheFirstSumFromZero(t *testing.T) {
	inst := getStatsHA(t)
	ws := dialRawWS(t, inst.URL(), inst.Token())
	const flat0, flat50, rising, mean = "sensor.energy_oracle_flat0", "sensor.energy_oracle_flat50",
		"sensor.energy_oracle_rising", "sensor.energy_oracle_meanonly"
	importEnergyOracle(t, ws, []energyOracleSeries{
		{id: flat0, unit: "kWh", sum: true, first: 0, flat: true},
		{id: flat50, unit: "kWh", sum: true, first: 50, flat: true},
		{id: rising, unit: "kWh", sum: true, first: 10},
		{id: mean, unit: "kWh"},
	})
	const never = "sensor.energy_oracle_never"
	env := ws.mustSucceed(t, map[string]any{"type": "recorder/statistics_during_period",
		"statistic_ids": []string{flat0, flat50, rising, mean, never}, "period": "month", "types": []string{"change"},
		"start_time": time.Unix(0, 0).UTC().Format(time.RFC3339)})
	var byID map[string][]map[string]any
	if err := json.Unmarshal(env.Result, &byID); err != nil {
		t.Fatalf("decoding month rows: %v\n%s", err, env.Result)
	}
	if _, has := byID[never]; has {
		t.Errorf("an id without rows is in the answer: %v", byID[never])
	}
	changes := func(id string) []any {
		out := make([]any, 0, len(byID[id]))
		for _, r := range byID[id] {
			out = append(out, r["change"])
		}
		return out
	}
	assertMonthRowShape(t, byID, flat0, flat50, rising, mean)
	for i, c := range changes(flat0) {
		if c != float64(0) {
			t.Errorf("%s month %d: change %v, want 0", flat0, i, c)
		}
	}
	for i, c := range changes(flat50) {
		want := float64(0)
		if i == 0 {
			want = 50
		}
		if c != want {
			t.Errorf("%s month %d: change %v, want %v (the first sum counted from 0)", flat50, i, c, want)
		}
	}
	total := 0.0
	for _, c := range changes(rising) {
		f, _ := c.(float64)
		total += f
	}
	if lastSum := 10 + float64(70*4-1); total != lastSum {
		t.Errorf("%s: month changes add up to %v, want the last sum %v", rising, total, lastSum)
	}
	for i, c := range changes(mean) {
		if c != nil {
			t.Errorf("%s month %d: change %v, want null for a mean statistic", mean, i, c)
		}
	}
	// A month row starts at a month's start (HA's zone), never at the first
	// hour: its midpoint, not its start, names the month in any zone.
	first := byID[rising][0]
	startMs, _ := first["start"].(float64)
	endMs, _ := first["end"].(float64)
	if span := time.Duration(endMs-startMs) * time.Millisecond; span < 28*24*time.Hour || span > 31*24*time.Hour {
		t.Errorf("first month row spans %s, want a calendar month", span)
	}
	firstRow := time.Now().UTC().Truncate(time.Hour).Add(-70 * 24 * time.Hour)
	if start := time.UnixMilli(int64(startMs)); start.After(firstRow) {
		t.Errorf("first month row starts %s, want at or before the first hourly row %s (the month's start)", start, firstRow)
	}
}
