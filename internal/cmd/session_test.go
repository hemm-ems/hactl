package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/config"
)

// The unit tier calls run functions directly, on contexts no invocation made:
// it is the one caller allowed a detached session (D-394). Set here, in a test
// file, so the binary never has it.
func init() { detachedSessionsAllowed = true }

// failClosedSessions makes this test see what the binary sees: a context
// without a session gets an orphan session.
func failClosedSessions(t *testing.T) {
	t.Helper()
	detachedSessionsAllowed = false
	t.Cleanup(func() { detachedSessionsAllowed = true })
}

// TestLostSessionFailsClosed (D-394): in the binary, a policy check made on a
// context that carries no invocation session refuses — the write plan, the
// registry probe — and policyInEffect answers true, so a command builds its
// plan and has it refused instead of skipping to an unchecked write. Before,
// sessionOf handed such a context a detached session with no policy: a call
// site that lost its context previewed and wrote as though no profile were
// active.
func TestLostSessionFailsClosed(t *testing.T) {
	failClosedSessions(t)
	ctx := context.Background()
	plan := newWritePlan("create label")

	var w bytes.Buffer
	if _, err := checkWritePlan(ctx, &w, false, plan); err == nil ||
		!strings.Contains(err.Error(), "outside a command invocation") {
		t.Errorf("checkWritePlan without a session = %v, want the fail-closed refusal", err)
	}
	if _, err := checkWritePlan(ctx, &w, true, plan); err == nil {
		t.Error("a preview without a session passed its policy check")
	}
	if denied := checkProbePlan(ctx, plan); denied == nil {
		t.Error("checkProbePlan without a session allowed the probe")
	}
	if !policyInEffect(ctx) {
		t.Error("policyInEffect without a session says no policy is in effect")
	}
	if policySessionOf(ctx) != nil {
		t.Error("an orphan session invented a policy session")
	}

	// End to end, one command per kind of plan builder: a run function handed
	// a context without a session sends nothing — the orphan has no
	// configuration to give (no client is ever built from it), so the
	// commands whose builders would otherwise read "no profile" (ref replace's
	// plan, dash save's stored-config read, script run's service call, the
	// cached log read) refuse before anything is contacted.
	url, hits := countingHA(t)
	dir := policyInstance(t, url, "")
	dash := filepath.Join(t.TempDir(), "dash.json")
	if err := os.WriteFile(dash, []byte(`{"views":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	defer func(d, f string, lc, dc, sc bool) {
		flagDir, flagDashFile, flagLabelConfirm, flagDashConfirm, flagScriptConfirm = d, f, lc, dc, sc
	}(flagDir, flagDashFile, flagLabelConfirm, flagDashConfirm, flagScriptConfirm)
	flagDir, flagDashFile = dir, dash
	flagLabelConfirm, flagDashConfirm, flagScriptConfirm = true, true, true
	for name, run := range map[string]func() error{
		"label create --confirm": func() error { return runLabelCreate(ctx, &w, "Garden") },
		"ref replace --confirm": func() error {
			return refReplaceRun(ctx, &w, "light.old_name", "light.new_name", true, false, nil, false, nil)
		},
		"dash save --confirm":  func() error { return runDashSave(ctx, &w, "lovelace") },
		"script run --confirm": func() error { return runScriptRun(ctx, &w, "script.morning") },
		"log show":             func() error { return runLogShow(ctx, &w, "log:abc123") },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "outside a command invocation") {
			t.Errorf("%s without a session = %v, want the fail-closed refusal", name, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("commands without a session contacted Home Assistant %d times", hits.Load())
	}

	// A call site that lost its context below a run function that HAD its
	// configuration: the builders themselves refuse, or add nothing and leave
	// the refusal to the plan check — none reads the orphan as "no profile".
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	lost := withSession(ctx, &Session{dir: dir, orphan: true, cfg: cfg, cfgLoaded: true})
	if _, err := checkRefReplacePlan(lost, &w, nil, "light.old_name", "light.new_name", nil, nil, true); err == nil {
		t.Error("ref replace's plan check passed on an orphan session")
	}
	if _, _, err := storedDashboardConfig(lost, nil, "lovelace"); err == nil {
		t.Error("dash's stored-config read for a plan ran on an orphan session")
	}
	if err := checkCachedLogRead(lost); err == nil {
		t.Error("a cached log entry printed on an orphan session")
	}
	if _, err := checkWritePlan(lost, &w, false, newWritePlan("run script").addScriptRun(lost, "script.morning")); err == nil {
		t.Error("script run's plan passed on an orphan session")
	}
	if !policyInEffect(lost) {
		t.Error("the plan gates of dash save, dash replace, ent rename and ref replace read an orphan as no profile")
	}

	// The unit tier's detached session is unchanged: no policy, no refusal.
	detachedSessionsAllowed = true
	if _, err := checkWritePlan(ctx, &w, true, plan); err != nil {
		t.Errorf("a detached session in the unit tier refused: %v", err)
	}
}
