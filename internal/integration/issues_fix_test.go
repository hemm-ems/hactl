//go:build integration

package integration

import (
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/hatest"
)

var (
	repairsHA   *hatest.Instance
	repairsOnce sync.Once
)

func getRepairsHA(t *testing.T) *hatest.Instance {
	t.Helper()
	repairsOnce.Do(func() {
		repairsHA = hatest.StartShared(t, hatest.WithFixture("repairs"))
		waitForRunning(t, repairsHA)
	})
	if repairsHA == nil {
		t.Fatal("repairs HA instance unavailable")
	}
	return repairsHA
}

// TestIssuesFixRoundTrip runs a plain fix and reads the registry back from
// Home Assistant (H-12): the preview changes nothing, --confirm closes the
// issue, and a fix Home Assistant refuses at run time is a failure.
func TestIssuesFixRoundTrip(t *testing.T) {
	inst := getRepairsHA(t)
	dir := inst.Dir()
	ws := dialRawWS(t, inst.URL(), inst.Token())

	assertContains(t, runHactlDir(t, dir, "issues", "fix", "out_of_blinker_fluid"), "blinker fluid has been refilled")
	if repairIssues(t, ws)["out_of_blinker_fluid"] == nil {
		t.Fatal("the preview fixed the issue")
	}
	assertContains(t, runHactlDir(t, dir, "issues", "fix", "out_of_blinker_fluid", "--confirm"), "fixed kitchen_sink/out_of_blinker_fluid")
	if i := repairIssues(t, ws)["out_of_blinker_fluid"]; i != nil {
		t.Errorf("still listed after the fix: %v", i)
	}

	_, err := runHactlDirErr(t, dir, "issues", "fix", "cold_tea", "--confirm")
	if err == nil || !strings.Contains(err.Error(), "Cannot reheat the tea at this time") {
		t.Errorf("cold_tea: err = %v, want Home Assistant's reason", err)
	}
	for _, args := range [][]string{{"issues", "fix", "unfixable_problem"}, {"issues", "fix", "unfixable_problem", "--confirm"}} {
		if _, err := runHactlDirErr(t, dir, args...); err == nil || !strings.Contains(err.Error(), "offers no fix") {
			t.Errorf("%v: err = %v, want a refusal", args, err)
		}
	}
}

// TestIssuesFixMenu drives the fix whose menu option is the write itself: a
// config entry of an integration that no longer exists (D-406).
func TestIssuesFixMenu(t *testing.T) {
	inst := getRepairsHA(t)
	dir := inst.Dir()
	ws := dialRawWS(t, inst.URL(), inst.Token())
	hasEntry := func(domain string) bool {
		_, b := ddRequest(t, inst, http.MethodGet, "/api/config/config_entries/entry", nil)
		return strings.Contains(b, `"domain":"`+domain+`"`)
	}
	// Home Assistant raises the issue when it sets the entry up again.
	for _, id := range []string{"DROP", "KEEP"} {
		if code, b := ddRequest(t, inst, http.MethodPost, "/api/config/config_entries/entry/01JGHOST00000000000000"+id+"/reload", nil); code != http.StatusOK {
			t.Fatalf("reloading the ghost entry: HTTP %d %s", code, b)
		}
	}
	const drop, keep = "integration_not_found.ghost_drop", "integration_not_found.ghost_keep"
	if is := repairIssues(t, ws); is[drop] == nil || is[keep] == nil {
		t.Fatalf("Home Assistant raised no integration_not_found: %v", is)
	}

	for _, args := range [][]string{{"issues", "fix", drop}, {"issues", "fix", drop, "--confirm"}} {
		_, err := runHactlDirErr(t, dir, args...)
		if err == nil || !strings.Contains(err.Error(), "--option confirm  (Remove previous configurations)") || !strings.Contains(err.Error(), "--option ignore") {
			t.Errorf("%v: err = %v, want a refusal listing the options", args, err)
		}
	}
	assertContains(t, runHactlDir(t, dir, "issues", "fix", drop, "--option", "confirm"), "Remove previous configurations")
	if !hasEntry("ghost_drop") {
		t.Fatal("a preview or a refusal removed the config entry")
	}

	assertContains(t, runHactlDir(t, dir, "issues", "fix", keep, "--option", "ignore", "--confirm"), "ignored homeassistant/"+keep)
	if i := repairIssues(t, ws)[keep]; i == nil || i["ignored"] != true || !hasEntry("ghost_keep") {
		t.Errorf("after --option ignore: issue %v, entry kept %v", i, hasEntry("ghost_keep"))
	}
	assertContains(t, runHactlDir(t, dir, "issues", "fix", drop, "--option", "confirm", "--confirm"), "fixed homeassistant/"+drop)
	if repairIssues(t, ws)[drop] != nil || hasEntry("ghost_drop") {
		t.Error("the fix left the issue or the config entry behind")
	}
}

// TestIssuesIgnoreRoundTrip hides an issue without a fix and shows it again,
// read back from Home Assistant.
func TestIssuesIgnoreRoundTrip(t *testing.T) {
	inst := getRepairsHA(t)
	dir := inst.Dir()
	ws := dialRawWS(t, inst.URL(), inst.Token())
	ignored := func() any { return repairIssues(t, ws)["transmogrifier_deprecated"]["ignored"] }

	runHactlDir(t, dir, "issues", "ignore", "transmogrifier_deprecated")
	if ignored() != false {
		t.Fatal("the preview ignored the issue")
	}
	runHactlDir(t, dir, "issues", "ignore", "transmogrifier_deprecated", "--confirm")
	if ignored() != true {
		t.Fatal("--confirm did not ignore the issue")
	}
	assertNotContains(t, runHactlDir(t, dir, "issues", "--top", "0"), "transmogrifier_deprecated")
	runHactlDir(t, dir, "issues", "ignore", "transmogrifier_deprecated", "--clear", "--confirm")
	if ignored() != false {
		t.Error("--clear left the issue ignored")
	}
}
