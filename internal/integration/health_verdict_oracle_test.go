//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/hatest"
)

// TestOracleHealthSafeModeReachesTheExitCode — D-384 / H-24: `health` is a
// yes/no question ("is this instance healthy?"), so the answer reaches the
// exit code. Before D-384 an instance that HA itself had started in safe mode
// printed "WARNING: SAFE MODE ACTIVE" and exited 0, and a caller branching on
// the exit code read it as healthy.
//
// The oracle half asks HA, not hactl: one fixture carries HA's own `safe-mode`
// marker file, the other a core-config error (recovery mode), and /api/config
// must report the mode — if a future HA stops entering it, the test fails on
// its premise rather than passing on an instance that was never in it.
func TestOracleHealthSafeModeReachesTheExitCode(t *testing.T) {
	for _, tc := range []struct{ fixture, key, warning string }{
		{"safemode", "safe_mode", "WARNING: SAFE MODE ACTIVE"},
		{"recoverymode", "recovery_mode", "WARNING: RECOVERY MODE ACTIVE"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			assertHealthModeVerdict(t, tc.fixture, tc.key, tc.warning)
		})
	}
}

// assertHealthModeVerdict starts the fixture, asks HA whether /api/config
// reports key true (the premise), then requires health to print warning and
// exit 1, and its --json to list key in problems.
func assertHealthModeVerdict(t *testing.T, fixture, key, warning string) {
	t.Helper()
	inst := hatest.Start(t, hatest.WithFixture(fixture))
	waitForRunning(t, inst)

	raw, err := haapi.New(inst.URL(), inst.Token()).GetConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if decodeErr := json.Unmarshal(raw, &cfg); decodeErr != nil {
		t.Fatalf("/api/config: %v\n%s", decodeErr, raw)
	}
	if on, _ := cfg[key].(bool); !on {
		t.Fatalf("premise: HA does not report %s: true for fixture %s; /api/config:\n%s", key, fixture, raw)
	}

	// Text: the report is printed whole (D-33), then the verdict is exit 1.
	out, err := runHactlDirErr(t, inst.Dir(), "health")
	if err == nil {
		t.Fatalf("health exited 0 on an instance HA reports with %s:\n%s", key, out)
	}
	if code := healthExitCode(err); code != 1 {
		t.Errorf("health with %s: exit %d, want 1", key, code)
	}
	if !strings.Contains(out, warning) {
		t.Errorf("health with %s did not print %q before the verdict:\n%s", key, warning, out)
	}

	// --json: one document, and it names the problem the exit code stands for.
	out, err = runHactlDirErr(t, inst.Dir(), "health", "--json")
	if healthExitCode(err) != 1 {
		t.Errorf("health --json with %s: exit %d, want 1", key, healthExitCode(err))
	}
	var report map[string]any
	if decodeErr := json.Unmarshal([]byte(out), &report); decodeErr != nil {
		t.Fatalf("health --json is not one JSON document: %v\n%s", decodeErr, out)
	}
	problems, _ := report["problems"].([]any)
	if on, _ := report[key].(bool); !on || !slices.Contains(problems, any(key)) {
		t.Errorf("health --json: %s=%v problems=%v, want true and [%s]", key, report[key], problems, key)
	}
}

// healthExitCode is the process exit code main derives from err.
func healthExitCode(err error) int {
	if err == nil {
		return 0
	}
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) {
		return ec.ExitCode()
	}
	return 1
}
