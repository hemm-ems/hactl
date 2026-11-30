package cmd

import (
	"net/http"
	"strings"
	"testing"
)

// D-311: the companion validates every config write the same way since
// v2026.11.4 (its C-6, D-9: check_config before and after, positions masked,
// lines counted), and hactl renders its two refusals as what they are. The
// messages below are the companion's own, as its _report_before and
// _validate_change word them, wrapped in its error envelope.
const (
	rmAddsProblems = "Config validation failed: removing packages/limits.yaml adds: " +
		"Invalid config for 'input_number' at packages/x.yaml, line N: required key 'max' not provided. " +
		"Moved back; nothing is in the trash."
	rmUnavailableBefore = "Config validation could not run: Home Assistant is not running. Nothing was moved."
	rmUnavailableAfter  = "Config validation could not run: check_config timed out. Moved back; nothing is in the trash."
)

// TestConfirmedConfigRmValidationRefusalsSayNothingChanged — a confirmed
// move the companion refused for its validation says what is true: a 400
// names the lines it added and that the path was moved back, a 503 before or
// after the move that nothing changed, and neither says the move may have
// happened (that hedge is D-269's, for a 5xx that leaves it open). A 400
// listing many lines reaches the caller whole, the companion's undo note
// included (#224, D-330); one over the client's 8 KiB cap loses that note to
// the cut and still says it was moved back (D-311, kept). A 500 keeps the
// hedge: the undo itself failed.
func TestConfirmedConfigRmValidationRefusalsSayNothingChanged(t *testing.T) {
	problems := func(n int) string {
		return strings.TrimSuffix(strings.Repeat("Invalid config for 'template' at packages/x.yaml, line N: required key 'state' not provided; ", n), "; ")
	}
	long := "Config validation failed: removing packages/long.yaml adds: " + problems(40) + ". Moved back; nothing is in the trash."
	runaway := "Config validation failed: removing packages/runaway.yaml adds: " + problems(200) + ". Moved back; nothing is in the trash."
	r := newRmRig(t, map[string]rmAnswer{
		"packages/limits.yaml":  {kind: "file", moved: []string{"packages/limits.yaml"}, loaded: true, moveStatus: http.StatusBadRequest, moveBody: rmAddsProblems},
		"packages/long.yaml":    {kind: "file", moved: []string{"packages/long.yaml"}, loaded: true, moveStatus: http.StatusBadRequest, moveBody: long},
		"packages/runaway.yaml": {kind: "file", moved: []string{"packages/runaway.yaml"}, loaded: true, moveStatus: http.StatusBadRequest, moveBody: runaway},
		"packages/before.yaml":  {kind: "file", moved: []string{"packages/before.yaml"}, loaded: true, moveStatus: http.StatusServiceUnavailable, moveBody: rmUnavailableBefore},
		"packages/after.yaml":   {kind: "file", moved: []string{"packages/after.yaml"}, loaded: true, moveStatus: http.StatusServiceUnavailable, moveBody: rmUnavailableAfter},
		"packages/stuck.yaml": {kind: "file", moved: []string{"packages/stuck.yaml"}, loaded: true, moveStatus: http.StatusInternalServerError,
			moveBody: "Config validation failed after the move, and moving it back failed too (EACCES: Permission denied); the path is in /config/.hactl_backups/trash/20261129T120000Z"},
	})
	for _, tc := range []struct{ path, want, hedge string }{
		{"packages/limits.yaml", "400 Bad Request: " + rmAddsProblems + " — moved back: packages/limits.yaml is where it was and nothing is in the trash", ""},
		{"packages/long.yaml", "400 Bad Request: " + long + " — moved back: packages/long.yaml is where it was and nothing is in the trash", ""},
		{"packages/runaway.yaml", " bytes cut) — moved back: packages/runaway.yaml is where it was and nothing is in the trash", ""},
		{"packages/before.yaml", "503 Service Unavailable: " + rmUnavailableBefore + " — nothing changed: packages/before.yaml is where it was and nothing is in the trash", ""},
		{"packages/after.yaml", "503 Service Unavailable: " + rmUnavailableAfter + " — nothing changed: packages/after.yaml is where it was and nothing is in the trash", ""},
		{"packages/stuck.yaml", "500 Internal Server Error: Config validation failed after the move", "the move may have happened"},
	} {
		out, err := runPolicyCLI(t, r.ts.dir, "config", "rm", tc.path, "--confirm")
		if err == nil || cliExitCode(err) == 0 {
			t.Errorf("%s: exit 0, want the refusal\n%s", tc.path, out)
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, tc.want) || strings.Contains(msg, `"error"`) {
			t.Errorf("%s: error %q, want it to carry %q", tc.path, msg, tc.want)
		}
		if hedged := strings.Contains(msg, "may have happened"); hedged != (tc.hedge != "") {
			t.Errorf("%s: error %q: hedge %v, want %v", tc.path, msg, hedged, tc.hedge != "")
		}
	}
	if n := len(r.moves()); n != 6 {
		t.Errorf("moves = %q, want each sent once (D-269)", r.moves())
	}
}

// TestConfigRmValidatedMeansNoLineAdded — `validated: yes` says what the
// companion's check proves (D-311): the move added no error or warning line
// to check_config's report, not that the configuration has none.
func TestConfigRmValidatedMeansNoLineAdded(t *testing.T) {
	r := newRmRig(t, map[string]rmAnswer{
		"packages/ok.yaml": {kind: "file", moved: []string{"packages/ok.yaml"}, bytes: 4, loaded: true},
	})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "rm", "packages/ok.yaml", "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := "validated: yes — the move added no error or warning line to check_config's report (problems already there may remain)"; !strings.Contains(out, want) {
		t.Errorf("result lacks %q:\n%s", want, out)
	}
	out, err = runPolicyCLI(t, r.ts.dir, "config", "rm", "packages/ok.yaml")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := "validation: check_config before and after the move — a new error or warning line moves it back"; !strings.Contains(out, want) {
		t.Errorf("preview lacks %q:\n%s", want, out)
	}
}

// TestTrashRestoreValidatedMeansNoLineAdded — the restore's `validated: yes`
// reads the same (D-311).
func TestTrashRestoreValidatedMeansNoLineAdded(t *testing.T) {
	r := newTrashRig(t, map[string]trashAnswer{
		trashA: {path: "packages/x.yaml", kind: "file", restored: []string{"packages/x.yaml"}, bytes: 3, loaded: true},
	})
	out, err := runPolicyCLI(t, r.ts.dir, "config", "trash", "restore", trashA, "--confirm")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if want := "validated: yes — the restore added no error or warning line to check_config's report (problems already there may remain)"; !strings.Contains(out, want) {
		t.Errorf("result lacks %q:\n%s", want, out)
	}
}
