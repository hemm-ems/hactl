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
// The oracle half asks HA, not hactl: the fixture carries HA's own `safe-mode`
// marker file, and /api/config must say `safe_mode: true` — if a future HA
// stops honouring the marker the test fails on its premise rather than passing
// on an instance that was never in safe mode.
func TestOracleHealthSafeModeReachesTheExitCode(t *testing.T) {
	inst := hatest.Start(t, hatest.WithFixture("safemode"))
	waitForRunning(t, inst)

	raw, err := haapi.New(inst.URL(), inst.Token()).GetConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		SafeMode *bool `json:"safe_mode"`
	}
	if decodeErr := json.Unmarshal(raw, &cfg); decodeErr != nil {
		t.Fatalf("/api/config: %v\n%s", decodeErr, raw)
	}
	if cfg.SafeMode == nil || !*cfg.SafeMode {
		t.Fatalf("premise: HA did not start in safe mode from the fixture's marker file; /api/config:\n%s", raw)
	}

	// Text: the report is printed whole (D-33), then the verdict is exit 1.
	out, err := runHactlDirErr(t, inst.Dir(), "health")
	if err == nil {
		t.Fatalf("health exited 0 on an instance HA reports in safe mode:\n%s", out)
	}
	if code := healthExitCode(err); code != 1 {
		t.Errorf("health in safe mode: exit %d, want 1", code)
	}
	if !strings.Contains(out, "WARNING: SAFE MODE ACTIVE") {
		t.Errorf("health in safe mode did not print its report before the verdict:\n%s", out)
	}

	// --json: one document, and it names the problem the exit code stands for.
	out, err = runHactlDirErr(t, inst.Dir(), "health", "--json")
	if healthExitCode(err) != 1 {
		t.Errorf("health --json in safe mode: exit %d, want 1", healthExitCode(err))
	}
	var report struct {
		SafeMode bool     `json:"safe_mode"`
		Problems []string `json:"problems"`
	}
	if decodeErr := json.Unmarshal([]byte(out), &report); decodeErr != nil {
		t.Fatalf("health --json is not one JSON document: %v\n%s", decodeErr, out)
	}
	if !report.SafeMode || !slices.Contains(report.Problems, "safe_mode") {
		t.Errorf("health --json: safe_mode=%v problems=%v, want true and [safe_mode]", report.SafeMode, report.Problems)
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
