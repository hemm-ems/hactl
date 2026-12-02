//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/cmd"
	"github.com/hemm-ems/hactl/internal/hatest"
)

// runHactl executes a hactl command against the shared HA instance
// and returns the captured stdout output.
// It sets HACTL_DIR to point to the HA instance directory so config
// discovery finds the .env automatically.
func runHactl(t *testing.T, args ...string) string {
	t.Helper()

	// Set HACTL_DIR so config.Load finds the .env
	t.Setenv("HACTL_DIR", ha.Dir())

	var buf bytes.Buffer
	err := cmd.RunWithOutput(append([]string{"hactl"}, args...), &buf)
	if err != nil {
		t.Fatalf("hactl %v failed: %v\noutput: %s", args, err, buf.String())
	}
	assertNoDegenerateOutput(t, args, buf.String(), err)
	return buf.String()
}

// runHactlDir executes a hactl command against a specific instance directory.
func runHactlDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	t.Setenv("HACTL_DIR", dir)

	var buf bytes.Buffer
	err := cmd.RunWithOutput(append([]string{"hactl"}, args...), &buf)
	if err != nil {
		t.Fatalf("hactl %v failed: %v\noutput: %s", args, err, buf.String())
	}
	assertNoDegenerateOutput(t, args, buf.String(), err)
	return buf.String()
}

// runHactlErr executes a hactl command and returns both output and error.
// Unlike runHactl, it does NOT t.Fatalf on error — use for error-path tests.
func runHactlErr(t *testing.T, args ...string) (string, error) {
	t.Helper()
	t.Setenv("HACTL_DIR", ha.Dir())

	var buf bytes.Buffer
	err := cmd.RunWithOutput(append([]string{"hactl"}, args...), &buf)
	assertNoDegenerateOutput(t, args, buf.String(), err)
	return buf.String(), err
}

// runHactlDirErr executes a hactl command against a specific instance directory
// and returns both output and error.
func runHactlDirErr(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("HACTL_DIR", dir)

	var buf bytes.Buffer
	err := cmd.RunWithOutput(append([]string{"hactl"}, args...), &buf)
	assertNoDegenerateOutput(t, args, buf.String(), err)
	return buf.String(), err
}

// runHactlJSON executes a hactl command with --json and unmarshals the output.
func runHactlJSON[T any](t *testing.T, args ...string) T {
	t.Helper()
	fullArgs := make([]string, len(args), len(args)+1)
	copy(fullArgs, args)
	fullArgs = append(fullArgs, "--json")
	out := runHactl(t, fullArgs...)
	var result T
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("hactl %v --json returned invalid JSON: %v\noutput: %s", args, err, out)
	}
	return result
}

// runHactlLines executes a hactl command and returns output split into trimmed non-empty lines.
func runHactlLines(t *testing.T, args ...string) []string {
	t.Helper()
	out := runHactl(t, args...)
	raw := strings.Split(out, "\n")
	lines := make([]string, 0, len(raw))
	for _, l := range raw {
		trimmed := strings.TrimRight(l, " \t\r")
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

// stripTokenHeader removes the leading "[~N tok]\n" header line if present.
// Use in tests that assert exact scalar output (e.g. tpl eval, version).
func stripTokenHeader(s string) string {
	if idx := strings.Index(s, "\n"); idx >= 0 && strings.HasPrefix(s, "[~") {
		return s[idx+1:]
	}
	return s
}

// assertContains fails if s does not contain substr.
func assertContains(t *testing.T, s, substr string) {
	t.Helper()
	if !strings.Contains(s, substr) {
		t.Errorf("output missing %q:\n%s", substr, s)
	}
}

// assertNotContains fails if s contains substr.
func assertNotContains(t *testing.T, s, substr string) {
	t.Helper()
	if strings.Contains(s, substr) {
		t.Errorf("output unexpectedly contains %q:\n%s", substr, s)
	}
}

// Regex patterns for sanitizing dynamic values in golden-file comparisons.
var (
	reTimestamp   = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(:\d{2})?(\.\d+)?([+-]\d{2}:?\d{2}|Z)?`)
	reShortTime   = regexp.MustCompile(`\b\d{2}:\d{2}\b`)
	reShortDate   = regexp.MustCompile(`\b\d{2}-\d{2} \d{2}:\d{2}\b`)
	reSunState    = regexp.MustCompile(`above_horizon|below_horizon`)
	reHAVersion   = regexp.MustCompile(`HA \d{4}\.\d+\.\d+(\.\w+)?`)
	rePort        = regexp.MustCompile(`localhost:\d{4,5}`)
	reTempPath    = regexp.MustCompile(`(?:[A-Z]:[^\s]*?|/[^\s]*?)hatest-\d+`)
	reErrors      = regexp.MustCompile(`errors=\d+`)
	reHAState     = regexp.MustCompile(`state=(RUNNING|NOT_RUNNING|STARTING|STOPPING)`)
	reCacheSize   = regexp.MustCompile(`\d+(\.\d+)? (KB|MB|GB|B)\b`)
	reTokenHeader = regexp.MustCompile(`\[~\d+ tok\]`)
)

// sanitizeGolden replaces dynamic values with stable placeholders for golden-file comparison.
func sanitizeGolden(s string) string {
	s = reTokenHeader.ReplaceAllString(s, "[~XXX tok]")
	s = reTimestamp.ReplaceAllString(s, "<TIMESTAMP>")
	// formatShortTime prints "HH:MM" for today and "MM-DD HH:MM" for any
	// other day, so which one a golden sees depends on whether the run crossed
	// midnight (a release run starting at 00:00 UTC rendered sun.sun's
	// last_changed with a date). Both collapse to <TIME>: a golden pins the
	// column, not the day.
	s = reShortDate.ReplaceAllString(s, "<TIME>")
	s = reShortTime.ReplaceAllString(s, "<TIME>")
	s = reHAVersion.ReplaceAllString(s, "HA <VERSION>")
	s = rePort.ReplaceAllString(s, "localhost:<PORT>")
	s = reTempPath.ReplaceAllString(s, "<TMPDIR>/hatest-<ID>")
	s = strings.ReplaceAll(s, "hatest-<ID>\\", "hatest-<ID>/")
	s = reErrors.ReplaceAllString(s, "errors=<N>")
	s = reHAState.ReplaceAllString(s, "state=<STATE>")
	s = reCacheSize.ReplaceAllString(s, "<SIZE>")
	s = reSunState.ReplaceAllString(s, "<SUN_STATE>")
	return s
}

func init() {
	// Suppress slog output during tests
	os.Setenv("HACTL_LOG_LEVEL", "error") //nolint:errcheck // test setup
	// Tests run through RunWithOutput, which never triggers CLI manual
	// injection — pinned off anyway so goldens survive entry-point drift.
	os.Setenv("HACTL_MANUAL_MODE", "off") //nolint:errcheck // test setup
}

// haAtLeast reports whether the instance runs Home Assistant year.month or
// later, for the few answers that differ between the versions the tier runs: a
// test then states both, instead of only the newer one.
func haAtLeast(t *testing.T, inst *hatest.Instance, year, month int) bool {
	t.Helper()
	code, body := pgHTTP(t, inst, http.MethodGet, "/api/config", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/config: http %d", code)
	}
	var cfg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatalf("decoding /api/config: %v", err)
	}
	var y, m int
	if _, err := fmt.Sscanf(cfg.Version, "%d.%d", &y, &m); err != nil {
		t.Fatalf("Home Assistant version %q: %v", cfg.Version, err)
	}
	return y > year || (y == year && m >= month)
}
