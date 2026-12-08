//go:build integration

package integration

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/hatest"
)

// traceLsRow is one row of `trace ls --json` (D-400).
type traceLsRow struct {
	ID       string `json:"id"`
	RunID    string `json:"run_id"`
	ItemID   string `json:"item_id"`
	Started  string `json:"started"`
	Result   string `json:"result"`
	Trigger  string `json:"trigger"`
	LastStep string `json:"last_step"`
	Error    string `json:"error"`
}

func traceLsJSON(t *testing.T, dir, ref string) []traceLsRow {
	t.Helper()
	raw := runHactlDir(t, dir, "trace", "ls", ref, "--json")
	var rows []traceLsRow
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		t.Fatalf("trace ls %s --json did not parse: %v\n%s", ref, err, raw)
	}
	return rows
}

// TestTraceLsListsTheStoredRuns (#294, D-400) — `trace ls` against the oracle
// rig, whose gated automation holds condition-blocked triggers and real runs
// under a config id that is not its object id (H-9), and whose broken script
// ran twice with an error. Every expectation is HA's own trace/list.
func TestTraceLsListsTheStoredRuns(t *testing.T) {
	inst, _ := getOracleHA(t)

	ha := oracleTracesFor(t, inst, "automation", oracleGatedConfigID)
	if len(ha) == 0 {
		t.Fatalf("precondition: HA stores no trace for %s", oracleGatedConfigID)
	}
	rows := traceLsJSON(t, inst.Dir(), "oracle_gated_charge")
	if len(rows) != len(ha) {
		t.Fatalf("trace ls oracle_gated_charge: %d rows, HA stores %d runs of %s", len(rows), len(ha), oracleGatedConfigID)
	}
	assertTraceLsMatchesHA(t, rows, ha)
	t.Logf("ORACLE: HA's trace/list trigger for %s: %q", oracleGatedConfigID, ha[0].Trigger)

	// The id the newest row prints is one trace show takes.
	show := runHactlDir(t, inst.Dir(), "trace", "show", rows[0].ID)
	if !strings.Contains(show, "automation.oracle_gated_charge") {
		t.Errorf("trace show %s does not show the gated automation's run:\n%s", rows[0].ID, show)
	}

	// The same runs by every identifier the family prints.
	for _, ref := range []string{"automation.oracle_gated_charge", oracleGatedConfigID, "Oracle Gated Charge"} {
		got := traceLsJSON(t, inst.Dir(), ref)
		ids := func(rs []traceLsRow) []string {
			out := make([]string, len(rs))
			for i, r := range rs {
				out[i] = r.RunID
			}
			return out
		}
		if !slices.Equal(ids(got), ids(rows)) {
			t.Errorf("trace ls %s: runs %v, by the object id %v", ref, ids(got), ids(rows))
		}
	}

	assertTraceLsScriptRuns(t, inst)

	// A reference that names nothing is not_found.
	out, err := runHactlDirErr(t, inst.Dir(), "trace", "ls", "no_such_thing_qq294")
	if err == nil || !strings.Contains(err.Error()+out, `no automation or script matches "no_such_thing_qq294"`) {
		t.Errorf("trace ls on a miss: %v\n%s", err, out)
	}
}

// assertTraceLsMatchesHA holds the gated automation's rows to HA's own
// trace/list: the same runs, under the config id, newest first, each with a
// trc: id, HA's trigger and HA's outcome.
func assertTraceLsMatchesHA(t *testing.T, rows []traceLsRow, ha []haapi.TraceSummary) {
	t.Helper()
	byRun := map[string]int{}
	for i, tr := range ha {
		byRun[tr.RunID] = i
	}
	blocked := 0
	for i, r := range rows {
		j, ok := byRun[r.RunID]
		if !ok {
			t.Errorf("row %d: run %s is not one HA stores for %s", i, r.RunID, oracleGatedConfigID)
			continue
		}
		tr := ha[j]
		if r.ItemID != oracleGatedConfigID {
			t.Errorf("run %s: item_id %q, want the config id HA files it under", r.RunID, r.ItemID)
		}
		if i > 0 && rows[i-1].Started < r.Started {
			t.Errorf("rows %d and %d are not newest first: %s before %s", i-1, i, rows[i-1].Started, r.Started)
		}
		if !strings.HasPrefix(r.ID, "trc:") {
			t.Errorf("run %s: id %q is not a trc: id", r.RunID, r.ID)
		}
		// ORACLE (D-400): HA's trace/list describes what triggered an
		// automation run, and the row passes it on.
		if tr.Trigger == "" || r.Trigger != tr.Trigger {
			t.Errorf("run %s: trigger %q, HA's trace/list says %q (want it non-empty and passed on)", r.RunID, r.Trigger, tr.Trigger)
		}
		if tr.Execution == haFailedConditions {
			blocked++
			if r.Result != haFailedConditions {
				t.Errorf("run %s: result %q, HA's script_execution is %s", r.RunID, r.Result, haFailedConditions)
			}
		}
	}
	if blocked == 0 || blocked == len(rows) {
		t.Errorf("precondition: the gated automation should hold both outcomes, %d of %d blocked", blocked, len(rows))
	}
}

// assertTraceLsScriptRuns holds the broken script's rows to HA's trace/list.
func assertTraceLsScriptRuns(t *testing.T, inst *hatest.Instance) {
	t.Helper()
	sha := oracleTracesFor(t, inst, "script", "oracle_script_broken")
	srows := traceLsJSON(t, inst.Dir(), "script.oracle_script_broken")
	if len(sha) == 0 || len(srows) != len(sha) {
		t.Fatalf("trace ls script.oracle_script_broken: %d rows, HA stores %d", len(srows), len(sha))
	}
	for _, r := range srows {
		if r.Result != "error" || r.Error == "" {
			t.Errorf("broken script run %s: result %q error %q, want error and HA's message", r.RunID, r.Result, r.Error)
		}
		if r.Trigger != "" {
			t.Errorf("script run %s: trigger %q, HA gives a script run none", r.RunID, r.Trigger)
		}
	}
	t.Logf("ORACLE: HA's trace/list trigger for a script run: %q", sha[0].Trigger)
}
