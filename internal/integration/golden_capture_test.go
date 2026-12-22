//go:build integration

package integration

import "testing"

// Golden-file tests capture hactl output and compare against committed snapshots.
// Run with HACTL_UPDATE_GOLDEN=1 to regenerate golden files after intentional format changes.

// TestGoldenHealth's snapshot changed with WP8 (#75): the companion line used to
// print the bare reason code, `companion=not found (protocol_mismatch)`, while
// formatCompanionStatusLine — written to turn exactly that code into a next
// step — was called by nothing but its own unit tests. The rig is HA Container,
// so the line it produces here is the remediation for having no Supervisor. The
// machine contract is unchanged: `health --json` still carries the reason code
// in `companion_status`.
func TestGoldenHealth(t *testing.T) {
	out := runHactl(t, "health")
	assertGolden(t, "health", out)
}

func TestGoldenAutoLs(t *testing.T) {
	out := runHactl(t, "auto", "ls")
	assertGolden(t, "auto_ls", out)
}

func TestGoldenEntLs(t *testing.T) {
	// Use a narrow pattern to get deterministic output
	out := runHactl(t, "ent", "ls", "--pattern", "sun.*")
	assertGolden(t, sunGolden(t, "ent_ls_sun"), out)
}

func TestGoldenIssues(t *testing.T) {
	name := "issues"
	if ignoreAlertIssues(t) {
		name = "issues_ignored" // the same empty list, plus the --all hint
	}
	out := runHactl(t, "issues")
	assertGolden(t, name, out)
}

// ignoreAlertIssues dismisses the issues homeassistant_alerts raised. That
// integration, part of default_config, turns the notices Home Assistant
// publishes online into repairs, so whether a fresh instance has any depends
// on the day: an alert about orjson made 2026.11 fail this golden on
// 2026-12-14 with nothing changed here. `issues` hides what HA marks ignored.
// Every other domain's issue still reaches the golden. It reports whether there
// is an ignored alert, because `issues` then says that it hides something.
func ignoreAlertIssues(t *testing.T) bool {
	t.Helper()
	const alerts = "homeassistant_alerts"
	ws := dialRawWS(t, ha.URL(), ha.Token())
	found := false
	for _, row := range runHactlJSON[[]map[string]any](t, "issues", "--all") {
		if row["domain"] != alerts {
			continue
		}
		found = true
		ws.mustSucceed(t, map[string]any{
			"type":     "repairs/ignore_issue",
			"domain":   alerts,
			"issue_id": row["issue_id"],
			"ignore":   true,
		})
	}
	return found
}

func TestGoldenCacheStatus(t *testing.T) {
	// The golden is the status of an empty cache. Earlier tests share this
	// instance and sync its cache, so it is emptied here rather than relying
	// on the test that happens to run before (TestCacheClearAndStatus).
	runHactl(t, "cache", "clear")
	out := runHactl(t, "cache", "status")
	assertGolden(t, "cache_status", out)
}

func TestGoldenVersion(t *testing.T) {
	out := runHactl(t, "version")
	assertGolden(t, "version", out)
}

func TestGoldenScriptLs(t *testing.T) {
	out := runHactl(t, "script", "ls")
	assertGolden(t, "script_ls", out)
}

func TestGoldenScriptLsPatternKino(t *testing.T) {
	out := runHactl(t, "script", "ls", "--pattern", "kino")
	assertGolden(t, "script_ls_kino", out)
}

func TestGoldenEntLsDomainSun(t *testing.T) {
	out := runHactl(t, "ent", "ls", "--domain", "sun")
	assertGolden(t, sunGolden(t, "ent_ls_domain_sun"), out)
}

// sunGolden names the snapshot for the running Home Assistant. From 2027.1
// sun.sun has a unique id and so a registry row, which gives it a platform;
// before that the cell is blank.
func sunGolden(t *testing.T, name string) string {
	t.Helper()
	if haAtLeast(t, ha, 2027, 1) {
		return name + "_2027_1"
	}
	return name
}
