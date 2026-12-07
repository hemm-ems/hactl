package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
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

	// End to end: a confirmed write whose run function was handed a context
	// without a session sends nothing.
	url, hits := countingHA(t)
	dir := policyInstance(t, url, "")
	defer func(d string, c bool) { flagDir, flagLabelConfirm = d, c }(flagDir, flagLabelConfirm)
	flagDir, flagLabelConfirm = dir, true
	if err := runLabelCreate(ctx, &w, "Garden"); err == nil {
		t.Error("label create --confirm without a session succeeded")
	}
	if hits.Load() != 0 {
		t.Errorf("label create --confirm without a session contacted Home Assistant %d times", hits.Load())
	}

	// The unit tier's detached session is unchanged: no policy, no refusal.
	detachedSessionsAllowed = true
	if _, err := checkWritePlan(ctx, &w, true, plan); err != nil {
		t.Errorf("a detached session in the unit tier refused: %v", err)
	}
}
