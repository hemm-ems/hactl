package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// fakeDeadHistory answers like HA's history period view (verified in
// TestOracleDeadHistoryShape / TestOracleDeadHistoryWindowing): per entity,
// the latest change before start as one row stamped with start, then every
// change strictly inside (start, end). An entity without rows is absent.
type fakeDeadHistory struct {
	changes  map[string][]haapi.MinimalHistoryRow // per entity, oldest first
	requests []fakeDeadRequest
	failAt   int // 1-based request that fails; 0 = never
}

type fakeDeadRequest struct {
	start, end time.Time
	ids        []string
}

func (f *fakeDeadHistory) GetHistoryMinimal(_ context.Context, start, end string, ids []string) (map[string][]haapi.MinimalHistoryRow, error) {
	s, err1 := time.Parse(time.RFC3339Nano, start)
	e, err2 := time.Parse(time.RFC3339Nano, end)
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("bad window %s – %s", start, end)
	}
	f.requests = append(f.requests, fakeDeadRequest{start: s, end: e, ids: ids})
	if f.failAt == len(f.requests) {
		return nil, errors.New("boom")
	}
	out := map[string][]haapi.MinimalHistoryRow{}
	for _, id := range ids {
		var rows []haapi.MinimalHistoryRow
		for _, c := range f.changes[id] {
			at, _ := time.Parse(time.RFC3339Nano, c.LastChanged)
			switch {
			case at.Before(s):
				rows = append(rows[:0], haapi.MinimalHistoryRow{EntityID: id, State: c.State, LastChanged: s.Format(time.RFC3339Nano)})
			case at.After(s) && at.Before(e):
				rows = append(rows, haapi.MinimalHistoryRow{EntityID: id, State: c.State, LastChanged: c.LastChanged})
			}
		}
		if len(rows) > 0 {
			out[id] = rows
		}
	}
	return out, nil
}

func (f *fakeDeadHistory) asked(id string) int {
	n := 0
	for _, r := range f.requests {
		if slices.Contains(r.ids, id) {
			n++
		}
	}
	return n
}

func TestValidStateKnowsTimestampDomains(t *testing.T) {
	for _, tc := range []struct {
		id, state string
		want      bool
	}{
		{"sensor.x", "21", true},
		{"sensor.x", "unknown", false},
		{"sensor.x", "unavailable", false},
		{"button.restart", "unknown", true}, // never pressed is healthy
		{"input_button.x", "unknown", true},
		{"scene.x", "unknown", true},
		{"event.doorbell", "unknown", true},
		{"notify.x", "unknown", true},
		{"button.restart", "unavailable", false}, // unavailable is never valid
	} {
		if got := validState(tc.id, tc.state); got != tc.want {
			t.Errorf("validState(%s, %s) = %v, want %v", tc.id, tc.state, got, tc.want)
		}
	}
}

