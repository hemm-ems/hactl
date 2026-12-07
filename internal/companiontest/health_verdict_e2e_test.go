//go:build companion

package companiontest

import (
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// TestE2EHealthCheckConfigInvalidExitsNonZero — D-384 / H-24: `health
// --check-config` asks "is the config on disk valid?", so an INVALID answer is
// exit 1 after the report, not a line in an exit-0 report. Before D-384 it was
// the latter, and an agent that gated a restart on `hactl health
// --check-config` restarted into a config Home Assistant refuses to load.
//
// The invalid config is written into the volume directly (docker exec), never
// through the companion: the companion's own file write validates the change
// and undoes it, which is exactly what this case must get past. Home
// Assistant's check_config is asked first, so the case cannot pass on a config
// HA would load.
func TestE2EHealthCheckConfigInvalidExitsNonZero(t *testing.T) {
	const readProgram = `import sys; sys.stdout.write(open("/config/configuration.yaml").read())`
	const writeProgram = `import sys; open("/config/configuration.yaml", "w").write(sys.stdin.read())`
	original := cr201Py(t, readProgram, "")

	// A core-config error. An integration's schema error is not one: Home
	// Assistant's check_config answers `valid` and lists it under warnings
	// (probed on 2026.12.0 with `input_number: {x: {min: notanumber}}`), so the
	// case breaks the `homeassistant:` block, as recovery mode is entered.
	broken := breakUnitSystem(original)
	t.Cleanup(func() {
		cmd := exec.Command("docker", "exec", "-i", cr201Container, "python3", "-c", writeProgram) //nolint:noctx // cleanup outlives t.Context
		cmd.Stdin = strings.NewReader(original)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("restoring configuration.yaml: %v\n%s", err, out)
		}
		if result, errs := haCheckConfig(t); result != "valid" {
			t.Errorf("check_config after restoring configuration.yaml: %s\n%s", result, errs)
		}
	})
	cr201Py(t, writeProgram, broken)

	if result, errs := haCheckConfig(t); result != "invalid" {
		t.Fatalf("premise: Home Assistant's check_config answered %q (%s) for:\n%s", result, errs, broken)
	}

	out, err := runHactlE2E(t, "health", "--check-config")
	if err == nil {
		t.Fatalf("health --check-config exited 0 on a config Home Assistant calls invalid:\n%s", out)
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Errorf("health --check-config: %v, want exit 1", err)
	}
	if !strings.Contains(out, "config_check=INVALID") {
		t.Errorf("health --check-config did not print its report before the verdict:\n%s", out)
	}
}

// unitSystemLine is a `unit_system:` key inside the `homeassistant:` block.
var unitSystemLine = regexp.MustCompile(`(?m)^([ \t]+unit_system:).*$`)

// breakUnitSystem returns the configuration with `homeassistant: unit_system`
// set to a value the core schema refuses: the existing key replaced, or the
// key added to the block, or the block appended.
func breakUnitSystem(config string) string {
	const bad = "bogus_system"
	if unitSystemLine.MatchString(config) {
		return unitSystemLine.ReplaceAllString(config, "${1} "+bad)
	}
	if strings.HasPrefix(config, "homeassistant:\n") || strings.Contains(config, "\nhomeassistant:\n") {
		return strings.Replace("\n"+config, "\nhomeassistant:\n", "\nhomeassistant:\n  unit_system: "+bad+"\n", 1)[1:]
	}
	return strings.TrimRight(config, "\n") + "\n\nhomeassistant:\n  unit_system: " + bad + "\n"
}
