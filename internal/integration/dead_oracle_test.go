//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/hatest"
)

// deadFlip calls input_boolean.<svc> on one fixture switch and gives the
// recorder (commit_interval 1) time to write it.
func deadFlip(t *testing.T, client *haapi.Client, svc, id string) {
	t.Helper()
	if _, err := client.CallService(context.Background(), "input_boolean", svc, map[string]any{"entity_id": id}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
}

// TestOracleDeadHistoryShape asks HA the three questions D-238 builds on,
// through the same client call --dead uses:
//
//  1. An entity the recorder has no rows for (excluded, or nonexistent) is
//     absent from the answer, not an empty list: absence is the only signal.
//  2. The start-time state of a window is stamped with the window start
//     itself, so "first row later than the start" means the recorder does
//     not reach back that far.
//  3. A filter list of 16 KB is accepted (the batch budget is 4 KB).
func TestOracleDeadHistoryShape(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("dead"))
	waitForRunning(t, inst)
	client := haapi.New(inst.URL(), inst.Token())
	ctx := context.Background()

	time.Sleep(2 * time.Second)
	windowStart := time.Now().UTC().Truncate(time.Millisecond)
	time.Sleep(time.Second)
	deadFlip(t, client, "turn_off", "input_boolean.dead_up_a")
	deadFlip(t, client, "turn_on", "input_boolean.dead_up_unrecorded")
	end := time.Now().UTC()

	ids := []string{"sensor.dead_a", "sensor.dead_b", "sensor.dead_unrecorded", "sensor.does_not_exist"}
	got, err := client.GetHistoryMinimal(ctx, windowStart.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano), ids)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"sensor.dead_unrecorded", "sensor.does_not_exist"} {
		if rows, ok := got[id]; ok {
			t.Errorf("%s: HA answered %v; D-238 reads absence as `unrecorded` and relies on it", id, rows)
		}
	}
	for _, id := range []string{"sensor.dead_a", "sensor.dead_b"} {
		rows := got[id]
		if len(rows) == 0 {
			t.Fatalf("%s: no rows for a recorded entity", id)
		}
		for i, r := range rows {
			if r.LastChanged == "" {
				t.Errorf("%s row %d has no last_changed: MinimalHistoryRow's identity rests on it", id, i)
			}
		}
		first, err := time.Parse(time.RFC3339Nano, rows[0].LastChanged)
		if err != nil {
			t.Fatalf("%s first row last_changed %q: %v", id, rows[0].LastChanged, err)
		}
		if d := first.Sub(windowStart); math.Abs(float64(d)) > float64(time.Millisecond) {
			t.Errorf("%s: start-time row stamped %s, window start %s; D-238's partly_recorded test assumes they are equal",
				id, rows[0].LastChanged, windowStart.Format(time.RFC3339Nano))
		}
	}
	if a := got["sensor.dead_a"]; len(a) < 2 || a[0].State != "1" || a[len(a)-1].State != "unavailable" {
		t.Errorf("sensor.dead_a rows = %+v, want 1 then unavailable", a)
	}

	pad := []string{"sensor.dead_a"}
	for i := 0; len(strings.Join(pad, ",")) < 16000; i++ {
		pad = append(pad, fmt.Sprintf("sensor.pad_%05d", i))
	}
	if _, err := client.GetHistoryMinimal(ctx, windowStart.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano), pad); err != nil {
		t.Errorf("a 16 KB filter list was refused: %v", err)
	}
}