// TestJudgeDeadDecidesFromWhatItHoldsFirst: alive, ghost and
// unchanged-since-before-the-window need no recorder request; only the rest
// is asked about, and the answer is read per entity_id.
func TestJudgeDeadDecidesFromWhatItHoldsFirst(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	window := 7 * 24 * time.Hour
	start := now.Add(-window)
	at := func(d time.Duration) string { return start.Add(d).Format(time.RFC3339Nano) }
	states := []entityState{
		{EntityID: "sensor.alive", State: "21", LastChanged: at(time.Hour)},
		{EntityID: "sensor.ghost", State: "unavailable", LastChanged: at(time.Hour), Attributes: wireAttributes{"restored": true}},
		{EntityID: "sensor.old_dead", State: "unavailable", LastChanged: at(-time.Hour)},
		{EntityID: "sensor.flapped", State: "unavailable", LastChanged: at(2 * time.Hour)},
		{EntityID: "sensor.dead_since_restart", State: "unavailable", LastChanged: at(3 * time.Hour)},
		{EntityID: "sensor.unrecorded", State: "unknown", LastChanged: at(time.Hour)},
		{EntityID: "sensor.new", State: "unavailable", LastChanged: at(5 * time.Hour)},
		{EntityID: "button.never", State: "unknown", LastChanged: at(time.Hour)},
	}
	row := func(state string, d time.Duration) haapi.MinimalHistoryRow {
		return haapi.MinimalHistoryRow{State: state, LastChanged: at(d)}
	}
	f := &fakeDeadHistory{changes: map[string][]haapi.MinimalHistoryRow{
		"sensor.flapped":            {row("unavailable", -48*time.Hour), row("3", time.Hour), row("unavailable", 2*time.Hour)},
		"sensor.dead_since_restart": {row("unavailable", -48*time.Hour), row("unknown", 3*time.Hour)},
		// First row after the window opens: the recorder does not reach back.
		"sensor.new": {row("unavailable", 5*time.Hour)},
	}}
	got, err := judgeDead(context.Background(), f, states, now, deadOpts{window: window, capped: true})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]deadVerdict{
		"sensor.ghost":              {reason: deadGhost, dead: true},
		"sensor.old_dead":           {reason: deadUnchanged, dead: true},
		"sensor.dead_since_restart": {reason: deadNoValid, dead: true},
		"sensor.unrecorded":         {reason: deadUnrecorded},
		"sensor.new":                {reason: deadPartlyKnown},
	}
	if len(got) != len(want) {
		t.Errorf("verdicts = %v, want %v", got, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s = %+v, want %+v", id, got[id], w)
		}
	}
	for _, id := range []string{"sensor.alive", "sensor.ghost", "sensor.old_dead", "button.never"} {
		if n := f.asked(id); n != 0 {
			t.Errorf("asked the recorder about %s %d times, want never: the states decide it", id, n)
		}
	}
	// Every entity it asks about changed within the window's first day, so
	// only that day is asked about: the state since is the current one.
	for _, r := range f.requests {
		if !r.start.Equal(start) {
			t.Errorf("asked about %s – %s, want only the window's first day", r.start, r.end)
		}
	}
	if len(f.requests) != 1 || strings.Join(f.requests[0].ids, ",") != "sensor.flapped,sensor.dead_since_restart,sensor.unrecorded,sensor.new" {
		t.Errorf("requests = %+v, want one request for the four it could not decide", f.requests)
	}
}

