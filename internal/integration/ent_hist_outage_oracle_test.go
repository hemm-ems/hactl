//go:build integration

package integration

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/hatest"
)

// outageRow is one row of HA's own history answer for the outage entity.
type outageRow struct {
	state string
	at    time.Time
}

// outageHistory asks HA, not hactl, for the entity's recorded rows.
func outageHistory(t *testing.T, inst *hatest.Instance, id string) []outageRow {
	t.Helper()
	now := time.Now()
	raw := deadRawHistory(t, inst, now.Add(-time.Hour), now, []string{id}, "")[id]
	rows := make([]outageRow, 0, len(raw))
	for i, r := range raw {
		state, _ := r["state"].(string)
		changed, _ := r["last_changed"].(string)
		at, err := time.Parse(time.RFC3339Nano, changed)
		if err != nil {
			t.Fatalf("%s row %d (%q) last_changed %q: %v", id, i, state, changed, err)
		}
		rows = append(rows, outageRow{state: state, at: at})
	}
	return rows
}

// TestOracleEntHistOutageEndsTheRun takes a real entity through an outage that
// ended and one that is still going on, and holds `ent hist` to what HA's
// recorder says about both:
//
//  1. HA records an outage as a row of its own, state `unavailable`, whose
//     last_changed is the moment the outage began. That row is the only place
//     the end of the run before it can be read from.
//  2. `ent hist` ends each run there. Lasting until the next run (outage over)
//     or until now (outage ongoing) would claim a state nobody reported.
func TestOracleEntHistOutageEndsTheRun(t *testing.T) {
	const (
		door   = "binary_sensor.outage_door"
		doorUp = "input_boolean.outage_door_up"
		// Every phase lasts longer than the whole second durations are
		// rendered in, so a run that swallowed an outage cannot look right.
		phase = 3 * time.Second
	)
	inst := hatest.Start(t, hatest.WithFixture("dead"))
	waitForRunning(t, inst)
	client := haapi.New(inst.URL(), inst.Token())

	time.Sleep(phase)
	firstDown := time.Now()
	deadFlip(t, client, "turn_off", doorUp)
	firstDownSeen := time.Now()
	time.Sleep(phase)
	deadFlip(t, client, "turn_on", doorUp)
	time.Sleep(phase)
	deadFlip(t, client, "turn_off", doorUp) // and it stays down

	// Boot may leave rows of its own in front; the four phases are the last
	// four rows once the recorder has written them.
	want := []string{"off", "unavailable", "off", "unavailable"}
	var rows []outageRow
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		rows = outageHistory(t, inst, door)
		if len(rows) >= len(want) {
			tail := rows[len(rows)-len(want):]
			states := make([]string, len(tail))
			for i, r := range tail {
				states[i] = r.state
			}
			if slices.Equal(states, want) {
				rows = tail
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("HA's history of %s = %+v, want it to end %v", door, rows, want)
		}
	}
	time.Sleep(phase) // the second outage is still going on, and measurably so

	// 1. The unavailable row is stamped with the start of the outage.
	if at := rows[1].at; at.Before(firstDown) || at.After(firstDownSeen) {
		t.Errorf("HA stamped the outage %s; it was caused between %s and %s", at, firstDown.UTC(), firstDownSeen.UTC())
	}
	for i := 1; i < len(rows); i++ {
		if d := rows[i].at.Sub(rows[i-1].at); d < phase {
			t.Fatalf("phase %d lasted %s, want at least %s: too short to tell a cut run from an uncut one", i, d, phase)
		}
	}

	// 2. hactl's two runs are HA's two `off` rows, each as long as HA says.
	var got []struct {
		Time     time.Time `json:"time"`
		State    string    `json:"state"`
		Duration string    `json:"duration"`
	}
	out := runHactlDir(t, inst.Dir(), "ent", "hist", door, "--since", "1h", "--json")
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("ent hist --json: %v\n%s", err, out)
	}
	if len(got) < 2 {
		t.Fatalf("ent hist shows %d runs, want the two around the first outage\n%s", len(got), out)
	}
	got = got[len(got)-2:]
	for i, outage := range []string{"the outage that ended", "the outage still going on"} {
		began, cut := rows[2*i], rows[2*i+1]
		if got[i].State != "off" || !got[i].Time.Equal(began.at.Truncate(time.Second)) {
			t.Errorf("run before %s = %s at %s, want off at %s", outage, got[i].State, got[i].Time, began.at)
		}
		if held := cut.at.Sub(began.at).Truncate(time.Second); got[i].Duration != held.String() {
			t.Errorf("run before %s lasted %s, want %s: HA has %s unavailable since %s\n%s",
				outage, got[i].Duration, held, door, cut.at, out)
		}
	}
}