// TestEntLsDeadAgainstTheRecorder runs `ent ls --dead` on the dead fixture
// and checks each verdict against what the test made the entity do (D-238).
func TestEntLsDeadAgainstTheRecorder(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("dead"))
	waitForRunning(t, inst)
	client := haapi.New(inst.URL(), inst.Token())

	time.Sleep(3 * time.Second)
	windowStart := time.Now()
	deadFlip(t, client, "turn_off", "input_boolean.dead_up_a")          // was valid in the window
	deadFlip(t, client, "turn_on", "input_boolean.dead_up_c")           // unavailable → unknown
	deadFlip(t, client, "turn_off", "input_boolean.dead_up_c")          // → unavailable
	deadFlip(t, client, "turn_on", "input_boolean.dead_up_unrecorded")  // changes, not recorded
	deadFlip(t, client, "turn_off", "input_boolean.dead_up_unrecorded") //
	window := time.Since(windowStart).Round(time.Second) + time.Second

	verdicts := func(dur string) map[string][2]any {
		var rows []map[string]any
		out := runHactlDir(t, inst.Dir(), "ent", "ls", "--pattern", "*dead*", "--dead", dur, "--json")
		if err := json.Unmarshal([]byte(out), &rows); err != nil {
			t.Fatalf("ent ls --dead %s --json: %v\n%s", dur, err, out)
		}
		m := map[string][2]any{}
		for _, r := range rows {
			id, _ := r["entity_id"].(string)
			m[id] = [2]any{r["dead"], r["dead_reason"]}
		}
		return m
	}

	got := verdicts(fmt.Sprintf("%ds", int(window.Seconds())))
	want := map[string][2]any{
		"sensor.dead_b":          {true, "unchanged"},      // unavailable since boot
		"sensor.dead_c":          {true, "no_valid_state"}, // only the recorder can tell
		"sensor.dead_unrecorded": {nil, "unrecorded"},      // excluded: never dead
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("--dead %s: %s = %v, want %v", window, id, got[id], w)
		}
	}
	for _, alive := range []string{"sensor.dead_a", "input_button.dead_never_pressed", "input_boolean.dead_up_a"} {
		if v, listed := got[alive]; listed {
			t.Errorf("--dead %s listed %s as %v; it had a valid state in the window", window, alive, v)
		}
	}

	// A window reaching back before HA booted: the recorder does not cover
	// its start, so nothing it was asked about may be called dead.
	// Over two days (two requests per entity, D-270, the older one before
	// boot and empty) the answer is the same: what the recorder cannot cover
	// is never dead, and what was alive stays unlisted.
	for _, dur := range []string{"1h", "2d"} {
		long := verdicts(dur)
		for _, id := range []string{"sensor.dead_b", "sensor.dead_c"} {
			if long[id] != [2]any{nil, "partly_recorded"} {
				t.Errorf("--dead %s: %s = %v, want undecided partly_recorded", dur, id, long[id])
			}
		}
		for _, alive := range []string{"sensor.dead_a", "input_button.dead_never_pressed", "input_boolean.dead_up_a"} {
			if v, listed := long[alive]; listed {
				t.Errorf("--dead %s listed %s as %v; it had a valid state in the window", dur, alive, v)
			}
		}
	}
}

// deadRawHistory asks /api/history/period directly with the given extra
// query, so the oracle can compare HA's answer with and without the flags
// --dead sends.
func deadRawHistory(t *testing.T, inst *hatest.Instance, start, end time.Time, ids []string, extra string) map[string][]map[string]any {
	t.Helper()
	q := url.Values{}
	q.Set("filter_entity_id", strings.Join(ids, ","))
	q.Set("end_time", end.UTC().Format(time.RFC3339Nano))
	path := "/api/history/period/" + url.PathEscape(start.UTC().Format(time.RFC3339Nano)) + "?" + q.Encode()
	if extra != "" {
		path += "&" + extra
	}
	code, body := ddRequest(t, inst, "GET", path, nil)
	if code != 200 {
		t.Fatalf("GET %s: HTTP %d %s", path, code, body)
	}
	var groups [][]map[string]any
	if err := json.Unmarshal([]byte(body), &groups); err != nil {
		t.Fatalf("history answer: %v\n%s", err, body)
	}
	out := map[string][]map[string]any{}
	for _, g := range groups {
		if len(g) > 0 {
			id, _ := g[0]["entity_id"].(string)
			out[id] = g
		}
	}
	return out
}

// deadProbeEntity is the entity TestOracleDeadHistoryWindowing writes.
const deadProbeEntity = "sensor.dead_probe_attr"

// deadPostState writes deadProbeEntity's state through the REST state API (no
// integration behind it); the recorder records it like any other.
func deadPostState(t *testing.T, inst *hatest.Instance, state string, attrs map[string]any) {
	t.Helper()
	if code, body := ddRequest(t, inst, "POST", "/api/states/"+deadProbeEntity, map[string]any{"state": state, "attributes": attrs}); code >= 300 {
		t.Fatalf("POST /api/states/%s: HTTP %d %s", deadProbeEntity, code, body)
	}
	time.Sleep(1200 * time.Millisecond) // commit_interval 1
}