// TestDeadWindowsSkipWhatTheStatesAlreadySay is D-270: an entity is asked
// about only in the windows before its last change, newest first, and not
// again once a valid state was found; the verdict reads all windows.
func TestDeadWindowsSkipWhatTheStatesAlreadySay(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	window := 5 * 24 * time.Hour
	start := now.Add(-window)
	at := func(d time.Duration) string { return start.Add(d).Format(time.RFC3339Nano) }
	day := 24 * time.Hour
	states := []entityState{
		// Changed 3.5 days into the window: days 0..3 are asked about.
		{EntityID: "sensor.long_dead", State: "unavailable", LastChanged: at(3*day + 12*time.Hour)},
		// Alive on day 3: found in the newest window asked, not asked again.
		{EntityID: "sensor.was_alive", State: "unavailable", LastChanged: at(3*day + 18*time.Hour)},
		// Restarted half a day in: only day 0.
		{EntityID: "sensor.restarted", State: "unavailable", LastChanged: at(12 * time.Hour)},
	}
	row := func(state string, d time.Duration) haapi.MinimalHistoryRow {
		return haapi.MinimalHistoryRow{State: state, LastChanged: at(d)}
	}
	f := &fakeDeadHistory{changes: map[string][]haapi.MinimalHistoryRow{
		"sensor.long_dead": {row("unavailable", -day), row("unknown", 2*day), row("unavailable", 3*day+12*time.Hour)},
		"sensor.was_alive": {row("unavailable", -day), row("12", 3*day+2*time.Hour), row("unavailable", 3*day+18*time.Hour)},
		"sensor.restarted": {row("unavailable", -day), row("unavailable", 12*time.Hour)},
	}}
	got, err := judgeDead(context.Background(), f, states, now, deadOpts{window: window, capped: true})
	if err != nil {
		t.Fatal(err)
	}
	if got["sensor.long_dead"] != (deadVerdict{reason: deadNoValid, dead: true}) || got["sensor.restarted"] != (deadVerdict{reason: deadNoValid, dead: true}) {
		t.Errorf("verdicts = %v, want both dead by no_valid_state", got)
	}
	if _, listed := got["sensor.was_alive"]; listed {
		t.Errorf("sensor.was_alive is %v, want alive", got["sensor.was_alive"])
	}
	if n := f.asked("sensor.long_dead"); n != 4 {
		t.Errorf("sensor.long_dead asked %d times, want 4 (days 0..3; day 4 is its current state)", n)
	}
	if n := f.asked("sensor.was_alive"); n != 1 {
		t.Errorf("sensor.was_alive asked %d times, want once: alive on day 3", n)
	}
	if n := f.asked("sensor.restarted"); n != 1 {
		t.Errorf("sensor.restarted asked %d times, want once (day 0)", n)
	}
	for i := 1; i < len(f.requests); i++ {
		if f.requests[i].start.After(f.requests[i-1].start) {
			t.Errorf("request %d (%s) is newer than request %d: want newest first", i+1, f.requests[i].start, i)
		}
	}
	for _, r := range f.requests {
		if r.end.Sub(r.start) > day+time.Microsecond {
			t.Errorf("a request spans %s, want at most a day", r.end.Sub(r.start))
		}
	}
}

// TestDeadBatchesSizeByEntityDays is D-270's request size: at most 50
// entity-days, and never more ids than the byte budget holds.
func TestDeadBatchesSizeByEntityDays(t *testing.T) {
	ids := make([]string, 0, 230)
	for i := range 230 {
		ids = append(ids, fmt.Sprintf("sensor.e%03d", i))
	}
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		span    time.Duration
		perReq  int
		batches int
	}{
		{24 * time.Hour, 50, 5},  // a full day: 50 entities
		{12 * time.Hour, 100, 3}, // half a day: 100
		{time.Hour, 230, 1},      // an hour: the 4 KB byte budget binds first (230 short ids fit)
	} {
		got := deadBatches(timeWindow{start: t0, end: t0.Add(tc.span)}, ids)
		if len(got) != tc.batches {
			t.Errorf("%s: %d batches, want %d", tc.span, len(got), tc.batches)
		}
		n := 0
		for _, b := range got {
			n += len(b.ids)
			if len(b.ids) > tc.perReq {
				t.Errorf("%s: a batch of %d ids, want at most %d", tc.span, len(b.ids), tc.perReq)
			}
			if days := tc.span.Hours() / 24; float64(len(b.ids))*days > deadBatchEntityDays+1e-9 && tc.span >= 12*time.Hour {
				t.Errorf("%s: %d ids × %.2f days > %d entity-days", tc.span, len(b.ids), days, deadBatchEntityDays)
			}
		}
		if n != len(ids) {
			t.Errorf("%s: batches carry %d of %d ids", tc.span, n, len(ids))
		}
	}
	long := []string{"sensor." + strings.Repeat("y", deadHistoryBatchBytes+10), "sensor.short"}
	if got := deadBatches(timeWindow{start: t0, end: t0.Add(time.Hour)}, long); len(got) != 2 {
		t.Errorf("an id longer than the byte budget: %d batches, want it alone in one", len(got))
	}
}

