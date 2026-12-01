package cmd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/manual"
)

func TestShouldInject(t *testing.T) {
	cases := []struct {
		name                 string
		mode                 manual.Mode
		stdoutTTY, stderrTTY bool
		top                  string
		bare                 bool
		want                 bool
	}{
		{"agent run, family cmd", manual.ModeProgressive, false, false, "health", false, true},
		{"agent run, full mode", manual.ModeFull, false, false, "health", false, true},
		{"agent run, unknown cmd (core only)", manual.ModeProgressive, false, false, "", false, true},
		{"mode off", manual.ModeOff, false, false, "health", false, false},
		{"human at terminal", manual.ModeProgressive, true, true, "health", false, false},
		{"human piping stdout, stderr on TTY", manual.ModeProgressive, false, true, "ent", false, false},
		{"stdout TTY, stderr redirected", manual.ModeProgressive, true, false, "ent", false, false},
		{"bare hactl (help screen)", manual.ModeProgressive, false, false, "", true, false},
		{"rtfm exempt from injection", manual.ModeProgressive, false, false, "rtfm", false, false},
		{"mcp exempt", manual.ModeProgressive, false, false, "mcp", false, false},
		{"setup exempt", manual.ModeProgressive, false, false, "setup", false, false},
		{"version exempt", manual.ModeProgressive, false, false, "version", false, false},
		{"completion machinery exempt", manual.ModeProgressive, false, false, "__complete", false, false},
	}
	for _, tc := range cases {
		if got := shouldInject(tc.mode, tc.stdoutTTY, tc.stderrTTY, tc.top, tc.bare); got != tc.want {
			t.Errorf("%s: shouldInject = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestManualDeliveryIsNotDecidedByOutputFormat is the case the table above used
// to hold the opposite of. The two rows it replaces asserted that `--json`
// suppresses delivery; on a real instance that meant an agent reading only
// structured output — the caller this manual is written for — received nothing,
// while the write path delivered under the same flag (#50).
//
// It is written against the SHAPE of the invocation rather than against a
// command, because that is what the rule is about: the same gate answers the
// same way whatever `--json` says.
func TestManualDeliveryIsNotDecidedByOutputFormat(t *testing.T) {
	for _, top := range []string{"health", "device", "ent", ""} {
		want := shouldInject(manual.ModeProgressive, false, false, top, false)
		if !want {
			t.Fatalf("agent-shaped %q does not receive the manual at all — the premise of this test is gone", top)
		}
		// The flag lives in package state, not in the gate's arguments: that is
		// the fix. Setting it must change nothing here.
		setFlagForTest(t, &flagJSON, true)
		if got := shouldInject(manual.ModeProgressive, false, false, top, false); got != want {
			t.Errorf("--json changed delivery for %q: %v, want %v", top, got, want)
		}
	}
}

func TestTopCommandName(t *testing.T) {
	cases := map[string]string{
		"ent ls":     "ent",
		"auto show":  "auto",
		"trace show": "trace",
		"health":     "health",
		"cache":      "cache",
	}
	for args, want := range cases {
		c, _, err := rootCmd.Find(strings.Fields(args))
		if err != nil {
			t.Fatalf("Find(%s): %v", args, err)
		}
		if got := topCommandName(c); got != want {
			t.Errorf("topCommandName(%s) = %q, want %q", args, got, want)
		}
	}
	if got := topCommandName(rootCmd); got != "" {
		t.Errorf("topCommandName(root) = %q, want empty", got)
	}
	if got := topCommandName(nil); got != "" {
		t.Errorf("topCommandName(nil) = %q, want empty", got)
	}
}

// executeCapture runs Execute() the way the real CLI does (args from
// os.Args), with both streams swapped for pipes so the injection hook sees an
// agent-shaped invocation.
//
// Both pipes are drained by goroutines while the command runs, not read
// afterwards. A pipe holds 64 KiB, and `hactl rtfm` prints the whole manual:
// this helper worked for as long as that document stayed under the buffer and
// deadlocked the moment a manual edit pushed it from 65 261 to 67 380 bytes —
// the command blocked in os.File.Write with its only reader waiting for the
// command to return. Nothing about the product was wrong (a real consumer of
// stdout reads while the process writes); the harness had a size limit nobody
// had written down.
func executeCapture(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	// Other tests leak cobra state (SetArgs, --dir flag values); start clean.
	resetSubcommandFlags()
	flagDir = ""
	oldArgs := os.Args
	os.Args = append([]string{"hactl"}, args...) // read by maybeInjectManual
	rootCmd.SetArgs(args)
	oldOut, oldErr := os.Stdout, os.Stderr
	rOut, wOut, _ := os.Pipe()
	rErr, wErr, _ := os.Pipe()
	os.Stdout, os.Stderr = wOut, wErr
	defer func() {
		os.Args = oldArgs
		rootCmd.SetArgs(nil)
		os.Stdout, os.Stderr = oldOut, oldErr
		resetSubcommandFlags()
	}()

	outC, errC := drainPipe(rOut), drainPipe(rErr)

	err = Execute()

	_ = wOut.Close()
	_ = wErr.Close()
	return <-outC, <-errC, err
}

// drainPipe reads a pipe to EOF in the background and delivers the whole of it
// on the returned channel.
func drainPipe(r *os.File) <-chan string {
	out := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	return out
}

func setupInjectEnv(t *testing.T, session string) {
	t.Helper()
	dir := t.TempDir()
	// Offline instance: cache status never talks to HA, auto ls fails fast.
	env := "HA_URL=http://127.0.0.1:1\nHA_TOKEN=test-token\n"
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HACTL_DIR", dir)
	t.Setenv("HACTL_SESSION", session)
	t.Setenv("HACTL_MANUAL_MODE", "progressive")

	old := isTerminal
	isTerminal = func(*os.File) bool { return false }
	t.Cleanup(func() { isTerminal = old })
}

func TestExecute_InjectsOnStderrOnceThenSilent(t *testing.T) {
	setupInjectEnv(t, "e2e-once")

	out1, err1, execErr := executeCapture(t, "cache", "status")
	if execErr != nil {
		t.Fatalf("cache status: %v", execErr)
	}
	for _, want := range []string{
		"[hactl manual core", "## Quick routing",
		"'cache' family how-to", "### Cache & version",
		"=== RESULT of hactl cache status ===",
	} {
		if !strings.Contains(err1, want) {
			t.Errorf("first stderr missing %q", want)
		}
	}
	if !strings.Contains(out1, "traces:") {
		t.Errorf("stdout should carry normal output, got %.80q", out1)
	}
	if strings.Contains(out1, "[hactl manual") {
		t.Error("manual text leaked into stdout")
	}

	out2, err2, execErr := executeCapture(t, "cache", "status")
	if execErr != nil {
		t.Fatalf("second cache status: %v", execErr)
	}
	if err2 != "" {
		t.Errorf("second run stderr should be empty, got %.120q", err2)
	}
	// stdout is untouched by injection on both runs (cache db sizes may
	// drift between runs, so no byte comparison).
	if !strings.Contains(out2, "traces:") || strings.Contains(out2, "[hactl manual") {
		t.Errorf("second stdout should be normal output, got %.80q", out2)
	}
}

func TestExecute_InjectsFamilyOnErrorToo(t *testing.T) {
	setupInjectEnv(t, "e2e-error")

	_, errOut, execErr := executeCapture(t, "auto", "ls")
	if execErr == nil {
		t.Fatal("auto ls against a closed port should error")
	}
	// Cold-start help matters most on failures: manual precedes the error.
	// The family is named by every command it covers (manual.FamilyLabel), so
	// this expectation is derived rather than typed — an alias added to the
	// family must not need this literal edited to stay true.
	autoNote := "'" + manual.FamilyLabel("auto") + "' family how-to"
	for _, want := range []string{"[hactl manual core", autoNote, "=== RESULT of hactl auto ls ==="} {
		if !strings.Contains(errOut, want) {
			t.Errorf("error-path stderr missing %q", want)
		}
	}
	if idx := strings.Index(errOut, "=== RESULT"); idx >= 0 {
		if !strings.Contains(errOut[idx:], "connect") && !strings.Contains(errOut[idx:], "refused") && !strings.Contains(errOut[idx:], "error") {
			t.Logf("note: error text after marker: %.120q", errOut[idx:])
		}
	}
}

func TestExecute_RtfmMarksState(t *testing.T) {
	setupInjectEnv(t, "e2e-rtfm")

	// Full rtfm marks everything delivered for the session…
	if _, _, err := executeCapture(t, "rtfm"); err != nil {
		t.Fatalf("rtfm: %v", err)
	}
	_, errOut, err := executeCapture(t, "cache", "status")
	if err != nil {
		t.Fatalf("cache status: %v", err)
	}
	if errOut != "" {
		t.Errorf("after full rtfm nothing should inject, got %.120q", errOut)
	}
}

func TestExecute_RtfmCoreMarksCoreOnly(t *testing.T) {
	setupInjectEnv(t, "e2e-rtfm-core")

	if _, _, err := executeCapture(t, "rtfm", "--core"); err != nil {
		t.Fatalf("rtfm --core: %v", err)
	}
	_, errOut, err := executeCapture(t, "cache", "status")
	if err != nil {
		t.Fatalf("cache status: %v", err)
	}
	if strings.Contains(errOut, "[hactl manual core") {
		t.Error("core was shown by rtfm --core; must not re-deliver")
	}
	if !strings.Contains(errOut, "'cache' family how-to") {
		t.Errorf("family how-to still due after rtfm --core, got %.120q", errOut)
	}
}

func TestExecute_ModeOffSilent(t *testing.T) {
	setupInjectEnv(t, "e2e-off")
	t.Setenv("HACTL_MANUAL_MODE", "off")

	_, errOut, err := executeCapture(t, "cache", "status")
	if err != nil {
		t.Fatalf("cache status: %v", err)
	}
	if errOut != "" {
		t.Errorf("mode off must not inject, got %.120q", errOut)
	}
}

func TestExecute_FullModeWholeManualOnce(t *testing.T) {
	setupInjectEnv(t, "e2e-full")
	t.Setenv("HACTL_MANUAL_MODE", "full")

	_, err1, execErr := executeCapture(t, "cache", "status")
	if execErr != nil {
		t.Fatalf("cache status: %v", execErr)
	}
	if !strings.Contains(err1, "## MCP server") || !strings.HasPrefix(err1, manual.FullNote) {
		t.Errorf("full mode should deliver the whole manual, got %.80q", err1)
	}
	_, err2, execErr := executeCapture(t, "health")
	if execErr == nil {
		t.Log("health unexpectedly succeeded offline (fine for this test)")
	}
	if strings.Contains(err2, "[hactl manual") {
		t.Errorf("full manual must deliver once, got %.120q", err2)
	}
}

// TestExecute_FailingFirstOfFamilyLeadsWithTheError is #253 (D-345 (a)): the
// first command of a family delivers its how-to, and when that command FAILS
// the error used to be the last line, after hundreds of lines of manual. An
// agent reading the head of the output took the manual for the answer.
//
// The head of stderr is now the error, one line, saying the manual follows;
// the full error still follows the RESULT marker, where a caller that matches
// on it already looks.
func TestExecute_FailingFirstOfFamilyLeadsWithTheError(t *testing.T) {
	setupInjectEnv(t, "e2e-error-first")

	_, errOut, execErr := executeCapture(t, "auto", "ls")
	if execErr == nil {
		t.Fatal("auto ls against a closed port should error")
	}
	want := "error: " + firstLine(execErr.Error()) + " (manual follows)"
	if got := firstLine(errOut); got != want {
		t.Errorf("first stderr line = %q, want %q", got, want)
	}
	manualAt := strings.Index(errOut, "[hactl manual core")
	markerAt := strings.Index(errOut, "=== RESULT of hactl auto ls ===")
	if manualAt < 0 || markerAt < manualAt {
		t.Fatalf("the manual and the marker must still follow the lead line, got %.300q", errOut)
	}
	if !strings.Contains(errOut[markerAt:], execErr.Error()) {
		t.Errorf("the full error must still follow the marker, got %.300q", errOut[markerAt:])
	}
}

// TestExecute_UnknownFlagOnFirstOfFamilyLeadsWithTheError is the live shape of
// #253: a usage error. Cobra rejects the flag before any hook of the command
// runs, so this proves the error-first line does not depend on the command
// getting as far as its own code.
func TestExecute_UnknownFlagOnFirstOfFamilyLeadsWithTheError(t *testing.T) {
	setupInjectEnv(t, "e2e-error-first-flag")

	stdout, errOut, execErr := executeCapture(t, "helper", "delete", "--bogus", "x")
	if execErr == nil {
		t.Fatal("an unknown flag must be refused")
	}
	if got, want := firstLine(errOut), "error: unknown flag: --bogus (manual follows)"; got != want {
		t.Errorf("first stderr line = %q, want %q", got, want)
	}
	if !strings.Contains(errOut, "'"+manual.FamilyLabel("helper")+"' family how-to") {
		t.Errorf("the helper how-to must still be delivered, got %.200q", errOut)
	}
	if stdout != "" {
		t.Errorf("a refused flag writes nothing to stdout, got %.80q", stdout)
	}

	// The second command of the family delivers nothing, so it has nothing to
	// lead: its stderr is the error alone, exactly as before.
	_, errOut2, _ := executeCapture(t, "helper", "delete", "--bogus", "x")
	if strings.Contains(errOut2, "(manual follows)") || strings.Contains(errOut2, "[hactl manual") {
		t.Errorf("no manual is delivered the second time, so no lead line either, got %.200q", errOut2)
	}
}

// TestExecute_SucceedingFirstOfFamilyIsUnchanged is the other half of D-345
// (a): a command that succeeds delivers exactly what it delivered before — the
// manual first, nothing in front of it.
func TestExecute_SucceedingFirstOfFamilyIsUnchanged(t *testing.T) {
	setupInjectEnv(t, "e2e-success-unchanged")

	_, errOut, execErr := executeCapture(t, "cache", "status")
	if execErr != nil {
		t.Fatalf("cache status: %v", execErr)
	}
	if !strings.HasPrefix(errOut, "[hactl manual core") {
		t.Errorf("a successful first command starts with the manual, got %.120q", errOut)
	}
	if strings.Contains(errOut, "(manual follows)") {
		t.Errorf("a successful command has no error to lead with, got %.200q", errOut)
	}
}

// TestErrorLeadIsOneLine: a refusal that adds lines (a suggestion, an address)
// leads with its first line only — the lead is a summary, and the rest stays
// after the marker.
func TestErrorLeadIsOneLine(t *testing.T) {
	if got := errorLead(nil); got != "" {
		t.Errorf("errorLead(nil) = %q, want empty", got)
	}
	err := &flagContractError{"unknown flag: --tpo\ndid you mean --top?"}
	if got, want := errorLead(err), "error: unknown flag: --tpo (manual follows)\n\n"; got != want {
		t.Errorf("errorLead = %q, want %q", got, want)
	}
}