// TestOracleDeadHistoryWindowing asks HA the questions #218's windowed
// --dead builds on (D-270), on HA's own recorder:
//
//  1. significant_changes_only (HA's default, which --dead now sends
//     explicitly) drops attribute-only updates and keeps every change of the
//     state value — so it can never hide a valid state behind an invalid one.
//  2. An entity with no change inside the window is answered with exactly one
//     row, its start-time state, stamped with the window start.
//  3. end_time bounds the answer: a change after it is not in it.
//  4. A window that starts after an entity's last change still names the
//     entity, by its start-time state — which is why --dead skips such
//     windows: /api/states already holds that state.
func TestOracleDeadHistoryWindowing(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("dead"))
	waitForRunning(t, inst)
	const probe = deadProbeEntity

	time.Sleep(2 * time.Second)
	before := time.Now().UTC()
	time.Sleep(500 * time.Millisecond)
	deadPostState(t, inst, "unavailable", map[string]any{"n": 1})
	deadPostState(t, inst, "unavailable", map[string]any{"n": 2}) // attribute only
	deadPostState(t, inst, "unavailable", map[string]any{"n": 3}) // attribute only
	deadPostState(t, inst, "7", map[string]any{"n": 3})           // the state value changes
	deadPostState(t, inst, "unavailable", map[string]any{"n": 3})
	mid := time.Now().UTC()
	time.Sleep(500 * time.Millisecond)
	deadPostState(t, inst, "8", map[string]any{"n": 4}) // after mid
	end := time.Now().UTC()

	states := func(rows []map[string]any) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			s, _ := r["state"].(string)
			out = append(out, s)
		}
		return out
	}

	// 1. Every row of the full answer (no minimal_response, every update) is
	//    there; the --dead query keeps exactly the changes of the state value.
	full := states(deadRawHistory(t, inst, before, mid, []string{probe}, "significant_changes_only=0")[probe])
	if strings.Join(full, ",") != "unavailable,unavailable,unavailable,7,unavailable" {
		t.Errorf("all updates = %v, want the five writes (three of them unavailable)", full)
	}
	sig := states(deadRawHistory(t, inst, before, mid, []string{probe},
		"minimal_response&no_attributes&significant_changes_only=1")[probe])
	if strings.Join(sig, ",") != "unavailable,7,unavailable" {
		t.Errorf("--dead's query = %v, want unavailable,7,unavailable: every change of the state, no attribute-only update", sig)
	}

	// 3. end_time bounds the answer.
	if slices.Contains(sig, "8") {
		t.Errorf("a change after end_time is in the answer: %v", sig)
	}
	if got := states(deadRawHistory(t, inst, before, end, []string{probe}, "minimal_response&no_attributes")[probe]); !slices.Contains(got, "8") {
		t.Errorf("with end_time after the change it is missing: %v", got)
	}

	// 2. No change inside the window: one row, the start-time state, stamped
	//    with the window start. sensor.dead_b has been unavailable since boot.
	b := deadRawHistory(t, inst, before, mid, []string{"sensor.dead_b"}, "minimal_response&no_attributes")["sensor.dead_b"]
	if len(b) != 1 || b[0]["state"] != "unavailable" {
		t.Errorf("sensor.dead_b over a window without a change = %v, want exactly one unavailable row", b)
	} else if lc, _ := b[0]["last_changed"].(string); lc != "" {
		at, err := time.Parse(time.RFC3339Nano, lc)
		if err != nil || math.Abs(float64(at.Sub(before))) > float64(time.Millisecond) {
			t.Errorf("sensor.dead_b's one row is stamped %s, want the window start %s", lc, before.Format(time.RFC3339Nano))
		}
	}

	// 4. A window after the last change: the start-time state only.
	after := deadRawHistory(t, inst, mid, end.Add(time.Second), []string{"sensor.dead_b"}, "minimal_response&no_attributes")["sensor.dead_b"]
	if len(after) != 1 {
		t.Errorf("sensor.dead_b over a later window = %v, want its start-time state alone", after)
	}
}