func TestHistoryBatchesStayWithinBudget(t *testing.T) {
	ids := make([]string, 0, 501)
	for i := range 500 {
		ids = append(ids, "sensor.some_rather_long_entity_name_"+strings.Repeat("x", i%7)+"_"+string(rune('a'+i%26)))
	}
	ids = append(ids, "sensor."+strings.Repeat("y", deadHistoryBatchBytes+10))
	batches := historyBatches(ids, len(ids))
	n := 0
	for _, b := range batches {
		n += len(b)
		if j := strings.Join(b, ","); len(j) > deadHistoryBatchBytes && len(b) > 1 {
			t.Errorf("batch of %d ids is %d bytes", len(b), len(j))
		}
	}
	if n != len(ids) || len(batches) < 2 {
		t.Errorf("batches carry %d of %d ids in %d batches", n, len(ids), len(batches))
	}
}

// TestJudgeDeadStopsAtFirstFailedBatch is #218's acceptance test: against an
// HTTP server where the second history request times out, exactly two
// requests are sent, nothing is retried, and the error names batch 2.
func TestJudgeDeadStopsAtFirstFailedBatch(t *testing.T) {
	now := time.Now().UTC()
	states := make([]entityState, 0, 120)
	for i := range 120 {
		states = append(states, entityState{
			EntityID:    fmt.Sprintf("sensor.candidate_%03d", i),
			State:       "unavailable",
			LastChanged: now.Add(-time.Hour).Format(time.RFC3339Nano),
		})
	}
	var mu sync.Mutex
	calls := 0
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 2 {
			<-release // outlives the client's timeout, like a heavy recorder query
		}
		_, _ = fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	defer close(release)
	prevTimeout := haapi.DefaultTimeout
	haapi.DefaultTimeout = 300 * time.Millisecond
	t.Cleanup(func() { haapi.DefaultTimeout = prevTimeout })
	client := haapi.New(srv.URL, "tok")

	_, err := judgeDead(context.Background(), client, states, now, deadOpts{window: 24 * time.Hour, capped: true})
	if err == nil || !strings.Contains(err.Error(), "batch 2 of at most 3") || !strings.Contains(err.Error(), "nothing was retried") {
		t.Fatalf("err = %v, want batch 2 of at most 3 named, and that nothing was retried", err)
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Errorf("sent %d requests, want exactly 2: stop at the failure, never retry", calls)
	}
}

// TestDeadAllowHeavyGatesBeforeAnyRequest is D-271: a capped --dead above 7d,
// or one planning more than 100 requests, is refused before any request;
// --allow-heavy and the uncapped idle guard read it.
func TestDeadAllowHeavyGatesBeforeAnyRequest(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	mk := func(n int) []entityState {
		out := make([]entityState, 0, n)
		for i := range n {
			out = append(out, entityState{EntityID: fmt.Sprintf("sensor.x%04d", i), State: "unavailable", LastChanged: now.Add(-time.Minute).Format(time.RFC3339Nano)})
		}
		return out
	}
	old := flagAllowHeavy
	defer func() { flagAllowHeavy = old }()
	for _, tc := range []struct {
		name    string
		n       int
		window  time.Duration
		capped  bool
		heavy   bool
		refused bool
	}{
		{"8d, few entities", 3, 8 * 24 * time.Hour, true, false, true},
		{"7d, few entities", 3, 7 * 24 * time.Hour, true, false, false},
		{"7d, 800 entities: 112 requests", 800, 7 * 24 * time.Hour, true, false, true},
		{"7d, 700 entities: 98 requests", 700, 7 * 24 * time.Hour, true, false, false},
		{"8d with --allow-heavy", 3, 8 * 24 * time.Hour, true, true, false},
		{"idle guard: not capped", 800, 8 * 24 * time.Hour, false, false, false},
	} {
		flagAllowHeavy = tc.heavy
		f := &fakeDeadHistory{}
		_, err := judgeDead(context.Background(), f, mk(tc.n), now, deadOpts{window: tc.window, spelled: "Xd", capped: tc.capped})
		if tc.refused {
			if err == nil || !strings.Contains(err.Error(), "--allow-heavy") || !strings.Contains(err.Error(), fmt.Sprintf("about %d entities", tc.n)) {
				t.Errorf("%s: err = %v, want a refusal naming the entities and --allow-heavy", tc.name, err)
			}
			if len(f.requests) != 0 {
				t.Errorf("%s: %d requests sent before the refusal, want none", tc.name, len(f.requests))
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if len(f.requests) == 0 {
			t.Errorf("%s: no request sent", tc.name)
		}
	}
}

func TestParseDeadWindow(t *testing.T) {
	for raw, ok := range map[string]bool{"7d": true, "30d": true, "36h": true, "31d": false, "0h": false, "-1d": false, "x": false} {
		if _, err := parseDeadWindow(raw); (err == nil) != ok {
			t.Errorf("parseDeadWindow(%q) err = %v, want ok=%v", raw, err, ok)
		}
	}
}

func TestJudgeDevice(t *testing.T) {
	ents := func(ids ...string) []haapi.EntityRegistryEntry {
		out := make([]haapi.EntityRegistryEntry, 0, len(ids))
		for _, id := range ids {
			e := haapi.EntityRegistryEntry{EntityID: id}
			if strings.HasPrefix(id, "disabled.") {
				e.DisabledBy = "user"
			}
			out = append(out, e)
		}
		return out
	}
	has := map[string]bool{"sensor.a": true, "sensor.b": true, "button.r": true}
	dead := deadVerdict{reason: deadNoValid, dead: true}
	undecided := deadVerdict{reason: deadUnrecorded}
	for _, tc := range []struct {
		name      string
		entities  []haapi.EntityRegistryEntry
		verdicts  map[string]deadVerdict
		wantAlive bool
		want      deadVerdict
	}{
		{"all dead", ents("sensor.a", "sensor.b", "disabled.x"), map[string]deadVerdict{"sensor.a": dead, "sensor.b": dead}, false, deadVerdict{reason: deadAllEntities, dead: true}},
		{"one alive", ents("sensor.a", "button.r"), map[string]deadVerdict{"sensor.a": dead}, true, deadVerdict{}},
		{"undecided", ents("sensor.a", "sensor.b"), map[string]deadVerdict{"sensor.a": dead, "sensor.b": undecided}, false, deadVerdict{reason: deadPartlyDecided}},
		{"nothing to judge", ents("disabled.x", "sensor.stateless"), nil, false, deadVerdict{reason: deadNoStateful}},
	} {
		got, alive := judgeDevice(tc.entities, has, tc.verdicts)
		if alive != tc.wantAlive || got != tc.want {
			t.Errorf("%s: got %+v alive=%v, want %+v alive=%v", tc.name, got, alive, tc.want, tc.wantAlive)
		}
	}
}

// TestDeadMeansOneWindowEverywhere: every command offering --dead takes the
// same value type, so one parse, one cap and one refusal hold for all of
// them (D-238), and each one acts on it.
func TestDeadMeansOneWindowEverywhere(t *testing.T) {
	var seen []string
	for _, leaf := range leafCommands(rootCmd) {
		f := leaf.Flags().Lookup("dead")
		if f == nil {
			continue
		}
		seen = append(seen, leaf.CommandPath())
		if _, ok := f.Value.(*deadWindow); !ok {
			t.Errorf("%s --dead is a %T, want the shared *deadWindow", leaf.CommandPath(), f.Value)
		}
		if f.Value.Type() != "duration" {
			t.Errorf("%s --dead has type %q, want duration", leaf.CommandPath(), f.Value.Type())
		}
	}
	if strings.Join(seen, ",") != "hactl device ls,hactl ent ls" {
		t.Errorf("--dead is offered by %v; update D-238 and this test together", seen)
	}
	for _, args := range [][]string{{"ent", "ls", "--dead", "31d"}, {"device", "ls", "--dead", "31d"}} {
		err := RunWithOutput(append([]string{"hactl", "--dir", t.TempDir()}, args...), &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), "longer than 30d") {
			t.Errorf("hactl %s: err = %v, want the cap refusal before anything else", strings.Join(args, " "), err)
		}
	}
}

// TestDeviceLsDeadJudgesByEntities drives `device ls --dead` end to end
// against a fake HA: each device's verdict comes from its entities', and the
// recorder is asked only about the one entity nothing else decides.
func TestDeviceLsDeadJudgesByEntities(t *testing.T) {
	recent := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	var asked []string
	ts := startCmdServer(t, map[string]any{
		"config/device_registry/list": []map[string]any{
			{"id": "dev_dead", "name": "Dead"},
			{"id": "dev_alive", "name": "Alive"},
			{"id": "dev_mixed", "name": "Mixed"},
			{"id": "dev_off", "name": "Off"},
		},
		"config/entity_registry/list": []map[string]any{
			{"entity_id": "sensor.a", "device_id": "dev_dead"},
			{"entity_id": "sensor.b", "device_id": "dev_alive"},
			{"entity_id": "sensor.a2", "device_id": "dev_alive"},
			{"entity_id": "sensor.c", "device_id": "dev_mixed"},
			{"entity_id": "sensor.d", "device_id": "dev_mixed"},
			{"entity_id": "sensor.e", "device_id": "dev_off", "disabled_by": "user"},
		},
		"config/area_registry/list":  []map[string]any{},
		"config/label_registry/list": []map[string]any{},
	}, map[string]http.HandlerFunc{
		"/api/states": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `[
				{"entity_id":"sensor.a","state":"unavailable","last_changed":"2020-01-01T00:00:00+00:00","attributes":{}},
				{"entity_id":"sensor.a2","state":"unavailable","last_changed":"2020-01-01T00:00:00+00:00","attributes":{}},
				{"entity_id":"sensor.b","state":"21","last_changed":"2020-01-01T00:00:00+00:00","attributes":{}},
				{"entity_id":"sensor.c","state":"unknown","last_changed":"2020-01-01T00:00:00+00:00","attributes":{}},
				{"entity_id":"sensor.d","state":"unavailable","last_changed":%q,"attributes":{}}
			]`, recent)
		},
		"/api/history/period/": func(w http.ResponseWriter, r *http.Request) {
			asked = append(asked, r.URL.Query().Get("filter_entity_id"))
			_, _ = fmt.Fprint(w, `[]`)
		},
	})
	withFlagDir(t, ts.dir)
	oldDead, oldJSON := flagDeviceDead, flagJSON
	defer func() { flagDeviceDead, flagJSON = oldDead, oldJSON }()
	if err := flagDeviceDead.Set("7d"); err != nil {
		t.Fatal(err)
	}
	flagJSON = true

	var buf bytes.Buffer
	if err := runDeviceLs(listingCmd(context.Background(), "device", "ls"), &buf); err != nil {
		t.Fatalf("device ls --dead: %v", err)
	}
	var rows []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rows); err != nil {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	got := map[string][2]any{}
	for _, r := range rows {
		id, _ := r["device_id"].(string)
		got[id] = [2]any{r["dead"], r["dead_reason"]}
	}
	want := map[string][2]any{
		"dev_dead":  {true, deadAllEntities},
		"dev_mixed": {nil, deadPartlyDecided},
		"dev_off":   {nil, deadNoStateful},
	}
	if len(got) != len(want) {
		t.Errorf("listed %v, want %v (dev_alive has a valid entity)", got, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s = %v, want %v", id, got[id], w)
		}
	}
	// sensor.d changed an hour ago: each of the 7 days before that is asked
	// about once (D-270), and nothing else is.
	if len(asked) != 7 || strings.Count(strings.Join(asked, "|"), "sensor.d") != 7 || strings.Contains(strings.Join(asked, "|"), ",") {
		t.Errorf("asked the recorder about %q, want sensor.d alone, once per day of the window", asked)
	}
}
